package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/preflight"
	"github.com/jeefy/booty/e2e/lab/report"
)

const gib = 1 << 30

// grandchildSuite is a suite that starts a grandchild, `sleep 300`, writes
// its pid to $1 and waits for it, as `go test` waits for the test binary
// and the test binary for ssh or virsh.
const grandchildSuite = `sleep 300 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; wait`

// fakeSuite returns a suite command for diskGuard.run: sh -c script with
// args, built like the real one by labenv.Env.Command, with a WaitDelay
// short enough for a test.
func fakeSuite(script string, args ...string) func(context.Context) *exec.Cmd {
	return func(ctx context.Context) *exec.Cmd {
		cmd := labenv.Env{}.Command(ctx, "sh", append([]string{"-c", script, "sh"}, args...)...)
		cmd.WaitDelay = 2 * time.Second
		return cmd
	}
}

// alive reports whether pid runs; a zombie that waits for its reaper is
// dead.
func alive(t *testing.T, pid int) bool {
	t.Helper()
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		t.Fatalf("/proc/%d/stat: %q", pid, stat)
	}
	return stat[i+2] != 'Z' && stat[i+2] != 'X'
}

// waitGone fails unless pid is gone within 5s.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); alive(t, pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still runs", pid)
		}
	}
}

// readPid waits up to 10s for path to hold a pid.
func readPid(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pid in %s: %v", path, err)
		}
	}
}

func TestLabDiskGuard(t *testing.T) {
	var out bytes.Buffer
	probes := &preflight.Probes{FreeBytes: func(path string) (uint64, error) { return 42, fmt.Errorf("probed %s", path) }}
	l := &lab{st: labenv.State{Root: "/var/tmp/booty-lab"}, out: &out, probes: probes}
	if preflight.RunGuardMinDiskBytes != 15*gib {
		t.Errorf("RunGuardMinDiskBytes = %d, want 15 GiB", preflight.RunGuardMinDiskBytes)
	}
	g := l.diskGuard()
	if g.root != "/var/tmp/booty-lab" || g.floor != preflight.RunGuardMinDiskBytes || g.interval != 30*time.Second || g.out != io.Writer(&out) || g.down == nil {
		t.Errorf("diskGuard = %+v, want root /var/tmp/booty-lab, floor 15 GiB, interval 30s, l.out and l.down", g)
	}
	if free, err := g.free(g.root); free != 42 || err == nil || err.Error() != "probed /var/tmp/booty-lab" {
		t.Errorf("guard probe = %d, %v; want preflight's FreeBytes", free, err)
	}
}

// TestDiskGuardStopsTheSuite: free space drops through the floor (exactly
// 15 GiB keeps going), and the guard stops the suite's whole process tree,
// tears the lab down once with a live context, and returns an error that
// names the guard, the free space, the root and the floor, plus the down
// error when there is one.
func TestDiskGuardStopsTheSuite(t *testing.T) {
	for _, downErr := range []error{nil, errors.New("virsh: connection lost")} {
		t.Run(fmt.Sprintf("down error %v", downErr), func(t *testing.T) {
			pidfile := filepath.Join(t.TempDir(), "grandchild")
			var polls, downs atomic.Int32
			var downCtxErr atomic.Value
			var out bytes.Buffer
			g := diskGuard{root: "/lab", floor: 15 * gib, interval: 5 * time.Millisecond, out: &out,
				free: func(path string) (uint64, error) {
					if path != "/lab" {
						return 0, fmt.Errorf("probed %s", path)
					}
					if _, err := os.Stat(pidfile); err != nil {
						return 100 * gib, nil // the grandchild is not up yet
					}
					if polls.Add(1) == 1 {
						return 15 * gib, nil
					}
					return 14*gib + gib/2, nil
				},
				down: func(ctx context.Context) error {
					downs.Add(1)
					downCtxErr.Store(fmt.Sprint(ctx.Err()))
					return downErr
				},
			}
			start := time.Now()
			err := g.run(context.Background(), fakeSuite(grandchildSuite, pidfile))
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("the guard took %s to stop the suite", took)
			}
			waitGone(t, readPid(t, pidfile))
			if n := polls.Load(); n != 2 {
				t.Errorf("guard polled %d times after the grandchild started, want 2 (15 GiB, then 14.5 GiB)", n)
			}
			if n := downs.Load(); n != 1 {
				t.Errorf("down ran %d times, want 1", n)
			}
			if got := downCtxErr.Load(); got != "<nil>" {
				t.Errorf("down's context error = %v, want a live context", got)
			}
			var ge *guardError
			if !errors.As(err, &ge) {
				t.Fatalf("err = %v (%T), want a *guardError", err, err)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.String() != "signal: terminated" {
				t.Errorf("err = %v, want it to wrap the suite's signal: terminated", err)
			}
			want := "disk guard: 14.5 GiB free for /lab, below the 15.0 GiB floor: stopped the suite (signal: terminated) and tore the lab down"
			if downErr != nil {
				want = "disk guard: 14.5 GiB free for /lab, below the 15.0 GiB floor: stopped the suite (signal: terminated); tearing the lab down failed: virsh: connection lost"
				if !errors.Is(err, downErr) {
					t.Errorf("err = %v, want it to wrap the down error", err)
				}
			}
			if err.Error() != want {
				t.Errorf("err =\n%s\nwant\n%s", err, want)
			}
			if wantOut := "==> disk guard: 14.5 GiB free for /lab, below the 15.0 GiB floor: stopping the suite\n==> disk guard: tearing the lab down\n"; out.String() != wantOut {
				t.Errorf("output =\n%s\nwant\n%s", out.String(), wantOut)
			}
			if notes := guardNotes(err); len(notes) != 1 || notes[0] != want {
				t.Errorf("guardNotes = %q, want [%q]", notes, want)
			}
		})
	}
}

// TestDiskGuardPassesTheSuiteThrough: with the free space at or above the
// floor the suite runs to its end, its exit status comes back exactly as
// cmd.Run returns it, and nothing is torn down or noted.
func TestDiskGuardPassesTheSuiteThrough(t *testing.T) {
	for _, c := range []struct {
		code int
		free uint64
	}{{0, 100 * gib}, {3, 15 * gib}} {
		t.Run(fmt.Sprintf("exit %d at %d GiB", c.code, c.free/gib), func(t *testing.T) {
			var polls, downs atomic.Int32
			var out bytes.Buffer
			g := diskGuard{root: "/lab", floor: 15 * gib, interval: 5 * time.Millisecond, out: &out,
				free: func(string) (uint64, error) { polls.Add(1); return c.free, nil },
				down: func(context.Context) error { downs.Add(1); return nil },
			}
			suite := fakeSuite(`sleep 0.3; exit "$1"`, strconv.Itoa(c.code))
			err := g.run(context.Background(), suite)
			want := suite(context.Background()).Run()
			switch {
			case c.code == 0 && err != nil:
				t.Errorf("err = %v, want nil", err)
			case c.code != 0:
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.ExitCode() != c.code || err.Error() != want.Error() {
					t.Errorf("err = %v (%T), want %v as an *exec.ExitError", err, err, want)
				}
			}
			if polls.Load() == 0 {
				t.Error("the guard never polled while the suite ran")
			}
			if n := downs.Load(); n != 0 {
				t.Errorf("down ran %d times", n)
			}
			if out.Len() != 0 || guardNotes(err) != nil {
				t.Errorf("output %q, notes %q; want none", out.String(), guardNotes(err))
			}
		})
	}
}

// TestDiskGuardSurvivesProbeErrors: a probe that fails is reported once and
// never stops the suite.
func TestDiskGuardSurvivesProbeErrors(t *testing.T) {
	var polls, downs atomic.Int32
	var out bytes.Buffer
	g := diskGuard{root: "/lab", floor: 15 * gib, interval: 5 * time.Millisecond, out: &out,
		free: func(string) (uint64, error) { polls.Add(1); return 0, errors.New("statfs /lab: input/output error") },
		down: func(context.Context) error { downs.Add(1); return nil },
	}
	if err := g.run(context.Background(), fakeSuite(`sleep 0.3`)); err != nil {
		t.Errorf("err = %v, want the suite's nil", err)
	}
	if n := polls.Load(); n < 2 {
		t.Errorf("guard polled %d times, want several", n)
	}
	if n := downs.Load(); n != 0 {
		t.Errorf("down ran %d times", n)
	}
	if want := "==> disk guard: statfs /lab: input/output error\n"; out.String() != want {
		t.Errorf("output = %q, want %q once", out.String(), want)
	}
}

// TestFinishReportsTheDiskGuard: finish records a run the guard stopped as
// a FAIL whose suite item and note explain the guard.
func TestFinishReportsTheDiskGuard(t *testing.T) {
	l, _ := finishLab(t)
	dir := t.TempDir()
	writeReport(t, dir, report.RunInfo{Mode: "resumed", From: 7},
		report.Item{ID: "phase7/a", Phase: 7, Status: report.Pass})
	suiteErr := &guardError{free: 14*gib + gib/2, floor: 15 * gib, root: "/var/tmp/booty-lab", suite: errors.New("signal: terminated")}
	const guard = "disk guard: 14.5 GiB free for /var/tmp/booty-lab, below the 15.0 GiB floor: stopped the suite (signal: terminated) and tore the lab down"
	err := l.finish(context.Background(), dir, "resumed", 7, guardNotes(suiteErr), suiteErr)
	if err == nil || !strings.HasPrefix(err.Error(), "suite: "+guard+" (report: ") {
		t.Errorf("finish = %v", err)
	}
	if got := resultLine(t, dir); got != "**Result: FAIL** (1 of 2 items failed)" {
		t.Errorf("result: %s", got)
	}
	doc := readReport(t, dir)
	if len(doc.Items) != 2 || doc.Items[1].ID != suiteItem || !strings.HasPrefix(doc.Items[1].Message, "go test: "+guard+" with no failed item") {
		t.Errorf("items = %+v, want a suite item that explains the guard", doc.Items)
	}
	if len(doc.Notes) == 0 || doc.Notes[0] != guard {
		t.Errorf("notes = %q, want the guard's note first", doc.Notes)
	}
}

const guardPidfileEnv = "LAB_TEST_GUARD_PIDFILE"

// TestRunStopsTheSuiteOnSignals runs main in a child process with a
// command that runs a guarded suite, as `lab run` does, then signals only
// the child (the lab pid), as Ctrl-C does now that the suite has its own
// process group, as `kill <lab pid>` does, and as a closed terminal does.
// The whole suite, grandchild included, stops, and down never runs. Under
// nohup, a SIGHUP changes nothing.
func TestRunStopsTheSuiteOnSignals(t *testing.T) {
	if pidfile, ok := os.LookupEnv(guardPidfileEnv); ok {
		register("test-guard", "runs a guarded suite", func(ctx context.Context, _ []string) error {
			g := diskGuard{root: "/lab", floor: 15 * gib, interval: 10 * time.Millisecond, out: os.Stdout,
				free: func(string) (uint64, error) { return 100 * gib, nil },
				down: func(context.Context) error { _, _ = fmt.Fprintln(os.Stderr, "test-guard: down ran"); return nil },
			}
			return g.run(ctx, fakeSuite(grandchildSuite, pidfile))
		})
		os.Args = []string{"lab", "test-guard"}
		main()
		t.Fatal("main returned instead of exiting")
	}

	// A child inherits an ignored SIGHUP, so when go test itself runs
	// under nohup, every child here would start under nohup and the
	// hangup case's lab would ignore its SIGHUP. Catching SIGHUP gives
	// the children its default action again, because exec resets a
	// caught signal and keeps an ignored one. Ignore restores nohup when
	// the test ends.
	if signal.Ignored(syscall.SIGHUP) {
		signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)
		defer signal.Ignore(syscall.SIGHUP)
	}

	for _, c := range []struct {
		name  string
		nohup bool
		sigs  []syscall.Signal
	}{
		{name: "Ctrl-C", sigs: []syscall.Signal{syscall.SIGINT}},
		{name: "kill", sigs: []syscall.Signal{syscall.SIGTERM}},
		{name: "hangup", sigs: []syscall.Signal{syscall.SIGHUP}},
		{name: "hangup under nohup, then kill", nohup: true, sigs: []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pidfile := filepath.Join(t.TempDir(), "grandchild")
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			args := []string{os.Args[0], "-test.run=^TestRunStopsTheSuiteOnSignals$"}
			if c.nohup {
				args = append([]string{"nohup"}, args...)
			}
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Env = append(os.Environ(), guardPidfileEnv+"="+pidfile)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			grandchild := readPid(t, pidfile)
			for i, sig := range c.sigs {
				if i > 0 {
					time.Sleep(300 * time.Millisecond)
					if !alive(t, grandchild) {
						t.Fatalf("%s stopped the suite under nohup", c.sigs[i-1])
					}
				}
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			}
			err := cmd.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("child: %v, want exit status 1; stderr:\n%s", err, stderr.String())
			}
			if got := stderr.String(); got != "lab: signal: terminated\n" {
				t.Errorf("stderr = %q, want the suite's error and no down", got)
			}
			waitGone(t, grandchild)
		})
	}
}
