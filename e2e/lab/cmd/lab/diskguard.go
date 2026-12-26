package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jeefy/booty/e2e/lab/preflight"
)

// guardInterval is how often a run's disk guard reads the free space.
const guardInterval = 30 * time.Second

// diskGuard watches the state volume while `lab run`'s suite runs (spec
// §4.1 as amended on 2026-12-24). The VM disks grow while the suite
// runs, so when the free space under root drops below floor the guard
// stops the suite and tears the lab down. down deletes the VM disks but
// keeps the checkpoints and runs (downItems).
type diskGuard struct {
	root     string
	floor    uint64
	interval time.Duration
	free     func(path string) (uint64, error)
	down     func(ctx context.Context) error
	out      io.Writer
}

// diskGuard returns the guard of l's runs: preflight's free-space probe on
// the state root every guardInterval, preflight.RunGuardMinDiskBytes and
// l.down.
func (l *lab) diskGuard() diskGuard {
	return diskGuard{
		root: l.st.Root, floor: preflight.RunGuardMinDiskBytes, interval: guardInterval,
		free: l.hostProbes().FreeBytes, down: l.down, out: l.out,
	}
}

// run runs the suite command that newCmd builds for a context of the
// guard's, in a process group of its own, and reads the free space under
// g.root every g.interval while it runs. A failed read is printed, once
// until a read works again, and does not stop the suite.
//
// Below g.floor the guard SIGTERMs the suite's process group: go test, the
// test binary and their children (ssh, virsh, podman, ...). The command's
// WaitDelay stays, and once Wait returns, what is still left in the group
// after another WaitDelay gets SIGKILL. Then g.down tears the lab down on
// ctx, which the guard does not cancel, and run returns a *guardError that
// holds the suite's and down's errors. Otherwise run returns the suite's
// own error.
//
// Cancelling ctx (main's Ctrl-C or SIGTERM) stops the group the same way,
// without the teardown. The group no longer gets the terminal's signals,
// so run also turns a SIGHUP into that cancel, unless SIGHUP is ignored
// (nohup).
func (g diskGuard) run(ctx context.Context, newCmd func(context.Context) *exec.Cmd) error {
	suiteCtx, stopSuite := context.WithCancel(ctx)
	defer stopSuite()
	if !signal.Ignored(syscall.SIGHUP) {
		var stop context.CancelFunc
		suiteCtx, stop = signal.NotifyContext(suiteCtx, syscall.SIGHUP)
		defer stop()
	}
	cmd := newCmd(suiteCtx)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return signalGroup(cmd.Process.Pid, syscall.SIGTERM) }
	if err := cmd.Start(); err != nil {
		return err
	}
	var (
		wg    sync.WaitGroup
		done  = make(chan struct{})
		free  uint64
		fired bool
	)
	wg.Go(func() { free, fired = g.watch(done, stopSuite) })
	err := cmd.Wait()
	close(done)
	wg.Wait()
	if suiteCtx.Err() != nil {
		killGroup(cmd.Process.Pid, cmd.WaitDelay)
	}
	if !fired {
		return err
	}
	_, _ = fmt.Fprintln(g.out, "==> disk guard: tearing the lab down")
	return &guardError{free: free, floor: g.floor, root: g.root, suite: err, down: g.down(ctx)}
}

// watch reads the free space every g.interval until done is closed. Below
// g.floor it says so, calls stop and returns the free bytes and true.
func (g diskGuard) watch(done <-chan struct{}, stop func()) (uint64, bool) {
	tick := time.NewTicker(g.interval)
	defer tick.Stop()
	failing := false
	for {
		select {
		case <-done:
			return 0, false
		case <-tick.C:
		}
		free, err := g.free(g.root)
		switch {
		case err != nil:
			if !failing {
				_, _ = fmt.Fprintf(g.out, "==> disk guard: %v\n", err)
			}
			failing = true
		case free < g.floor:
			_, _ = fmt.Fprintf(g.out, "==> disk guard: %s: stopping the suite\n", lowSpace(free, g.root, g.floor))
			stop()
			return free, true
		default:
			failing = false
		}
	}
}

// guardError is the suite error of a run the disk guard stopped.
type guardError struct {
	free, floor uint64
	root        string
	suite       error // what the stopped suite's Wait returned
	down        error // the teardown's error, if any
}

func (e *guardError) Error() string {
	s := fmt.Sprintf("disk guard: %s: stopped the suite (%v)", lowSpace(e.free, e.root, e.floor), e.suite)
	if e.down != nil {
		return fmt.Sprintf("%s; tearing the lab down failed: %v", s, e.down)
	}
	return s + " and tore the lab down"
}

func (e *guardError) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.suite, e.down} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// guardNotes returns the report note of a run the disk guard stopped. The
// suite item that finish adds explains the stop too, but finish adds none
// when a failed item already explains the exit status.
func guardNotes(err error) []string {
	var ge *guardError
	if errors.As(err, &ge) {
		return []string{ge.Error()}
	}
	return nil
}

// lowSpace says that free bytes under root are below floor.
func lowSpace(free uint64, root string, floor uint64) string {
	gib := func(n uint64) float64 { return float64(n) / (1 << 30) }
	return fmt.Sprintf("%.1f GiB free for %s, below the %.1f GiB floor", gib(free), root, gib(floor))
}

// signalGroup sends sig to the process group pgid. A group that is gone
// counts as done, as it does for Process.Signal.
func signalGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// killGroup waits up to grace for the process group pgid to end after a
// SIGTERM, then SIGKILLs what is left, such as a child that ignores
// SIGTERM. A member this user may not signal (a root child of sudo, which
// sudo stops itself) counts as gone.
func killGroup(pgid int, grace time.Duration) {
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}
