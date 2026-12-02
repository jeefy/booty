// Package exec runs zpool, zfs and smartctl on the host and parses their
// JSON output (OpenZFS 2.3+ `-jp`, smartmontools `-j`).
package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	osexec "os/exec"
	"strings"
	"sync"
)

// Runner runs a host command and returns its stdout.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExitError is a command that ran but exited non-zero. Stdout is kept
// because smartctl reports device state in its exit-status bitmask while
// still printing valid JSON.
type ExitError struct {
	Cmd    string
	Code   int
	Stdout []byte
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("%s: exit status %d: %s", e.Cmd, e.Code, strings.TrimSpace(e.Stderr))
}

// HostRunner runs commands with os/exec. With Nsenter set, every command is
// wrapped in `nsenter -t 1 -m --` so it runs in the host mount namespace
// (the agent is a privileged pod with hostPID).
type HostRunner struct {
	Nsenter bool
	// NsenterPath defaults to "nsenter".
	NsenterPath string
}

// Command returns the argv HostRunner would execute.
func (r HostRunner) Command(name string, args ...string) []string {
	argv := append([]string{name}, args...)
	if !r.Nsenter {
		return argv
	}
	ns := r.NsenterPath
	if ns == "" {
		ns = "nsenter"
	}
	return append([]string{ns, "-t", "1", "-m", "--"}, argv...)
}

// Run implements Runner.
func (r HostRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	argv := r.Command(name, args...)
	cmd := osexec.CommandContext(ctx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), &ExitError{Cmd: strings.Join(argv, " "), Code: ee.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.String()}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return stdout.Bytes(), nil
}

// FakeResponse is a canned result for FakeRunner.
type FakeResponse struct {
	Stdout []byte
	Err    error
}

// FakeRunner returns canned responses keyed by the space-joined command line
// and records every call. Unknown commands return an error.
type FakeRunner struct {
	mu        sync.Mutex
	Responses map[string]FakeResponse
	Calls     []string
}

// NewFakeRunner returns an empty FakeRunner.
func NewFakeRunner() *FakeRunner {
	return &FakeRunner{Responses: map[string]FakeResponse{}}
}

// Set registers stdout for a command line.
func (f *FakeRunner) Set(cmdline string, stdout []byte, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Responses[cmdline] = FakeResponse{Stdout: stdout, Err: err}
}

// Run implements Runner.
func (f *FakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, key)
	resp, ok := f.Responses[key]
	if !ok {
		return nil, fmt.Errorf("fake runner: no response for %q", key)
	}
	return resp.Stdout, resp.Err
}
