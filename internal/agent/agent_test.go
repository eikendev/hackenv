package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	rawLibvirt "libvirt.org/go/libvirt"
)

type fakeDomain struct {
	commands []string
	replies  []fakeReply
	user     string
	keys     []string
	flags    rawLibvirt.DomainAuthorizedSSHKeysFlags
	keyErr   error
}

type fakeReply struct {
	body string
	err  error
}

func (f *fakeDomain) QemuAgentCommand(command string, _ rawLibvirt.DomainQemuAgentCommandTimeout, _ uint32) (string, error) {
	f.commands = append(f.commands, command)

	if len(f.replies) == 0 {
		return "", errors.New("unexpected agent command")
	}

	reply := f.replies[0]
	f.replies = f.replies[1:]
	return reply.body, reply.err
}

func (f *fakeDomain) AuthorizedSSHKeysSet(user string, keys []string, flags rawLibvirt.DomainAuthorizedSSHKeysFlags) error {
	f.user = user
	f.keys = keys
	f.flags = flags
	return f.keyErr
}

func exited(code int, stderr string) fakeReply {
	status := map[string]any{
		"exited":   true,
		"exitcode": code,
		"err-data": base64.StdEncoding.EncodeToString([]byte(stderr)),
	}
	body, _ := json.Marshal(map[string]any{"return": status})
	return fakeReply{body: string(body)}
}

var (
	started      = fakeReply{body: `{"return":{"pid":42}}`}
	running      = fakeReply{body: `{"return":{"exited":false}}`}
	disconnected = fakeReply{err: errors.New("guest agent is not connected")}
)

func TestPing(t *testing.T) {
	dom := &fakeDomain{replies: []fakeReply{{body: `{"return":{}}`}}}

	if err := Ping(dom); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}

	if want := []string{`{"execute":"guest-ping"}`}; !slices.Equal(dom.commands, want) {
		t.Errorf("commands = %v, want %v", dom.commands, want)
	}
}

func TestPingDisconnected(t *testing.T) {
	dom := &fakeDomain{replies: []fakeReply{disconnected}}

	if err := Ping(dom); err == nil {
		t.Fatal("Ping() error = nil, want error")
	}
}

func TestWaitReadyPollsUntilAgentAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dom := &fakeDomain{replies: []fakeReply{disconnected, disconnected, {body: `{"return":{}}`}}}
		begin := time.Now()

		if err := WaitReady(t.Context(), dom, time.Second); err != nil {
			t.Fatalf("WaitReady() error = %v", err)
		}

		if elapsed := time.Since(begin); elapsed != 2*time.Second {
			t.Errorf("elapsed = %s, want 2s", elapsed)
		}
	})
}

func TestWaitReadyTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dom := &fakeDomain{replies: slices.Repeat([]fakeReply{disconnected}, 10)}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		err := WaitReady(ctx, dom, time.Second)
		if err == nil {
			t.Fatal("WaitReady() error = nil, want error")
		}
		if !strings.Contains(err.Error(), "not connected") {
			t.Errorf("error = %v, want last ping error", err)
		}
	})
}

func TestExecWaitsForExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dom := &fakeDomain{replies: []fakeReply{started, running, exited(0, "")}}

		if err := Exec(t.Context(), dom, "/usr/bin/systemctl", "start", "ssh"); err != nil {
			t.Fatalf("Exec() error = %v", err)
		}

		want := []string{
			`{"execute":"guest-exec","arguments":{"path":"/usr/bin/systemctl","arg":["start","ssh"],"capture-output":true}}`,
			`{"execute":"guest-exec-status","arguments":{"pid":42}}`,
			`{"execute":"guest-exec-status","arguments":{"pid":42}}`,
		}
		if !slices.Equal(dom.commands, want) {
			t.Errorf("commands = %v, want %v", dom.commands, want)
		}
	})
}

func TestExecReportsNonZeroExit(t *testing.T) {
	dom := &fakeDomain{replies: []fakeReply{started, exited(5, "Unit ssh.service not found.\n")}}

	err := Exec(t.Context(), dom, "/usr/bin/systemctl", "start", "ssh")
	if err == nil {
		t.Fatal("Exec() error = nil, want error")
	}

	for _, want := range []string{"code 5", "Unit ssh.service not found."} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to contain %q", err, want)
		}
	}
}

func TestExecFailsWhenCommandIsRejected(t *testing.T) {
	dom := &fakeDomain{replies: []fakeReply{{err: errors.New("command guest-exec has been disabled")}}}

	if err := Exec(t.Context(), dom, "/usr/bin/systemctl"); err == nil {
		t.Fatal("Exec() error = nil, want error")
	}
}

func TestExecFailsOnMalformedResponse(t *testing.T) {
	dom := &fakeDomain{replies: []fakeReply{{body: `not json`}}}

	if err := Exec(t.Context(), dom, "/usr/bin/systemctl"); err == nil {
		t.Fatal("Exec() error = nil, want error")
	}
}

func TestExecStopsWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dom := &fakeDomain{replies: slices.Concat([]fakeReply{started}, slices.Repeat([]fakeReply{running}, 20))}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		err := Exec(ctx, dom, "/usr/bin/systemctl", "start", "ssh")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Exec() error = %v, want deadline exceeded", err)
		}
	})
}

func TestAddAuthorizedKey(t *testing.T) {
	dom := &fakeDomain{}

	if err := AddAuthorizedKey(dom, "kali", "ssh-ed25519 AAAA sshkey\n"); err != nil {
		t.Fatalf("AddAuthorizedKey() error = %v", err)
	}

	if dom.user != "kali" {
		t.Errorf("user = %q, want kali", dom.user)
	}
	if want := []string{"ssh-ed25519 AAAA sshkey"}; !slices.Equal(dom.keys, want) {
		t.Errorf("keys = %v, want %v", dom.keys, want)
	}
	if dom.flags != rawLibvirt.DOMAIN_AUTHORIZED_SSH_KEYS_SET_APPEND {
		t.Errorf("flags = %v, want append", dom.flags)
	}
}

func TestAddAuthorizedKeyFails(t *testing.T) {
	dom := &fakeDomain{keyErr: errors.New("no such user")}

	if err := AddAuthorizedKey(dom, "kali", "ssh-ed25519 AAAA"); err == nil {
		t.Fatal("AddAuthorizedKey() error = nil, want error")
	}
}
