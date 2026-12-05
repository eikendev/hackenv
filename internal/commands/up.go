package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	rawLibvirt "libvirt.org/go/libvirt"

	"github.com/eikendev/hackenv/internal/agent"
	"github.com/eikendev/hackenv/internal/banner"
	"github.com/eikendev/hackenv/internal/constants"
	"github.com/eikendev/hackenv/internal/domain"
	"github.com/eikendev/hackenv/internal/guest"
	"github.com/eikendev/hackenv/internal/handling"
	"github.com/eikendev/hackenv/internal/host"
	"github.com/eikendev/hackenv/internal/images"
	"github.com/eikendev/hackenv/internal/libvirt"
	"github.com/eikendev/hackenv/internal/options"
	"github.com/eikendev/hackenv/internal/paths"
	"github.com/eikendev/hackenv/internal/units"
	"github.com/eikendev/hackenv/internal/virtiofs"
)

const (
	sharedDir           = "shared"
	maxPort             = 65535
	agentReadyTimeout   = 90 * time.Second
	agentProbeInterval  = time.Second
	agentCommandTimeout = 30 * time.Second
	sshReadyTimeout     = 2 * time.Minute
	sshProbeWindow      = 10 * time.Second
	sshProbeInterval    = time.Second
	sshConnectTimeout   = 20 * time.Second
	versionCheckTimeout = 5 * time.Second
	guestSharedDir      = "/shared"
	guestSystemctl      = "/usr/bin/systemctl"
	guestUserID         = 1000
)

type bootPlan struct {
	version      string
	port         int
	virtiofs     bool
	reportUpdate func()
}

type guestConfig struct {
	publicKey     string
	keyAuthorized bool
	virtiofs      bool
}

// UpCommand represents the options specific to the up command.
type UpCommand struct {
	Cores   int          `name:"cores" env:"HACKENV_CORES" default:"2" help:"How many virtual CPU cores to assign to the VM"`
	Memory  units.Memory `name:"memory" env:"HACKENV_MEMORY" default:"4G" help:"How much RAM to assign to the VM, for example 4G or 4096M"`
	SSHPort int          `name:"ssh-port" env:"HACKENV_SSH_PORT" default:"0" help:"The host port forwarded to the SSH server of the VM (default depends on the image)"`
}

func (c *UpCommand) validateMemory() error {
	total, err := host.TotalMemoryKiB()
	if err != nil {
		slog.Warn("failed to read host memory", "err", err)
		return nil
	}

	if c.Memory.KiB() > total {
		slog.Error("found invalid memory size", "requested", c.Memory.String(), "host", units.Memory(total).String())
		return fmt.Errorf("requested memory %s exceeds host memory %s", c.Memory, units.Memory(total))
	}

	slog.Info("resolved guest memory", "memory", c.Memory.String())
	return nil
}

func (c *UpCommand) resolveSSHPort(image *images.Image) (int, error) {
	if c.SSHPort == 0 {
		return image.SSHPort, nil
	}

	if c.SSHPort < 1 || c.SSHPort > maxPort {
		slog.Error("found invalid ssh port", "port", c.SSHPort)
		return 0, fmt.Errorf("invalid SSH port %d: must be between 1 and %d", c.SSHPort, maxPort)
	}

	return c.SSHPort, nil
}

func buildSpec(c *UpCommand, image *images.Image, path string, port int, features libvirt.HostFeatures) (domain.Spec, error) {
	sharedPath, err := paths.GetDataFilePath(sharedDir)
	if err != nil {
		slog.Error("failed to resolve shared directory", "err", err)
		return domain.Spec{}, fmt.Errorf("cannot resolve shared directory path: %w", err)
	}

	if err := paths.EnsureDirExists(sharedPath); err != nil {
		slog.Error("failed to create shared directory", "path", sharedPath, "err", err)
		return domain.Spec{}, fmt.Errorf("cannot ensure shared directory at %s: %w", sharedPath, err)
	}

	return domain.Spec{
		Name:        image.Name,
		MemoryKiB:   c.Memory.KiB(),
		Cores:       c.Cores,
		ImagePath:   path,
		SharedPath:  sharedPath,
		Machine:     features.Machine,
		CPUMode:     features.CPUMode,
		VideoModel:  features.VideoModel,
		MacAddress:  image.MacAddress,
		ForwardHost: guest.Host,
		SSHPort:     port,
	}, nil
}

func launchDomain(conn *rawLibvirt.Connect, spec domain.Spec) (*rawLibvirt.Domain, error) {
	xml, err := domain.Render(spec)
	if err != nil {
		return nil, fmt.Errorf("cannot build domain definition: %w", err)
	}

	dom, err := conn.DomainCreateXML(xml, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot create domain %q: %w", spec.Name, err)
	}

	return dom, nil
}

func startSharingDaemon(spec domain.Spec, features libvirt.HostFeatures) (*os.Process, string, error) {
	if !features.Virtiofs {
		return nil, "", errors.New("hypervisor does not support virtiofs")
	}

	binary, err := virtiofs.FindDaemon()
	if err != nil {
		return nil, "", err
	}

	socketPath, err := paths.GetRuntimeFilePath(spec.Name + "-virtiofs.sock")
	if err != nil {
		return nil, "", err
	}

	logPath, err := paths.GetRuntimeFilePath(spec.Name + "-virtiofsd.log")
	if err != nil {
		return nil, "", err
	}

	daemon, err := virtiofs.Start(virtiofs.Options{
		Binary:     binary,
		SocketPath: socketPath,
		SharedDir:  spec.SharedPath,
		LogPath:    logPath,
		HostUID:    os.Getuid(),
		HostGID:    os.Getgid(),
		GuestUID:   guestUserID,
		GuestGID:   guestUserID,
	})
	if err != nil {
		return nil, "", err
	}

	return daemon, socketPath, nil
}

func createVirtiofsDomain(conn *rawLibvirt.Connect, spec domain.Spec, features libvirt.HostFeatures) (*rawLibvirt.Domain, error) {
	daemon, socketPath, err := startSharingDaemon(spec, features)
	if err != nil {
		return nil, err
	}

	spec.SharedSocket = socketPath

	dom, err := launchDomain(conn, spec)
	if err != nil {
		virtiofs.Stop(daemon)
		return nil, err
	}

	return dom, nil
}

// createDomain starts the VM and reports whether its shared directory uses virtiofs instead of 9p.
func createDomain(conn *rawLibvirt.Connect, spec domain.Spec, features libvirt.HostFeatures) (*rawLibvirt.Domain, bool, error) {
	dom, err := createVirtiofsDomain(conn, spec, features)
	if err == nil {
		slog.Info("created domain", "image", spec.Name, "sharing", "virtiofs")
		return dom, true, nil
	}

	slog.Warn("skipping virtiofs", "image", spec.Name, "fallback", "9p", "reason", err)

	dom, err = launchDomain(conn, spec)
	if err != nil {
		slog.Error("failed to create domain", "image", spec.Name, "hint", "run hackenv doctor", "err", err)
		return nil, false, err
	}

	slog.Info("created domain", "image", spec.Name, "sharing", "9p")
	return dom, false, nil
}

func pollSSH(port int, window time.Duration) bool {
	timer := time.NewTimer(window)
	defer timer.Stop()

	ticker := time.NewTicker(sshProbeInterval)
	defer ticker.Stop()

	for {
		if guest.IsSSHReachable(port, sshProbeInterval) {
			return true
		}

		select {
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
}

func startSSHViaAgent(dom agent.Domain, image *images.Image, port int, publicKey string) error {
	slog.Info("waiting for guest agent", "image", image.Name)

	readyCtx, cancelReady := context.WithTimeout(context.Background(), agentReadyTimeout)
	defer cancelReady()

	if err := agent.WaitReady(readyCtx, dom, agentProbeInterval); err != nil {
		return err
	}

	slog.Info("starting ssh in guest", "image", image.Name)

	commandCtx, cancelCommand := context.WithTimeout(context.Background(), agentCommandTimeout)
	defer cancelCommand()

	if err := agent.Exec(commandCtx, dom, guestSystemctl, "start", "ssh"); err != nil {
		return err
	}

	if err := authorizeKey(commandCtx, dom, image.SSHUser, publicKey); err != nil {
		return err
	}

	if !pollSSH(port, sshProbeWindow) {
		return fmt.Errorf("SSH on %s did not become reachable within %s", guest.Address(port), sshProbeWindow)
	}

	return nil
}

func authorizeKey(ctx context.Context, dom agent.Domain, user, publicKey string) error {
	ticker := time.NewTicker(agentProbeInterval)
	defer ticker.Stop()

	for {
		err := agent.AddAuthorizedKey(dom, user, publicKey)
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return err
		case <-ticker.C:
		}
	}
}

func startSSHViaKeystrokes(dom *rawLibvirt.Domain, image *images.Image, port int) error {
	deadline := time.Now().Add(sshReadyTimeout)
	for attempt := 1; time.Now().Before(deadline); attempt++ {
		slog.Info("starting ssh in guest", "attempt", attempt, "image", image.Name)

		if err := image.StartSSH(dom); err != nil {
			slog.Error("failed to start ssh in guest", "image", image.Name, "err", err)
			return fmt.Errorf("failed to start SSH in %s: %w", image.DisplayName, err)
		}

		if pollSSH(port, sshProbeWindow) {
			return nil
		}
	}

	slog.Error("failed to reach guest ssh", "image", image.Name, "address", guest.Address(port), "timeout", sshReadyTimeout)
	return fmt.Errorf("SSH on %s did not become reachable within %s; run 'hackenv doctor'", guest.Address(port), sshReadyTimeout)
}

// waitForSSH starts the SSH server of the guest and reports whether the key is already authorized.
func waitForSSH(dom *rawLibvirt.Domain, image *images.Image, port int, publicKey string) (bool, error) {
	keyAuthorized := true

	if err := startSSHViaAgent(dom, image, port, publicKey); err != nil {
		slog.Warn("failed to start ssh via guest agent", "image", image.Name, "fallback", "keystrokes", "err", err)
		keyAuthorized = false

		if err := startSSHViaKeystrokes(dom, image, port); err != nil {
			return false, err
		}
	}

	slog.Info("reached guest ssh", "address", guest.Address(port), "image", image.Name)
	return keyAuthorized, nil
}

func provisionClient(image *images.Image, port int) error {
	sharedPath, err := paths.GetDataFilePath(sharedDir)
	if err != nil {
		slog.Error("failed to resolve shared directory", "err", err)
		return fmt.Errorf("cannot locate shared directory: %w", err)
	}

	if !paths.DoesPostbootExist(sharedPath) {
		return nil
	}

	args, err := buildSSHArgs(port, []string{
		fmt.Sprintf("%s@%s", image.SSHUser, guest.Host),
		fmt.Sprintf("/shared/%s", constants.PostbootFile),
	})
	if err != nil {
		slog.Error("failed to build ssh arguments", "err", err)
		return fmt.Errorf("cannot build provisioning SSH args: %w", err)
	}

	slog.Info("provisioning guest", "image", image.Name)

	//#nosec G204
	err = syscall.Exec(args[0], args, os.Environ())
	if err != nil {
		slog.Error("failed to provision guest", "err", err)
		return fmt.Errorf("failed to execute provisioning command: %w", err)
	}

	return nil
}

func loadSigner() (ssh.Signer, error) {
	privateKeyPath, err := paths.GetDataFilePath(constants.SSHKeypairName)
	if err != nil {
		return nil, fmt.Errorf("cannot locate private key: %w", err)
	}

	privateKey, err := os.ReadFile(privateKeyPath) //#nosec G304
	if err != nil {
		return nil, fmt.Errorf("cannot read private key %s: %w", privateKeyPath, err)
	}

	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("cannot parse private key %s: %w", privateKeyPath, err)
	}

	return signer, nil
}

func connectGuest(image *images.Image, port int) (*ssh.Client, error) {
	signer, err := loadSigner()
	if err != nil {
		slog.Error("failed to load ssh key", "err", err)
		return nil, err
	}

	config := &ssh.ClientConfig{
		User:            image.SSHUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer), ssh.Password(image.SSHPassword)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //#nosec G106 -- the guest is a fresh live VM on loopback
		Timeout:         sshConnectTimeout,
	}

	client, err := ssh.Dial("tcp", guest.Address(port), config)
	if err != nil {
		slog.Error("failed to connect to guest", "image", image.Name, "err", err)
		return nil, fmt.Errorf("cannot connect to %s over SSH: %w", image.Name, err)
	}

	return client, nil
}

func runGuestCommand(client *ssh.Client, cmd string) error {
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("cannot open SSH session: %w", err)
	}
	defer closeSession(session)

	if out, err := session.CombinedOutput(cmd); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}

	return nil
}

// closeSession closes an SSH session; the remote side closing first yields io.EOF, which is expected.
func closeSession(session *ssh.Session) {
	if err := session.Close(); err != nil && !errors.Is(err, io.EOF) {
		slog.Warn("failed to close ssh session", "err", err)
	}
}

func readPublicKey() (string, error) {
	publicKeyPath, err := paths.GetDataFilePath(constants.SSHKeypairName + ".pub")
	if err != nil {
		slog.Error("failed to resolve public key path", "err", err)
		return "", fmt.Errorf("cannot locate public key: %w", err)
	}

	publicKey, err := os.ReadFile(publicKeyPath) //#nosec G304
	if err != nil {
		slog.Error("failed to read public key", "path", publicKeyPath, "err", err)
		return "", fmt.Errorf("cannot read public key %s: %w", publicKeyPath, err)
	}

	return string(publicKey), nil
}

func authorizeKeyCommands(publicKey string) []string {
	return []string{
		"mkdir -p ~/.ssh",
		"chmod 700 ~/.ssh",
		"printf '" + publicKey + "' >> ~/.ssh/authorized_keys",
		"chmod 600 ~/.ssh/authorized_keys",
	}
}

func configurationCommands(image *images.Image, config guestConfig) []string {
	cmds := slices.Clone(image.ConfigurationCmds)

	if !config.keyAuthorized {
		cmds = append(cmds, authorizeKeyCommands(config.publicKey)...)
	}

	cmds = append(cmds,
		"sudo sed -i '/PasswordAuthentication/s/yes/no/' /etc/ssh/sshd_config",
		"sudo systemctl reload ssh",
		"sudo mkdir -p "+guestSharedDir,
		domain.MountCommand(guestSharedDir, config.virtiofs),
	)

	return append(cmds, domain.AutoResizeCommands(image.SSHUser)...)
}

func configureClient(image *images.Image, port int, config guestConfig) error {
	client, err := connectGuest(image, port)
	if err != nil {
		return err
	}
	defer handling.Close(client)

	for _, cmd := range configurationCommands(image, config) {
		if err := runGuestCommand(client, cmd); err != nil {
			slog.Error("failed to run guest command", "command", cmd, "err", err)
			return fmt.Errorf("failed to run command '%s' over SSH: %w", cmd, err)
		}
	}

	return nil
}

func ensureSSHKeypairExists() error {
	sshKeypairPath, err := paths.GetDataFilePath(constants.SSHKeypairName)
	if err != nil {
		slog.Error("failed to resolve ssh keypair path", "err", err)
		return fmt.Errorf("cannot determine SSH keypair path: %w", err)
	}

	if _, err := os.Stat(sshKeypairPath); err == nil {
		// SSH keypair already exists.
		return nil
	}

	sshKeygenPath, err := paths.GetCmdPath("ssh-keygen")
	if err != nil {
		slog.Error("missing ssh-keygen command", "err", err)
		return fmt.Errorf("cannot locate ssh-keygen: %w", err)
	}

	cmd := exec.Command(
		sshKeygenPath,
		"-f",
		sshKeypairPath,
		"-t",
		"ed25519",
		"-C",
		constants.SSHKeypairName,
		"-q",
		"-N",
		"", // Password is empty so no typing is required.
	) //#nosec G204

	if err := cmd.Start(); err != nil {
		slog.Error("failed to start ssh-keygen", "err", err)
		return fmt.Errorf("cannot start ssh-keygen: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		slog.Error("failed to run ssh-keygen", "err", err)
		return fmt.Errorf("failed to finish ssh-keygen: %w", err)
	}

	return nil
}

// Run is the function for the up command.
func (c *UpCommand) Run(s *options.Options) error {
	banner.PrintBanner()

	image, localPath, localVersion, err := c.resolveImage(s)
	if err != nil {
		slog.Error("failed to resolve image", "type", s.Type, "err", err)
		return fmt.Errorf("cannot resolve image data: %w", err)
	}

	conn, err := libvirt.Connect()
	if err != nil {
		slog.Error("failed to connect to libvirt", "err", err)
		return fmt.Errorf("cannot connect to libvirt: %w", err)
	}
	defer handling.CloseConnect(conn)

	existing, err := libvirt.GetDomain(conn, &image, false)
	if err != nil {
		return fmt.Errorf("cannot look up domain %q: %w", image.Name, err)
	}
	if existing != nil {
		defer handling.FreeDomain(existing)
		return c.handleExistingDomain(existing, &image, s)
	}

	if err := c.validateMemory(); err != nil {
		return err
	}

	port, err := c.resolveSSHPort(&image)
	if err != nil {
		return err
	}

	if err := guest.EnsurePortFree(port); err != nil {
		return fmt.Errorf("%w; choose another port with --ssh-port or HACKENV_SSH_PORT", err)
	}

	features := libvirt.DetectHostFeatures(conn)
	slog.Info("detected host features", "features", features.String())

	spec, err := buildSpec(c, &image, localPath, port, features)
	if err != nil {
		return err
	}

	reportUpdate := checkForUpdate(&image, localVersion)

	dom, usesVirtiofs, err := createDomain(conn, spec, features)
	if err != nil {
		return err
	}
	defer handling.FreeDomain(dom)

	plan := bootPlan{version: localVersion, port: port, virtiofs: usesVirtiofs, reportUpdate: reportUpdate}
	return c.bootAndConfigure(dom, &image, s, plan)
}

// checkForUpdate looks up the latest image version in the background.
// The returned function waits for the lookup and logs a newer version if there is one.
func checkForUpdate(image *images.Image, localVersion string) func() {
	var wg sync.WaitGroup
	var latestVersion string

	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), versionCheckTimeout)
		defer cancel()

		info, err := image.GetDownloadInfo(ctx, false, images.FetchOptions{})
		if err != nil || info == nil {
			return
		}
		latestVersion = info.Version
	})

	return func() {
		wg.Wait()

		if latestVersion != "" && !image.VersionComparer.Eq(latestVersion, localVersion) {
			slog.Info("found new image version", "image", image.DisplayName, "version", latestVersion)
		}
	}
}

func (c *UpCommand) resolveImage(s *options.Options) (images.Image, string, string, error) {
	image, err := images.GetImageDetails(s.Type)
	if err != nil {
		slog.Error("failed to resolve image", "type", s.Type, "err", err)
		return images.Image{}, "", "", fmt.Errorf("cannot resolve image details for %q: %w", s.Type, err)
	}

	localPath, err := image.GetLatestPath()
	if err != nil {
		slog.Error("failed to resolve image path", "image", image.DisplayName, "err", err)
		return images.Image{}, "", "", fmt.Errorf("cannot resolve latest image path for %s: %w", image.DisplayName, err)
	}

	localVersion := image.FileVersion(localPath)

	if err := ensureSSHKeypairExists(); err != nil {
		slog.Error("failed to create ssh keypair", "err", err)
		return images.Image{}, "", "", fmt.Errorf("failed to ensure SSH keypair exists: %w", err)
	}

	return image, localPath, localVersion, nil
}

func (c *UpCommand) handleExistingDomain(dom *rawLibvirt.Domain, image *images.Image, s *options.Options) error {
	if !s.Provision {
		slog.Error("domain already running", "image", image.Name)
		return fmt.Errorf("cannot create domain %q: already running", image.Name)
	}

	slog.Info("skipping domain creation", "image", image.Name, "reason", "already running")

	port, err := guest.SSHPort(dom)
	if err != nil {
		return fmt.Errorf("cannot determine SSH port of running domain %q: %w", image.Name, err)
	}

	if !pollSSH(port, sshProbeWindow) {
		slog.Error("failed to reach guest ssh", "image", image.Name, "address", guest.Address(port))
		return fmt.Errorf("running domain %q is not reachable on %s", image.Name, guest.Address(port))
	}

	return provisionClient(image, port)
}

func (c *UpCommand) bootAndConfigure(dom *rawLibvirt.Domain, image *images.Image, opts *options.Options, plan bootPlan) error {
	publicKey, err := readPublicKey()
	if err != nil {
		return err
	}

	if err := image.Boot(dom, plan.version); err != nil {
		slog.Error("failed to boot image", "image", image.DisplayName, "err", err)
		return fmt.Errorf("failed to boot image %s: %w", image.DisplayName, err)
	}

	keyAuthorized, err := waitForSSH(dom, image, plan.port, publicKey)
	if err != nil {
		return err
	}

	config := guestConfig{publicKey: publicKey, keyAuthorized: keyAuthorized, virtiofs: plan.virtiofs}
	if err := configureClient(image, plan.port, config); err != nil {
		slog.Error("failed to configure guest", "err", err)
		return fmt.Errorf("cannot configure guest %s: %w", image.DisplayName, err)
	}

	slog.Info("completed guest setup", "image", image.Name, "address", guest.Address(plan.port))
	plan.reportUpdate()

	if opts.Provision {
		if err := provisionClient(image, plan.port); err != nil {
			return fmt.Errorf("failed to provision guest %s: %w", image.DisplayName, err)
		}
	}

	return nil
}
