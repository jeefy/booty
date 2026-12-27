package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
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
