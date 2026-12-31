package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/preflight"
)

// refusingProbes reads a host with free bytes free under the state root
// on which sudo fails, so every preflight refuses and up and resume stop
// before they touch the host.
func refusingProbes(free uint64) *preflight.Probes {
	return &preflight.Probes{
		MemAvailable: func() (uint64, error) { return 30 << 30, nil },
		FreeBytes:    func(string) (uint64, error) { return free, nil },
		Routes:       func() ([]netip.Prefix, error) { return nil, nil },
		LookPath:     func(file string) (string, error) { return "/usr/bin/" + file, nil },
		Stat: func(path string) (os.FileInfo, error) {
			return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		},
		Sudo:          func(context.Context) error { return errors.New("sudo is off in this test") },
		VirshNetworks: func(context.Context) ([]string, error) { return nil, nil },
	}
}

// TestPreflightDiskFloors: `run --from N` (resume) needs 40 GiB free under
// the state root, while preflight, up (so `run --fresh` too) and smoke,
// which call l.preflight, need 100 GiB (spec §4.1).
func TestPreflightDiskFloors(t *testing.T) {
	const gib = 1 << 30
	ctx := context.Background()
	runPreflight := func(l *lab) error { return l.preflight(ctx) }
	up := func(l *lab) error { _, err := l.up(ctx); return err }
	resume := func(l *lab) error { _, err := l.resume(ctx, 6); return err }
	for _, c := range []struct {
		name string
		free uint64
		call func(*lab) error
		disk string // preflight's disk line; ROOT stands for the state root
	}{
		{"preflight at 100 GiB", 100 * gib, runPreflight, "ok   disk"},
		{"preflight below 100 GiB", 100*gib - 1, runPreflight, "FAIL disk: 100.0 GiB free for ROOT, need 100.0 GiB"},
		{"up at 100 GiB", 100 * gib, up, "ok   disk"},
		{"up at 80 GiB", 80 * gib, up, "FAIL disk: 80.0 GiB free for ROOT, need 100.0 GiB"},
		{"up at 40 GiB", 40 * gib, up, "FAIL disk: 40.0 GiB free for ROOT, need 100.0 GiB"},
		{"resume at 40 GiB", 40 * gib, resume, "ok   disk"},
		{"resume below 40 GiB", 40*gib - 1, resume, "FAIL disk: 40.0 GiB free for ROOT, need 40.0 GiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			root := t.TempDir()
			l := &lab{st: labenv.State{Root: root}, repo: t.TempDir(), out: &out, probes: refusingProbes(c.free)}
			err := c.call(l)
			if err == nil || !strings.HasPrefix(err.Error(), "preflight refused this host:") {
				t.Fatalf("err = %v, want preflight's refusal (sudo is off)", err)
			}
			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if want := strings.ReplaceAll(c.disk, "ROOT", root); !slices.Contains(lines, want) {
				t.Errorf("output has no line %q:\n%s", want, out.String())
			}
		})
	}
}
