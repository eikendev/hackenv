// Package agent talks to the QEMU guest agent running inside the VM.
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	rawLibvirt "libvirt.org/go/libvirt"
)

const (
	pingTimeoutSeconds    = 1
	commandTimeoutSeconds = 5
	execPollInterval      = 200 * time.Millisecond
)

// Domain is the part of a libvirt domain the guest agent is reached through.
type Domain interface {
	QemuAgentCommand(command string, timeout rawLibvirt.DomainQemuAgentCommandTimeout, flags uint32) (string, error)
	AuthorizedSSHKeysSet(user string, keys []string, flags rawLibvirt.DomainAuthorizedSSHKeysFlags) error
}

type request struct {
	Execute   string `json:"execute"`
	Arguments any    `json:"arguments,omitzero"`
}

type execArguments struct {
	Path          string   `json:"path"`
	Arg           []string `json:"arg,omitempty"`
	CaptureOutput bool     `json:"capture-output"`
}

type execResponse struct {
	Return struct {
		PID int `json:"pid"`
	} `json:"return"`
}

type statusArguments struct {
	PID int `json:"pid"`
}

type statusResponse struct {
	Return execStatus `json:"return"`
}

type execStatus struct {
	Exited   bool   `json:"exited"`
	ExitCode int    `json:"exitcode"`
	OutData  string `json:"out-data"`
	ErrData  string `json:"err-data"`
}

func call(dom Domain, execute string, arguments, response any, timeoutSeconds int) error {
	command, err := json.Marshal(request{Execute: execute, Arguments: arguments})
	if err != nil {
		return fmt.Errorf("cannot encode %s request: %w", execute, err)
	}

	reply, err := dom.QemuAgentCommand(string(command), rawLibvirt.DomainQemuAgentCommandTimeout(timeoutSeconds), 0)
	if err != nil {
		return fmt.Errorf("guest agent command %s failed: %w", execute, err)
	}

	if response == nil {
		return nil
	}

	if err := json.Unmarshal([]byte(reply), response); err != nil {
		return fmt.Errorf("cannot decode %s response: %w", execute, err)
	}

	return nil
}

// Ping reports whether the guest agent answers.
func Ping(dom Domain) error {
	return call(dom, "guest-ping", nil, nil, pingTimeoutSeconds)
}

// WaitReady polls the guest agent until it answers or ctx ends.
func WaitReady(ctx context.Context, dom Domain, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		err := Ping(dom)
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("guest agent did not become ready: %w", err)
		case <-ticker.C:
		}
	}
}

// Exec runs a program in the guest as root and waits for it to exit.
// A non-zero exit code is returned as an error that carries the program's output.
func Exec(ctx context.Context, dom Domain, path string, args ...string) error {
	var started execResponse
	arguments := execArguments{Path: path, Arg: args, CaptureOutput: true}
	if err := call(dom, "guest-exec", arguments, &started, commandTimeoutSeconds); err != nil {
		return err
	}

	status, err := waitForExit(ctx, dom, started.Return.PID)
	if err != nil {
		return err
	}

	if status.ExitCode != 0 {
		return fmt.Errorf("%s exited with code %d: %s", path, status.ExitCode, status.output())
	}

	return nil
}

func waitForExit(ctx context.Context, dom Domain, pid int) (execStatus, error) {
	ticker := time.NewTicker(execPollInterval)
	defer ticker.Stop()

	for {
		var response statusResponse
		if err := call(dom, "guest-exec-status", statusArguments{PID: pid}, &response, commandTimeoutSeconds); err != nil {
			return execStatus{}, err
		}
		if response.Return.Exited {
			return response.Return, nil
		}

		select {
		case <-ctx.Done():
			return execStatus{}, fmt.Errorf("guest process %d did not exit: %w", pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (s execStatus) output() string {
	return strings.TrimSpace(decode(s.ErrData) + decode(s.OutData))
}

func decode(data string) string {
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return ""
	}
	return string(decoded)
}

// AddAuthorizedKey appends a public key to the authorized keys of a guest user.
func AddAuthorizedKey(dom Domain, user, key string) error {
	keys := []string{strings.TrimSpace(key)}
	if err := dom.AuthorizedSSHKeysSet(user, keys, rawLibvirt.DOMAIN_AUTHORIZED_SSH_KEYS_SET_APPEND); err != nil {
		return fmt.Errorf("cannot authorize SSH key for %s: %w", user, err)
	}
	return nil
}
