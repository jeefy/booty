package zfslab

import (
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/zfs/agent"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// replTimeLayout is the time suffix of a replication snapshot name
// (pkg/zfs/agent/replication.go:524).
const replTimeLayout = "20060102T150405Z"

// PolicySnapshots keeps the snapshots a ZFSSnapshotPolicy took: those
// whose agent.PropPolicy value is owner ("<namespace>/<name>") and whose
// name parses as a policy snapshot name. List them with
// zexec.ListSnapshots(ctx, r, dataset, agent.PropPolicy).
func PolicySnapshots(snaps []zexec.Snapshot, owner string) []zexec.Snapshot {
	var out []zexec.Snapshot
	for _, s := range snaps {
		if s.Prop != owner {
			continue
		}
		if _, _, ok := agent.ParseSnapshotName(s.Short()); ok {
			out = append(out, s)
		}
	}
	return out
}

// ReplSnapshots keeps the snapshots pipeline's replication runs created,
// by name: booty-repl_<pipeline>_<20060102T150405Z>. Names are matched
// rather than agent.PropReplication because the target side's received
// snapshots do not carry the source's user property.
func ReplSnapshots(snaps []zexec.Snapshot, pipeline string) []zexec.Snapshot {
	var out []zexec.Snapshot
	for _, s := range snaps {
		if _, ok := ReplSnapshotTime(pipeline, s.Short()); ok {
			out = append(out, s)
		}
	}
	return out
}

// ReplSnapshotTime is the UTC time in the name of one of pipeline's
// replication snapshots; ok is false for any other name.
func ReplSnapshotTime(pipeline, short string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(short, agent.ReplicationPrefix+pipeline+"_")
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(replTimeLayout, rest)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
