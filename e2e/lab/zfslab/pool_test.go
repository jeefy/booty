package zfslab

import (
	"context"
	"errors"
	"testing"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func TestByID(t *testing.T) {
	if got := ByIDName("LABN1D1"); got != "ata-QEMU_HARDDISK_LABN1D1" {
		t.Errorf("ByIDName = %q", got)
	}
	if got := ByIDPath("LABN2D1"); got != "/dev/disk/by-id/ata-QEMU_HARDDISK_LABN2D1" {
		t.Errorf("ByIDPath = %q", got)
	}
}

// statusWithLeaves parses a zpool status -jp document of a two-way mirror
// whose leaves are the -part1 links of LABN1D1 and LABN1D2.
func statusWithLeaves(t *testing.T) zexec.PoolStatus {
	t.Helper()
	doc := `{
  "output_version": {"command": "zpool status", "vers_major": 0, "vers_minor": 1},
  "pools": {
    "tank": {
      "name": "tank", "state": "ONLINE", "pool_guid": "123", "error_count": "0",
      "vdevs": {
        "tank": {
          "name": "tank", "vdev_type": "root", "guid": "123", "class": "normal", "state": "ONLINE",
          "vdevs": {
            "mirror-0": {
              "name": "mirror-0", "vdev_type": "mirror", "guid": "456", "class": "normal", "state": "ONLINE",
              "vdevs": {
                "ata-QEMU_HARDDISK_LABN1D1-part1": {
                  "name": "ata-QEMU_HARDDISK_LABN1D1-part1", "vdev_type": "disk", "guid": "11111111111111111111",
                  "path": "/dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1-part1", "class": "normal", "state": "ONLINE"
                },
                "ata-QEMU_HARDDISK_LABN1D2-part1": {
                  "name": "ata-QEMU_HARDDISK_LABN1D2-part1", "vdev_type": "disk", "guid": "222",
                  "path": "/dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D2-part1", "class": "normal", "state": "OFFLINE"
                }
              }
            }
          }
        }
      }
    }
  }
}`
	pools, err := zexec.ParseZpoolStatus([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 {
		t.Fatalf("pools = %d, want 1", len(pools))
	}
	return pools[0]
}

func TestLeafBySerialAndGUID(t *testing.T) {
	st := statusWithLeaves(t)
	l, ok := LeafBySerial(st.Root, "LABN1D2")
	if !ok || l.State != "OFFLINE" || VdevGUID(l) != "222" {
		t.Errorf("LABN1D2 = %+v, %v", l, ok)
	}
	l, ok = LeafBySerial(st.Root, "LABN1D1")
	if !ok || VdevGUID(l) != "11111111111111111111" {
		t.Errorf("LABN1D1 GUID = %q, %v; want the unsigned value back", VdevGUID(l), ok)
	}
	if _, ok := LeafBySerial(st.Root, "LABN1D"); ok {
		t.Error("a serial prefix matched a leaf")
	}
	if _, ok := LeafBySerial(st.Root, "LABN1D3"); ok {
		t.Error("LABN1D3 is not in the pool")
	}
}

func TestPoolCreateCLIMatchesFixture(t *testing.T) {
	spec := readFixture[zfsv1.ZFSPool](t, "pool-tank.yaml").Spec
	got, err := PoolCreateCLI(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := "zpool create -o ashift=12 tank mirror /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1 /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D2"
	if got != want {
		t.Errorf("PoolCreateCLI =\n%s\nwant\n%s", got, want)
	}
	if spec.Vdevs[0].Devices[0] != "ata-QEMU_HARDDISK_LABN1D1" {
		t.Error("PoolCreateCLI changed the spec's device list")
	}
}

func TestRunnerQuotesArgv(t *testing.T) {
	var got string
	r := Runner(func(_ context.Context, script string) (string, error) {
		got = script
		return "out", errors.New("boom")
	})
	out, err := r.Run(context.Background(), "zfs", "get", "-H", "-o", "value", "type,mountpoint", "tank/my data")
	if string(out) != "out" || err == nil {
		t.Errorf("Run = %q, %v", out, err)
	}
	if want := "zfs get -H -o value type,mountpoint 'tank/my data'"; got != want {
		t.Errorf("script = %q, want %q", got, want)
	}
	var _ zexec.Runner = r
}
