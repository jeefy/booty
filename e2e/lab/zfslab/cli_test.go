package zfslab

import (
	"reflect"
	"strings"
	"testing"
)

// The texts below follow printPreview (cmd/bootyctl/zfs.go:166-193)
// line by line.

const poolPreview = `ZFSPool tank on node1

Commands:
  zpool create -o ashift=12 tank mirror /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1 /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D2

Confirm with: --confirm "tank"
`

const stripePreview = `ZFSPool backup on node2

Commands:
  zpool create -o ashift=12 backup /dev/disk/by-id/ata-QEMU_HARDDISK_LABN2D1

Guardrails:
  [Warn] NoRedundancy: data vdev 0 has no redundancy; any disk failure loses the pool

Confirm with: --confirm "backup"
`

const blockedPreview = `ZFSPool (new) on node1

Commands:
  zpool create tank mirror /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1

Guardrails:
  [Block] InvalidVdev: vdev 0: a mirror needs at least 2 devices
  [Warn] Ashift: ashift is not set; ZFS will trust the disks' reported sector size (set 12 for 4K disks, 13 for most SSDs)

BLOCKED by guardrails.
`

const jobCreated = `ZFSJob dataset-rollback-b2k4x on node1

Commands:
  zfs rollback tank/data@lab-p5-a
  # rollback discards every change made after the snapshot

Confirm with: --confirm "tank/data"

created ZFSJob booty-zfs/dataset-rollback-b2k4x (dry run)
`

const gitopsPreview = `ZFSDataset tank-gitops on node1

Commands:
  zfs create -o compression=zstd tank/gitops

GitOps-managed by booty-zfs; commit this patch to its source:
  spec:
    path: tank/gitops

Confirm with: --confirm "tank/gitops"
`

func TestParsePreview(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want Preview
	}{
		{"pool", poolPreview, Preview{
			Header:      "ZFSPool tank on node1",
			Commands:    []string{"zpool create -o ashift=12 tank mirror /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1 /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D2"},
			ConfirmName: "tank",
		}},
		{"warn", stripePreview, Preview{
			Header:      "ZFSPool backup on node2",
			Commands:    []string{"zpool create -o ashift=12 backup /dev/disk/by-id/ata-QEMU_HARDDISK_LABN2D1"},
			Findings:    []Finding{{"Warn", "NoRedundancy", "data vdev 0 has no redundancy; any disk failure loses the pool"}},
			ConfirmName: "backup",
		}},
		{"blocked", blockedPreview, Preview{
			Header:   "ZFSPool (new) on node1",
			Commands: []string{"zpool create tank mirror /dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1"},
			Findings: []Finding{
				{"Block", "InvalidVdev", "vdev 0: a mirror needs at least 2 devices"},
				{"Warn", "Ashift", "ashift is not set; ZFS will trust the disks' reported sector size (set 12 for 4K disks, 13 for most SSDs)"},
			},
			Blocked: true,
		}},
		{"job", jobCreated, Preview{
			Header:      "ZFSJob dataset-rollback-b2k4x on node1",
			Commands:    []string{"zfs rollback tank/data@lab-p5-a", "# rollback discards every change made after the snapshot"},
			ConfirmName: "tank/data",
		}},
		{"gitops", gitopsPreview, Preview{
			Header:      "ZFSDataset tank-gitops on node1",
			Commands:    []string{"zfs create -o compression=zstd tank/gitops"},
			ConfirmName: "tank/gitops",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePreview(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParsePreview =\n%#v\nwant\n%#v", got, tt.want)
			}
		})
	}
}

func TestPreviewBlocks(t *testing.T) {
	p, err := ParsePreview(blockedPreview)
	if err != nil {
		t.Fatal(err)
	}
	if b := p.Blocks(); len(b) != 1 || b[0].Code != "InvalidVdev" {
		t.Errorf("Blocks = %v, want the InvalidVdev finding only", b)
	}
	p, err = ParsePreview(stripePreview)
	if err != nil {
		t.Fatal(err)
	}
	if b := p.Blocks(); b != nil {
		t.Errorf("Blocks = %v, want none", b)
	}
}

func TestParsePreviewErrors(t *testing.T) {
	for name, in := range map[string]string{
		"empty":       "\n\n",
		"no commands": "ZFSPool tank on node1\n",
		"bad finding": "ZFSPool tank\n\nCommands:\n  zpool create\n\nGuardrails:\n  nonsense\n",
		"bad confirm": "ZFSPool tank\n\nCommands:\n  zpool create\n\nConfirm with: --confirm tank\n",
	} {
		if _, err := ParsePreview(in); err == nil {
			t.Errorf("%s: ParsePreview succeeded, want an error", name)
		}
	}
}

func TestParseApplied(t *testing.T) {
	kind, name, err := ParseApplied("applied ZFSPool tank\n")
	if err != nil || kind != "ZFSPool" || name != "tank" {
		t.Errorf("ParseApplied = %q, %q, %v", kind, name, err)
	}
	if _, _, err := ParseApplied("committed zfs/resources/zfsdatasets/tank-gitops.yaml (abc); Argo CD syncs it\n"); err == nil {
		t.Error("ParseApplied accepted a committed line")
	}
}

func TestParseJobCreated(t *testing.T) {
	ns, name, dry, err := ParseJobCreated(jobCreated)
	if err != nil || ns != "booty-zfs" || name != "dataset-rollback-b2k4x" || !dry {
		t.Errorf("ParseJobCreated = %q, %q, %v, %v", ns, name, dry, err)
	}
	ns, name, dry, err = ParseJobCreated("ZFSJob pool-scrub-q7w2m on node1\n\nCommands:\n  zpool scrub tank\n\ncreated ZFSJob booty-zfs/pool-scrub-q7w2m\n")
	if err != nil || ns != "booty-zfs" || name != "pool-scrub-q7w2m" || dry {
		t.Errorf("ParseJobCreated = %q, %q, %v, %v", ns, name, dry, err)
	}
	if _, _, _, err := ParseJobCreated(poolPreview); err == nil || !strings.Contains(err.Error(), "created ZFSJob") {
		t.Errorf("ParseJobCreated without the line: %v", err)
	}
}

func TestParseZFSGet(t *testing.T) {
	in := "compression\tzstd\tlocal\nrecordsize\t1M\tlocal\natime\toff\tlocal\nmountpoint\t/tank/data\tdefault\n"
	got, err := ParseZFSGet(in)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Prop{
		"compression": {"zstd", "local"},
		"recordsize":  {"1M", "local"},
		"atime":       {"off", "local"},
		"mountpoint":  {"/tank/data", "default"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseZFSGet = %v, want %v", got, want)
	}
	for _, bad := range []string{"", "compression zstd local\n"} {
		if _, err := ParseZFSGet(bad); err == nil {
			t.Errorf("ParseZFSGet(%q) succeeded", bad)
		}
	}
}
