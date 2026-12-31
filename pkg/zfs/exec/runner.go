// Package exec runs zpool, zfs and smartctl and parses their JSON output
// (OpenZFS 2.3+ `-jp`, smartmontools `-j`). zpool and zfs always run on the
// host; smartctl runs from the agent image when it ships one (SplitRunner).
package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	osexec "os/exec"
	"strings"
	"sync"
	"syscall"
)

// Runner runs a command, on the host or (SplitRunner.Local) in the agent's
// own container, and returns its stdout.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// InputRunner runs a command with stdin (key material for zfs load-key,
// clevis). Key bytes never appear on a command line.
type InputRunner interface {
	RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

// ReaderRunner runs a command with a streamed stdin (zfs receive, ssh
// carrying a zfs send stream).
type ReaderRunner interface {
	RunReader(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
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
// (the agent is a privileged pod with hostPID): zfs then sees the host's
// mounts, and what it mounts is mounted on the host. With Chroot set (e.g.
// /proc/1/root, the host root as seen through PID 1), the command starts
// chrooted there through the host's /usr/bin/env, so the host's own
// binaries run, nsenter included, and the container image needs neither.
// A chroot alone stays in the container's mount namespace, where zfs sees
// no host mounts and cannot mount below them, so the agent sets both.
type HostRunner struct {
	Nsenter bool
	// NsenterPath defaults to "nsenter". With Chroot set, it is looked up
	// inside Chroot, in the host root's directories (chrootPATH), not on
	// the agent's PATH.
	NsenterPath string
	// Chroot, when set, is the directory commands are chrooted into.
	Chroot string
}

// chrootPATH is the search path inside the chroot, for nsenter and the
// command it runs (Bluefin's sysexts put zpool and zfs in /usr/sbin).
const chrootPATH = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Command returns the argv HostRunner would execute.
func (r HostRunner) Command(name string, args ...string) []string {
	argv := append([]string{name}, args...)
	if r.Nsenter {
		ns := r.NsenterPath
		if ns == "" {
			ns = "nsenter"
		}
		// setns(CLONE_NEWNS) also moves root and cwd to the host's, so
		// under Chroot the command resolves in the host mount namespace.
		argv = append([]string{ns, "-t", "1", "-m", "--"}, argv...)
	}
	if r.Chroot != "" {
		return append([]string{"/usr/bin/env", "-i", chrootPATH, "LC_ALL=C"}, argv...)
	}
	return argv
}

// Run implements Runner.
func (r HostRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	argv := r.Command(name, args...)
	cmd := r.cmd(ctx, argv)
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

func (r HostRunner) cmd(ctx context.Context, argv []string) *osexec.Cmd {
	cmd := osexec.CommandContext(ctx, argv[0], argv[1:]...)
	if r.Chroot != "" {
		// argv[0] is absolute, so os/exec does no PATH lookup in the
		// container; the kernel resolves it after the chroot.
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: r.Chroot}
		cmd.Dir = "/"
	}
	return cmd
}

// RunInput implements InputRunner.
func (r HostRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	return r.RunReader(ctx, bytes.NewReader(stdin), name, args...)
}

// RunReader implements ReaderRunner.
func (r HostRunner) RunReader(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	argv := r.Command(name, args...)
	cmd := r.cmd(ctx, argv)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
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

// Stream implements Streamer.
func (r HostRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	argv := r.Command(name, args...)
	cmd := r.cmd(ctx, argv)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return &streamCloser{ReadCloser: out, cmd: cmd, stderr: &stderr, argv: argv}, nil
}

type streamCloser struct {
	io.ReadCloser
	cmd    *osexec.Cmd
	stderr *bytes.Buffer
	argv   []string
}

func (s *streamCloser) Close() error {
	_ = s.ReadCloser.Close()
	err := s.cmd.Wait()
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		return &ExitError{Cmd: strings.Join(s.argv, " "), Code: ee.ExitCode(), Stderr: s.stderr.String()}
	}
	return err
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
	// Inputs maps a call's index in Calls to the stdin it was given.
	Inputs map[int][]byte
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

// Stream implements Streamer with the canned stdout of the command line.
func (f *FakeRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	b, err := f.Run(ctx, name, args...)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// RunInput implements InputRunner: like Run, recording stdin.
func (f *FakeRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	if f.Inputs == nil {
		f.Inputs = map[int][]byte{}
	}
	f.Inputs[len(f.Calls)] = append([]byte(nil), stdin...)
	f.mu.Unlock()
	return f.Run(ctx, name, args...)
}

// RunReader implements ReaderRunner: like RunInput, draining stdin.
func (f *FakeRunner) RunReader(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	b, err := io.ReadAll(stdin)
	if err != nil {
		return nil, err
	}
	return f.RunInput(ctx, b, name, args...)
}

// CallsSnapshot returns a copy of the recorded calls.
func (f *FakeRunner) CallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}
