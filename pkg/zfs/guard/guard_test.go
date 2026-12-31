package guard

import (
	"testing"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func codes(fs Findings) map[string]Severity {
	m := map[string]Severity{}
	for _, f := range fs {
		m[f.Code] = f.Severity
	}
	return m
}

func i32(v int32) *int32 { return &v }

func TestDevices(t *testing.T) {
	f := Facts{Devices: map[string]Device{
		"/dev/disk/by-id/ata-smr":  {Path: "/dev/disk/by-id/ata-smr", SMR: true},
		"/dev/disk/by-id/usb-x":    {Path: "/dev/disk/by-id/usb-x", Bus: "usb"},
		"ata-used":                 {Path: "/dev/disk/by-id/ata-used", Pool: "tank"},
		"/dev/disk/by-id/ata-free": {Path: "/dev/disk/by-id/ata-free"},
	}}
	got := codes(Devices([]string{"/dev/disk/by-id/ata-smr", "/dev/disk/by-id/usb-x", "/dev/disk/by-id/ata-used", "/dev/disk/by-id/ata-free", "/tmp/file"}, f))
	want := map[string]Severity{CodeSMR: Warn, CodeUSB: Warn, CodeDeviceInPool: Block}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %v want %v", k, got[k], v)
		}
	}
	if !Devices([]string{"a", "a"}, f).Blocked() {
		t.Error("duplicate device must block")
	}
}

func TestVdevs(t *testing.T) {
	cases := []struct {
		v     zfsv1.Vdev
		code  string
		sev   Severity
		clean bool
	}{
		{v: zfsv1.Vdev{Class: "special", Layout: "stripe", Devices: []string{"a"}}, code: CodeNonRedundant, sev: Block},
		{v: zfsv1.Vdev{Class: "dedup", Layout: "mirror", Devices: []string{"a"}}, code: CodeNonRedundant, sev: Block},
		{v: zfsv1.Vdev{Class: "special", Layout: "mirror", Devices: []string{"a", "b"}}, clean: true},
		{v: zfsv1.Vdev{Class: "data", Layout: "stripe", Devices: []string{"a"}}, code: CodeNoRedundancy, sev: Warn},
		{v: zfsv1.Vdev{Layout: "raidz2", Devices: []string{"a", "b", "c", "d"}}, clean: true},
		{v: zfsv1.Vdev{Class: "log", Layout: "stripe", Devices: []string{"a"}}, clean: true},
		{v: zfsv1.Vdev{Class: "data", Layout: "mirror"}, code: CodeInvalidVdev, sev: Block},
	}
	for i, c := range cases {
		got := Vdevs([]zfsv1.Vdev{c.v})
		if c.clean {
			if len(got) != 0 {
				t.Errorf("%d: %v", i, got)
			}
			continue
		}
		if codes(got)[c.code] != c.sev {
			t.Errorf("%d: got %v", i, got)
		}
	}
}

func TestAshiftCapacityDedupConfirm(t *testing.T) {
	if codes(Ashift(nil))[CodeAshift] != Warn || codes(Ashift(i32(9)))[CodeAshift] != Warn || Ashift(i32(12)) != nil {
		t.Error("ashift")
	}
	if Capacity(Pool{Name: "t", SizeBytes: 100, AllocBytes: 80}) != nil || codes(Capacity(Pool{Name: "t", SizeBytes: 100, AllocBytes: 81}))[CodeCapacity] != Warn {
		t.Error("capacity")
	}
	const tib = int64(1) << 40
	if codes(DedupRAM(10*tib, 8<<30, ""))[CodeDedupRAM] != Warn {
		t.Error("10TiB dedup on 8GiB must warn")
	}
	if DedupRAM(10*tib, 8<<30, "auto") != nil || DedupRAM(100<<30, 64<<30, "") != nil {
		t.Error("quota or small pool must not warn")
	}
	if !Confirm(true, "", "tank").Blocked() || !Confirm(true, "tan", "tank").Blocked() || Confirm(true, "tank", "tank") != nil || Confirm(false, "", "tank") != nil {
		t.Error("confirm")
	}
}

func TestPoolCreate(t *testing.T) {
	spec := zfsv1.ZFSPoolSpec{PoolName: "tank", Ashift: i32(12), FastDedup: &zfsv1.FastDedup{Enabled: true},
		Vdevs: []zfsv1.Vdev{{Class: "data", Layout: "mirror", Devices: []string{"a", "b"}}}}
	f := Facts{MemTotalBytes: 1 << 30, Devices: map[string]Device{"a": {SizeBytes: 4 << 40}, "b": {SizeBytes: 4 << 40, Pool: "old"}}}
	got := PoolCreate(spec, []string{"a", "b"}, f)
	if !got.Blocked() || codes(got)[CodeDedupRAM] != Warn {
		t.Fatalf("got %v", got)
	}
	if got.String() == "" || len(got.Of(Block)) != 1 {
		t.Fatalf("got %v", got)
	}
}
