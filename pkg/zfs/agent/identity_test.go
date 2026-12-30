package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// writeHostFile writes a file below the fake host root.
func writeHostFile(t *testing.T, h Host, path, content string) {
	t.Helper()
	p := filepath.Join(h.Root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// blockDevice returns the ZFSBlockDevice in kube whose spec.byIdPath is byID.
func blockDevice(t *testing.T, kube *memKube, byID string) zfsv1.ZFSBlockDevice {
	t.Helper()
	var list zfsv1.ZFSBlockDeviceList
	if err := kube.List(context.Background(), KindBlockDevice, &list); err != nil {
		t.Fatal(err)
	}
	for _, d := range list.Items {
		if d.Spec.ByIDPath == byID {
			return d
		}
	}
	t.Fatalf("no ZFSBlockDevice for %s in %+v", byID, list.Items)
	return zfsv1.ZFSBlockDevice{}
}

// TestReconcileSerialWithoutSMART checks that a disk's serial, WWN and model
// come from the host's udev database, or sysfs, when smartctl gives nothing
// (Z4): sda from /run/udev/data/b8:0, sdb from sysfs device/serial.
func TestReconcileSerialWithoutSMART(t *testing.T) {
	a, kube, r := newTestAgent(t)
	delete(r.Responses, "smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A")
	writeHostFile(t, a.Host, "/sys/devices/pci0/ata1/host0/block/sda/dev", "8:0\n")
	writeHostFile(t, a.Host, "/run/udev/data/b8:0", "S:disk/by-id/ata-DISK_A\nE:ID_SERIAL_SHORT=DISKSER1\nE:ID_WWN=0x5000\nE:ID_MODEL=DISK_A\nE:ID_MODEL_ENC=DISK\\x20A\\x20\\x20\nG:systemd\n")
	writeHostFile(t, a.Host, "/sys/devices/pci0/usb2/2-1/host1/block/sdb/device/serial", "  BRIDGEB1 \n")
	if err := a.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	sda := blockDevice(t, kube, "/dev/disk/by-id/ata-DISK_A")
	if sda.Spec.Serial != "DISKSER1" || sda.Spec.WWN != "0x5000" {
		t.Errorf("ata-DISK_A spec serial %q wwn %q, want DISKSER1 0x5000", sda.Spec.Serial, sda.Spec.WWN)
	}
	if sda.Status.Model != "DISK A" {
		t.Errorf("ata-DISK_A status.model %q, want %q", sda.Status.Model, "DISK A")
	}
	sdb := blockDevice(t, kube, "/dev/disk/by-id/usb-Bridge_B-0:0")
	if sdb.Spec.Serial != "BRIDGEB1" || sdb.Spec.WWN != "" {
		t.Errorf("usb-Bridge_B-0:0 spec serial %q wwn %q, want BRIDGEB1 and no WWN", sdb.Spec.Serial, sdb.Spec.WWN)
	}
}

// TestReconcileSMARTIdentityWinsOverUdev checks that a disk's serial, WWN
// and model come from SMART when smartctl reads the disk, over udev's
// database (Z4): sda has both, with different values. sdb has no udev
// database and only a sysfs device/wwid, which gives no WWN.
func TestReconcileSMARTIdentityWinsOverUdev(t *testing.T) {
	// The values of testdata/smartctl_sata_smr.json, sda's smartctl answer.
	const serial, wwn, model = "FIXTURE0000002", "0x5000cca2dfdc1c35", "WDC WD40EFAX-68JH4N1"
	a, kube, _ := newTestAgent(t)
	writeHostFile(t, a.Host, "/sys/devices/pci0/ata1/host0/block/sda/dev", "8:0\n")
	writeHostFile(t, a.Host, "/run/udev/data/b8:0", "S:disk/by-id/ata-DISK_A\nE:ID_SERIAL_SHORT=U1\nE:ID_WWN=0xudev\nE:ID_MODEL=UM\n")
	writeHostFile(t, a.Host, "/sys/devices/pci0/usb2/2-1/host1/block/sdb/device/wwid", "naa.5000c500a1b2c3d4\n")
	if err := a.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	sda := blockDevice(t, kube, "/dev/disk/by-id/ata-DISK_A")
	if sda.Spec.Serial != serial || sda.Spec.WWN != wwn {
		t.Errorf("ata-DISK_A spec serial %q wwn %q, want SMART's %s %s", sda.Spec.Serial, sda.Spec.WWN, serial, wwn)
	}
	if sda.Status.Model != model {
		t.Errorf("ata-DISK_A status.model %q, want SMART's %q", sda.Status.Model, model)
	}
	sdb := blockDevice(t, kube, "/dev/disk/by-id/usb-Bridge_B-0:0")
	if sdb.Spec.WWN != "" {
		t.Errorf("usb-Bridge_B-0:0 spec wwn %q, want none from sysfs device/wwid", sdb.Spec.WWN)
	}
}

// TestReconcileBackfillsEmptySerial checks that an existing ZFSBlockDevice
// adopted without a serial or WWN (disk asleep, or no smartctl) gets them
// later, and that a serial already set is never overwritten (Z4).
func TestReconcileBackfillsEmptySerial(t *testing.T) {
	a, kube, _ := newTestAgent(t)
	writeHostFile(t, a.Host, "/sys/devices/pci0/usb2/2-1/host1/block/sdb/device/serial", "BRIDGEB1\n")
	kube.put(KindBlockDevice, "n1-disk-a", zfsv1.ZFSBlockDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "n1-disk-a"},
		Spec:       zfsv1.ZFSBlockDeviceSpec{NodeName: "n1", ByIDPath: "/dev/disk/by-id/ata-DISK_A"},
	})
	kube.put(KindBlockDevice, "n1-bridge-b", zfsv1.ZFSBlockDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "n1-bridge-b"},
		Spec:       zfsv1.ZFSBlockDeviceSpec{NodeName: "n1", ByIDPath: "/dev/disk/by-id/usb-Bridge_B-0:0", Serial: "SETBEFORE"},
	})
	if err := a.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	sda := blockDevice(t, kube, "/dev/disk/by-id/ata-DISK_A")
	if sda.Name != "n1-disk-a" || sda.Spec.Serial != "FIXTURE0000002" || sda.Spec.WWN != "0x5000cca2dfdc1c35" {
		t.Errorf("ata-DISK_A %s spec serial %q wwn %q, want n1-disk-a backfilled from SMART (FIXTURE0000002, 0x5000cca2dfdc1c35)", sda.Name, sda.Spec.Serial, sda.Spec.WWN)
	}
	if sda.Labels[LabelNode] != "n1" {
		t.Errorf("ata-DISK_A labels = %v, want %s=n1", sda.Labels, LabelNode)
	}
	sdb := blockDevice(t, kube, "/dev/disk/by-id/usb-Bridge_B-0:0")
	if sdb.Name != "n1-bridge-b" || sdb.Spec.Serial != "SETBEFORE" {
		t.Errorf("usb-Bridge_B-0:0 %s spec serial %q, want n1-bridge-b keeping SETBEFORE", sdb.Name, sdb.Spec.Serial)
	}
}
