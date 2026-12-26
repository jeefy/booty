package zfslab

import (
	"testing"
	"time"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func names(snaps []zexec.Snapshot) []string {
	out := make([]string, len(snaps))
	for i, s := range snaps {
		out[i] = s.Short()
	}
	return out
}

func TestPolicySnapshots(t *testing.T) {
	out := "tank/data@autosnap_2026-12-21_10:01:00_frequent\t1\t1798000000\tbooty-zfs/lab-frequent\n" +
		"tank/data@autosnap_2026-12-21_10:02:00_frequent\t2\t1798000060\tbooty-zfs/other\n" +
		"tank/data@manual\t3\t1798000070\t-\n" +
		"tank/data@autosnap_garbage\t4\t1798000080\tbooty-zfs/lab-frequent\n" +
		"tank/data@autosnap_2026-12-21_10:03:00_frequent\t5\t1798000120\tbooty-zfs/lab-frequent\n"
	snaps, err := zexec.ParseSnapshots([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	got := names(PolicySnapshots(snaps, "booty-zfs/lab-frequent"))
	want := []string{"autosnap_2026-12-21_10:01:00_frequent", "autosnap_2026-12-21_10:03:00_frequent"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("PolicySnapshots = %v, want %v", got, want)
	}
}

func TestReplSnapshots(t *testing.T) {
	out := "backup/tank-data@booty-repl_lab-node2_20261221T100000Z\t1\t1798000000\t-\n" +
		"backup/tank-data@booty-repl_lab-node2-bad_20261221T100100Z\t2\t1798000060\t-\n" +
		"backup/tank-data@booty-repl_lab-node2_notatime\t3\t1798000070\t-\n" +
		"backup/tank-data@booty-repl_lab-node2_20261221T100200Z\t4\t1798000120\t-\n"
	snaps, err := zexec.ParseSnapshots([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	got := names(ReplSnapshots(snaps, "lab-node2"))
	if len(got) != 2 || got[0] != "booty-repl_lab-node2_20261221T100000Z" || got[1] != "booty-repl_lab-node2_20261221T100200Z" {
		t.Errorf("ReplSnapshots = %v", got)
	}
	if got := names(ReplSnapshots(snaps, "lab-node2-bad")); len(got) != 1 {
		t.Errorf("ReplSnapshots(lab-node2-bad) = %v", got)
	}
}

func TestReplSnapshotTime(t *testing.T) {
	ts, ok := ReplSnapshotTime("lab-node2", "booty-repl_lab-node2_20261221T100203Z")
	if !ok || !ts.Equal(time.Date(2026, 12, 21, 10, 2, 3, 0, time.UTC)) {
		t.Errorf("ReplSnapshotTime = %v, %v", ts, ok)
	}
	for _, short := range []string{
		"booty-repl_lab-node2-bad_20261221T100203Z",
		"booty-repl_lab-node2_2026-12-21",
		"autosnap_2026-12-21_10:01:00_frequent",
	} {
		if _, ok := ReplSnapshotTime("lab-node2", short); ok {
			t.Errorf("ReplSnapshotTime(%q) matched", short)
		}
	}
}
