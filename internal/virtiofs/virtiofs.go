// Package virtiofs runs the virtiofsd daemon that shares a host directory with the VM.
package virtiofs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"
)

const (
	daemonName        = "virtiofsd"
	translateFlag     = "--translate-uid"
	allIDs            = 4294967295
	probeTimeout      = 5 * time.Second
	startTimeout      = 3 * time.Second
	startPollInterval = 50 * time.Millisecond
)

var daemonPaths = []string{
	"/usr/libexec/virtiofsd",
	"/usr/lib/virtiofsd",
	"/usr/lib/qemu/virtiofsd",
}

// Options describes one virtiofsd instance.
// Every guest user is mapped to the host user, who appears in the guest as GuestUID and GuestGID.
type Options struct {
	Binary     string
	SocketPath string
	SharedDir  string
	LogPath    string
	HostUID    int
	HostGID    int
	GuestUID   int
	GuestGID   int
}

// FindDaemon returns the path of a virtiofsd that can translate guest users to the host user.
func FindDaemon() (string, error) {
	candidates := daemonPaths
	if path, err := exec.LookPath(daemonName); err == nil {
		candidates = slices.Concat([]string{path}, daemonPaths)
	}

	return findDaemon(candidates)
}

func findDaemon(candidates []string) (string, error) {
	for _, candidate := range candidates {
		if supportsTranslation(candidate) {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("no %s with %s found", daemonName, translateFlag)
}

func supportsTranslation(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	help, err := exec.CommandContext(ctx, path, "--help").CombinedOutput() //#nosec G204
	return err == nil && bytes.Contains(help, []byte(translateFlag))
}

// Args returns the virtiofsd command line for the options.
func Args(o Options) []string {
	return []string{
		"--socket-path=" + o.SocketPath,
		"--shared-dir=" + o.SharedDir,
		fmt.Sprintf("--translate-uid=squash-guest:0:%d:%d", o.HostUID, allIDs),
		fmt.Sprintf("--translate-gid=squash-guest:0:%d:%d", o.HostGID, allIDs),
		fmt.Sprintf("--translate-uid=host:%d:%d:1", o.HostUID, o.GuestUID),
		fmt.Sprintf("--translate-gid=host:%d:%d:1", o.HostGID, o.GuestGID),
	}
}

// Start launches virtiofsd detached from the terminal and waits until it listens on its socket.
// The daemon outlives the calling process and exits on its own when the VM disconnects.
func Start(o Options) (*os.Process, error) {
	if err := os.Remove(o.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot remove stale socket %s: %w", o.SocketPath, err)
	}

	logFile, err := os.OpenFile(o.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //#nosec G304
	if err != nil {
		return nil, fmt.Errorf("cannot open log file %s: %w", o.LogPath, err)
	}
	defer func() { _ = logFile.Close() }()

	cmd := exec.Command(o.Binary, Args(o)...) //#nosec G204
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", o.Binary, err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	if err := waitForSocket(o.SocketPath, exited); err != nil {
		Stop(cmd.Process)
		return nil, fmt.Errorf("%w; see %s", err, o.LogPath)
	}

	return cmd.Process, nil
}

func waitForSocket(path string, exited <-chan error) error {
	timeout := time.NewTimer(startTimeout)
	defer timeout.Stop()

	ticker := time.NewTicker(startPollInterval)
	defer ticker.Stop()

	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}

		select {
		case err := <-exited:
			return fmt.Errorf("%s exited before listening: %v", daemonName, err)
		case <-timeout.C:
			return fmt.Errorf("%s did not listen within %s", daemonName, startTimeout)
		case <-ticker.C:
		}
	}
}

// Stop terminates a daemon returned by Start.
func Stop(daemon *os.Process) {
	if daemon == nil {
		return
	}
	_ = daemon.Kill()
}
