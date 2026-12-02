//go:build zfsintegration

package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestIntegrationFileBackedPool creates a real pool from sparse files and
// runs every parser against live zpool/zfs output. Needs root (or
// ZFS_SUDO=1 for sudo -n), zfsutils >= 2.3 and the zfs module loaded.
func TestIntegrationFileBackedPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var r Runner = HostRunner{}
	if os.Getenv("ZFS_SUDO") == "1" {
		r = sudoRunner{}
	} else if os.Geteuid() != 0 {
		t.Skip("needs root or ZFS_SUDO=1")
	}
	run := func(name string, args ...string) []byte {
		t.Helper()
		out, err := r.Run(ctx, name, args...)
		if err != nil {
			t.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
		}
		return out
	}

	dir := t.TempDir()
	pool := fmt.Sprintf("bootyit%d", os.Getpid())
	var devs []string
	for i := range 4 {
		p := filepath.Join(dir, fmt.Sprintf("d%d", i))
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, 128<<20); err != nil {
			t.Fatal(err)
		}
		devs = append(devs, p)
	}
	run("zpool", "create", "-f", "-R", filepath.Join(dir, "mnt"), pool, "mirror", devs[0], devs[1], "log", devs[2], "spare", devs[3])
	t.Cleanup(func() { _, _ = r.Run(context.Background(), "zpool", "destroy", "-f", pool) })
	run("zfs", "create", "-o", "compression=zstd", pool+"/fs")
	run("zfs", "create", "-V", "16M", pool+"/vol")
	run("zfs", "snapshot", pool+"/fs@snap")
	run("zpool", "scrub", "-w", pool)

	st, err := ZpoolStatus(ctx, r, pool)
	if err != nil || len(st) != 1 {
		t.Fatalf("status: %v %v", st, err)
	}
	p := st[0]
	if p.State != "ONLINE" || len(p.Root.Leaves()) != 2 || len(p.Logs) != 1 || len(p.Spares) != 1 {
		t.Errorf("status = state %s leaves %d logs %d spares %d", p.State, len(p.Root.Leaves()), len(p.Logs), len(p.Spares))
	}
	if p.Scan == nil || p.Scan.Function != "SCRUB" || p.Scan.State != "FINISHED" {
		t.Errorf("scan = %+v", p.Scan)
	}

	ls, err := ZpoolList(ctx, r, pool)
	if err != nil || len(ls) != 1 {
		t.Fatalf("list: %v %v", ls, err)
	}
	if size, ok := ls[0].Properties.Int("size"); !ok || size <= 0 || ls[0].Health() != "ONLINE" {
		t.Errorf("list = %+v", ls[0])
	}

	ds, err := ZfsList(ctx, r, "-t", "all", "-r", pool)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Dataset{}
	for _, d := range ds {
		got[d.Name] = d
	}
	if got[pool+"/vol"].Type != "VOLUME" || got[pool+"/fs@snap"].Type != "SNAPSHOT" {
		t.Errorf("datasets = %v", got)
	}
	props, err := ZfsList(ctx, r, "-o", "name,compression,used", pool+"/fs")
	if err != nil || len(props) != 1 || props[0].Properties.String("compression") != "zstd" ||
		props[0].Properties["compression"].Source.Type != "LOCAL" {
		t.Errorf("fs props = %+v %v", props, err)
	}

	run("zpool", "offline", pool, devs[1])
	st, err = ZpoolStatus(ctx, r, pool)
	if err != nil || st[0].State != "DEGRADED" {
		t.Errorf("degraded status = %v %v", st, err)
	}
}

type sudoRunner struct{}

func (sudoRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return HostRunner{}.Run(ctx, "sudo", append([]string{"-n", name}, args...)...)
}

func TestIntegrationDraidSpecialDedupEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var r Runner = HostRunner{}
	if os.Getenv("ZFS_SUDO") == "1" {
		r = sudoRunner{}
	} else if os.Geteuid() != 0 {
		t.Skip("needs root or ZFS_SUDO=1")
	}
	run := func(name string, args ...string) []byte {
		t.Helper()
		out, err := r.Run(ctx, name, args...)
		if err != nil {
			t.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
		}
		return out
	}
	dir := t.TempDir()
	pool := fmt.Sprintf("bootyitd%d", os.Getpid())
	var devs []string
	for i := range 8 {
		p := filepath.Join(dir, fmt.Sprintf("d%d", i))
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, 256<<20); err != nil {
			t.Fatal(err)
		}
		devs = append(devs, p)
	}
	run("zpool", "create", "-f", "-R", filepath.Join(dir, "mnt"), pool, "draid1:2d:4c:1s", devs[0], devs[1], devs[2], devs[3],
		"special", "mirror", devs[4], devs[5], "dedup", "mirror", devs[6], devs[7])
	t.Cleanup(func() { _, _ = r.Run(context.Background(), "zpool", "destroy", "-f", pool) })
	run("zpool", "scrub", "-w", pool)

	st, err := ZpoolStatus(ctx, r, pool)
	if err != nil || len(st) != 1 {
		t.Fatalf("status: %v %v", st, err)
	}
	p := st[0]
	if len(p.Root.Children) != 1 || p.Root.Children[0].Type != "draid" || len(p.Special) != 1 || len(p.Dedup) != 1 || len(p.Spares) != 1 || p.Spares[0].Type != "dspare" {
		t.Errorf("vdevs: data=%+v special=%d dedup=%d spares=%+v", p.Root.Children, len(p.Special), len(p.Dedup), p.Spares)
	}

	b := run("zpool", "events", "-v", pool)
	classes := map[string]bool{}
	if err := ParseZpoolEvents(strings.NewReader(string(b)), func(e ZEvent) error {
		if e.Pool == pool {
			classes[e.Class] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"sysevent.fs.zfs.pool_create", "sysevent.fs.zfs.scrub_finish"} {
		if !classes[c] {
			t.Errorf("missing event %s in %v", c, classes)
		}
	}
	if arc, err := ReadARCStats(""); err != nil || arc["c_max"] == 0 {
		t.Errorf("arcstats: %v %v", len(arc), err)
	}
}
