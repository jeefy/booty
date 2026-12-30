package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// addPartitionB gives fakeHost's USB disk sdb a partition sdb1, with its
// by-id -part1 link and sysfs entries, the way a whole-disk vdev of a real
// pool looks (zpool create partitions whole disks and zpool status names
// the -part1 link).
func addPartitionB(t *testing.T, h Host) {
	t.Helper()
	mk := func(p string) {
		if err := os.MkdirAll(filepath.Join(h.Root, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wr := func(p, s string) {
		mk(filepath.Dir(p))
		if err := os.WriteFile(filepath.Join(h.Root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ln := func(target, p string) {
		mk(filepath.Dir(p))
		if err := os.Symlink(target, filepath.Join(h.Root, p)); err != nil {
			t.Fatal(err)
		}
	}
	wr("/dev/sdb1", "")
	ln("../../sdb1", "/dev/disk/by-id/usb-Bridge_B-0:0-part1")
	wr("/sys/devices/pci0/usb2/2-1/host1/block/sdb/size", "2048\n")
	wr("/sys/devices/pci0/usb2/2-1/host1/block/sdb/sdb1/partition", "1\n")
	ln("../../devices/pci0/usb2/2-1/host1/block/sdb/sdb1", "/sys/class/block/sdb1")
}

// reconciled returns the Reconciled condition of a ZFSPool in kube.
func reconciled(t *testing.T, kube *memKube, name string) metav1.Condition {
	t.Helper()
	var p zfsv1.ZFSPool
	if err := kube.Get(context.Background(), KindPool, name, &p); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(p.Status.Conditions, CondReconciled)
	if c == nil {
		t.Fatalf("ZFSPool %s has no %s condition: %+v", name, CondReconciled, p.Status.Conditions)
	}
	return *c
}

// TestDesiredPoolPartitionLeavesMatchWholeDisks checks that a managed pool
// whose spec names whole disks is in sync when zpool status reports the
// disks' -part1 leaves (Z14): no zpool add, no DeviceInPool block.
func TestDesiredPoolPartitionLeavesMatchWholeDisks(t *testing.T) {
	a, kube, r := newTestAgent(t)
	addPartitionB(t, a.Host)
	st := strings.NewReplacer(
		"/tmp/opencode/zfx/d1", "/dev/disk/by-id/ata-DISK_A-part1",
		"/tmp/opencode/zfx/d2", "/dev/disk/by-id/usb-Bridge_B-0:0-part1",
	).Replace(string(fx(t, "zpool_status.json")))
	r.Set("zpool status -jp", []byte(st), nil)
	kube.put(KindPool, "mine", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: zfsv1.ZFSPoolSpec{
		NodeName: "n1", PoolName: "bootyfx",
		Vdevs: []zfsv1.Vdev{{Class: "data", Layout: "mirror", Devices: []string{"ata-DISK_A", "usb-Bridge_B-0:0"}}},
	}})
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.ReconcileDesired(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.CallsSnapshot() {
		if strings.HasPrefix(c, "zpool add") {
			t.Errorf("ran %q for disks already in the pool", c)
		}
	}
	if c := reconciled(t, kube, "mine"); c.Reason != "InSync" {
		t.Errorf("Reconciled = %s/%s %q, want InSync", c.Status, c.Reason, c.Message)
	}
}

// TestDesiredPoolDoesNotCreateImportablePool checks that a managed pool
// that is not imported, but that zpool import finds on the disks, is
// reported Importable and never re-created over its own disks (Z15).
func TestDesiredPoolDoesNotCreateImportablePool(t *testing.T) {
	a, kube, r := newTestAgent(t)
	r.Set("zpool import -d /dev/disk/by-id", []byte("   pool: tank\n     id: 1234567890123456789\n  state: ONLINE\n action: The pool can be imported using its name or numeric identifier.\n config:\n\n\ttank          ONLINE\n\t  mirror-0    ONLINE\n\t    ata-DISK_A  ONLINE\n\t    usb-Bridge_B-0:0  ONLINE\n"), nil)
	kube.put(KindPool, "n1-tank", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "n1-tank"}, Spec: zfsv1.ZFSPoolSpec{
		NodeName: "n1", PoolName: "tank",
		Vdevs: []zfsv1.Vdev{{Class: "data", Layout: "mirror", Devices: []string{"ata-DISK_A", "usb-Bridge_B-0:0"}}},
	}})
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.ReconcileDesired(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.CallsSnapshot() {
		if strings.HasPrefix(c, "zpool create") || strings.HasPrefix(c, "zpool import tank") {
			t.Errorf("ran %q", c)
		}
	}
	c := reconciled(t, kube, "n1-tank")
	if c.Status != metav1.ConditionFalse || c.Reason != "Importable" {
		t.Fatalf("Reconciled = %s/%s %q, want False/Importable", c.Status, c.Reason, c.Message)
	}
	for _, want := range []string{"pool tank", "pool.import", "--target ZFSPool/n1-tank", "dir=/dev/disk/by-id", "--confirm tank"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q does not contain %q", c.Message, want)
		}
	}
}

// TestDesiredPoolImportableWithoutVdevs checks that a managed pool with no
// spec.vdevs (adopted pools have none) gets the same Importable hint when
// zpool import finds it, not "nothing to create", and that one zpool
// import does not list still reports NotImported (Z15).
func TestDesiredPoolImportableWithoutVdevs(t *testing.T) {
	a, kube, r := newTestAgent(t)
	r.Set("zpool import -d /dev/disk/by-id", []byte("   pool: tank\n     id: 1234567890123456789\n  state: ONLINE\n"), nil)
	kube.put(KindPool, "n1-tank", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "n1-tank"}, Spec: zfsv1.ZFSPoolSpec{NodeName: "n1", PoolName: "tank"}})
	kube.put(KindPool, "n1-gone", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "n1-gone"}, Spec: zfsv1.ZFSPoolSpec{NodeName: "n1", PoolName: "gone"}})
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.ReconcileDesired(ctx); err != nil {
		t.Fatal(err)
	}
	if c := reconciled(t, kube, "n1-tank"); c.Status != metav1.ConditionFalse || c.Reason != "Importable" || !strings.Contains(c.Message, "--confirm tank") {
		t.Errorf("n1-tank: Reconciled = %s/%s %q, want False/Importable with --confirm tank", c.Status, c.Reason, c.Message)
	}
	if c := reconciled(t, kube, "n1-gone"); c.Status != metav1.ConditionFalse || c.Reason != "NotImported" {
		t.Errorf("n1-gone: Reconciled = %s/%s %q, want False/NotImported", c.Status, c.Reason, c.Message)
	}
}

// TestDesiredPoolListsImportOncePerInterval checks that a managed pool that
// stays not imported is looked for with zpool import at most once per
// SMARTInterval, because the listing reads the labels of every disk and
// wakes disks that are spun down, and at once again after the pool was
// seen imported in between (an export after it was imported).
func TestDesiredPoolListsImportOncePerInterval(t *testing.T) {
	a, kube, r := newTestAgent(t)
	now := a.Now()
	a.Now = func() time.Time { return now }
	r.Set("zpool import -d /dev/disk/by-id", []byte("   pool: tank\n     id: 1234567890123456789\n  state: ONLINE\n"), nil)
	kube.put(KindPool, "n1-tank", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "n1-tank"}, Spec: zfsv1.ZFSPoolSpec{
		NodeName: "n1", PoolName: "tank",
		Vdevs: []zfsv1.Vdev{{Class: "data", Layout: "mirror", Devices: []string{"ata-DISK_A", "usb-Bridge_B-0:0"}}},
	}})
	ctx := context.Background()
	round := func() {
		t.Helper()
		if err := a.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if err := a.ReconcileDesired(ctx); err != nil {
			t.Fatal(err)
		}
	}
	listings := func() int {
		n := 0
		for _, c := range r.CallsSnapshot() {
			if c == "zpool import -d /dev/disk/by-id" {
				n++
			}
		}
		return n
	}
	round()
	round()
	if n := listings(); n != 1 {
		t.Errorf("%d zpool import listings in two reconciles within SMARTInterval, want 1", n)
	}
	now = now.Add(a.SMARTInterval)
	round()
	if n := listings(); n != 2 {
		t.Errorf("%d zpool import listings once SMARTInterval passed, want 2", n)
	}
	// tank is imported (the fixture's pool renamed), then exported again.
	status, list := fx(t, "zpool_status.json"), fx(t, "zpool_list.json")
	r.Set("zpool status -jp", []byte(strings.ReplaceAll(string(status), "bootyfx", "tank")), nil)
	r.Set("zpool list -jp", []byte(strings.ReplaceAll(string(list), "bootyfx", "tank")), nil)
	round()
	r.Set("zpool status -jp", status, nil)
	r.Set("zpool list -jp", list, nil)
	round()
	if n := listings(); n != 3 {
		t.Errorf("%d zpool import listings after tank was imported and exported again, want 3", n)
	}
	if c := reconciled(t, kube, "n1-tank"); c.Reason != "Importable" {
		t.Errorf("Reconciled = %s/%s %q, want Importable", c.Status, c.Reason, c.Message)
	}
}

// TestDesiredPoolImportListingFailureWarns checks that a failed zpool
// import listing is logged at Warn, once per listing: the pool then counts
// as not importable, so the Importable protection is off until the next
// listing, and that should not show only at Debug.
func TestDesiredPoolImportListingFailureWarns(t *testing.T) {
	a, kube, r := newTestAgent(t)
	r.Set("zpool import -d /dev/disk/by-id", nil, &zexec.ExitError{Cmd: "zpool", Code: 1, Stderr: "cannot discover pools: permission denied"})
	kube.put(KindPool, "n1-tank", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "n1-tank"}, Spec: zfsv1.ZFSPoolSpec{NodeName: "n1", PoolName: "tank"}})
	var logs bytes.Buffer
	a.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	// Two rounds within SMARTInterval: the second reuses the failed answer
	// and does not list again.
	for range 2 {
		if err := a.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if err := a.ReconcileDesired(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var warns []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "level=WARN") {
			warns = append(warns, line)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("%d WARN lines, want 1:\n%s", len(warns), logs.String())
	}
	for _, want := range []string{"zpool import listing failed", "pool=tank", "cannot discover pools: permission denied"} {
		if !strings.Contains(warns[0], want) {
			t.Errorf("WARN line %q does not contain %q", warns[0], want)
		}
	}
	if c := reconciled(t, kube, "n1-tank"); c.Reason != "NotImported" {
		t.Errorf("Reconciled = %s/%s %q, want NotImported", c.Status, c.Reason, c.Message)
	}
}
