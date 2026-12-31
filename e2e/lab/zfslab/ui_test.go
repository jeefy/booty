package zfslab

import (
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labtest"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func TestRanOne(t *testing.T) {
	run := func(statuses ...string) []labtest.PlaywrightTest {
		names := []string{"pools", "disks", "snapshots"}
		var out []labtest.PlaywrightTest
		for i, s := range statuses {
			out = append(out, labtest.PlaywrightTest{Title: names[i] + ": a check", Status: s})
		}
		return out
	}
	if err := RanOne(run("skipped", "passed", "skipped"), "disks"); err != nil {
		t.Errorf("RanOne(disks passed) = %v", err)
	}
	if err := RanOne(run("skipped", "failed", "skipped"), "disks"); err != nil {
		t.Errorf("RanOne(disks failed) = %v; labtest reports the failure itself", err)
	}
	for _, tc := range []struct {
		tests []labtest.PlaywrightTest
		name  string
		want  string
	}{
		{run("skipped", "skipped", "skipped"), "disks", "0 of 3 tests ran"},
		{run("passed", "passed", "skipped"), "disks", "2 of 3 tests ran"},
		{run("passed", "skipped", "skipped"), "disks", `ran "pools: a check", not the disks test`},
		{nil, "disks", "0 of 0 tests ran"},
	} {
		err := RanOne(tc.tests, tc.name)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("RanOne() = %v, want an error with %q", err, tc.want)
		}
	}
}

func TestVdevLines(t *testing.T) {
	vdevs := []zfsv1.Vdev{
		{Class: "data", Layout: "mirror", Devices: []string{"ata-QEMU_HARDDISK_LABN1D1", "ata-QEMU_HARDDISK_LABN1D2"}},
		{Devices: []string{"ata-QEMU_HARDDISK_LABN1D3"}},
		{Class: "special", Layout: "mirror", Devices: []string{"nvme-a", "nvme-b"}},
		{Class: "cache", Devices: []string{"nvme-cache"}},
	}
	want := []string{"mirror: ata-QEMU_HARDDISK_LABN1D1, ata-QEMU_HARDDISK_LABN1D2", "stripe: ata-QEMU_HARDDISK_LABN1D3",
		"special mirror: nvme-a, nvme-b", "cache stripe: nvme-cache"}
	if got := VdevLines(vdevs); !slices.Equal(got, want) {
		t.Errorf("VdevLines() = %q, want %q", got, want)
	}
	if got := VdevLines(nil); len(got) != 0 {
		t.Errorf("VdevLines(nil) = %q", got)
	}
}
