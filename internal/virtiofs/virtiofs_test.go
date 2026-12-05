package virtiofs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeScript(t *testing.T, name, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //#nosec G306
		t.Fatalf("cannot write script: %v", err)
	}

	return path
}

func testOptions(t *testing.T, binary string) Options {
	t.Helper()

	dir := t.TempDir()
	return Options{
		Binary:     binary,
		SocketPath: filepath.Join(dir, "vfs.sock"),
		SharedDir:  dir,
		LogPath:    filepath.Join(dir, "virtiofsd.log"),
		HostUID:    1001,
		HostGID:    100,
		GuestUID:   1000,
		GuestGID:   1000,
	}
}

func TestArgs(t *testing.T) {
	got := Args(Options{
		SocketPath: "/run/user/1001/hackenv/kali.sock",
		SharedDir:  "/data/shared",
		HostUID:    1001,
		HostGID:    100,
		GuestUID:   1000,
		GuestGID:   1000,
	})

	want := []string{
		"--socket-path=/run/user/1001/hackenv/kali.sock",
		"--shared-dir=/data/shared",
		"--translate-uid=squash-guest:0:1001:4294967295",
		"--translate-gid=squash-guest:0:100:4294967295",
		"--translate-uid=host:1001:1000:1",
		"--translate-gid=host:100:1000:1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Args() = %v, want %v", got, want)
	}
}

func TestFindDaemonPicksFirstWithTranslation(t *testing.T) {
	old := writeScript(t, "old", `echo "--socket-path --shared-dir"`)
	modern := writeScript(t, "modern", `echo "--socket-path --translate-uid"`)
	missing := filepath.Join(t.TempDir(), "missing")

	got, err := findDaemon([]string{missing, old, modern})
	if err != nil {
		t.Fatalf("findDaemon() error = %v", err)
	}
	if got != modern {
		t.Fatalf("findDaemon() = %q, want %q", got, modern)
	}
}

func TestFindDaemonFailsWithoutTranslation(t *testing.T) {
	old := writeScript(t, "old", `echo "--socket-path --shared-dir"`)
	failing := writeScript(t, "failing", `echo "--translate-uid"; exit 1`)

	if _, err := findDaemon([]string{old, failing}); err == nil {
		t.Fatal("findDaemon() error = nil, want error")
	}
}

func TestStartWaitsForSocket(t *testing.T) {
	binary := writeScript(t, "daemon", `
for arg in "$@"; do
  case "$arg" in --socket-path=*) socket="${arg#--socket-path=}" ;; esac
done
echo "listening"
touch "$socket"
exec sleep 60`)
	options := testOptions(t, binary)

	if err := os.WriteFile(options.SocketPath, nil, 0o600); err != nil {
		t.Fatalf("cannot create stale socket: %v", err)
	}

	daemon, err := Start(options)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { Stop(daemon) })

	if _, err := os.Stat(options.SocketPath); err != nil {
		t.Errorf("socket missing after Start(): %v", err)
	}

	log, err := os.ReadFile(options.LogPath)
	if err != nil || !strings.Contains(string(log), "listening") {
		t.Errorf("log = %q, err = %v, want daemon output", log, err)
	}
}

func TestStartFailsWhenDaemonExits(t *testing.T) {
	binary := writeScript(t, "daemon", `echo "cannot enter sandbox" >&2; exit 1`)
	options := testOptions(t, binary)

	_, err := Start(options)
	if err == nil {
		t.Fatal("Start() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "exited before listening") || !strings.Contains(err.Error(), options.LogPath) {
		t.Errorf("error = %v, want early exit and log path", err)
	}
}

func TestStartFailsWhenBinaryIsMissing(t *testing.T) {
	options := testOptions(t, filepath.Join(t.TempDir(), "missing"))

	if _, err := Start(options); err == nil {
		t.Fatal("Start() error = nil, want error")
	}
}

func TestStopIgnoresNil(_ *testing.T) {
	Stop(nil)
}
