package zfslab

import (
	"fmt"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/zfs/agent"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// `bootyctl zfs snapshots list|browse|diff` print the agent's JSON answer
// re-rendered as YAML (jsonToYAML, cmd/bootyctl/zfs.go:430-437). Decode
// that output with DecodeYAML into the types below.

// SnapshotList is the answer of `bootyctl zfs snapshots list <dataset>`
// (agent handleSnapshots, pkg/zfs/agent/browse.go:217-238).
type SnapshotList struct {
	Dataset   string         `json:"dataset"`
	Snapshots []SnapshotItem `json:"snapshots"`
}

// SnapshotItem is one snapshot of a SnapshotList, which is oldest first.
type SnapshotItem struct {
	// Name is the part after '@'.
	Name     string    `json:"name"`
	GUID     string    `json:"guid"`
	Creation time.Time `json:"creation"`
}

// Keys renders the list as "<name> <guid>" lines, oldest first.
func (l SnapshotList) Keys() []string {
	out := make([]string, 0, len(l.Snapshots))
	for _, s := range l.Snapshots {
		out = append(out, s.Name+" "+s.GUID)
	}
	return out
}

// SnapshotKeys renders snapshots from zexec.ListSnapshots the way
// SnapshotList.Keys does, to compare the API's list with the host's.
func SnapshotKeys(snaps []zexec.Snapshot) []string {
	out := make([]string, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, s.Short()+" "+s.GUID)
	}
	return out
}

// Listing is the answer of `bootyctl zfs snapshots browse <dataset>
// <snapshot> [path]` (agent handleBrowse, browse.go:240-285).
type Listing struct {
	Path      string                `json:"path"`
	Entries   []agent.SnapshotEntry `json:"entries"`
	Truncated bool                  `json:"truncated"`
}

// Summary maps each entry's name to "file <size>" for a regular file and
// to its type (dir, symlink or other) for anything else.
func (l Listing) Summary() map[string]string {
	out := make(map[string]string, len(l.Entries))
	for _, e := range l.Entries {
		if e.Type == "file" {
			out[e.Name] = fmt.Sprintf("file %d", e.Size)
			continue
		}
		out[e.Name] = e.Type
	}
	return out
}

// Diff is the answer of `bootyctl zfs snapshots diff <dataset> <from>
// [to]` (agent handleDiff, browse.go:321-365); To is "" for a diff
// against the live dataset.
type Diff struct {
	Dataset   string            `json:"dataset"`
	From      string            `json:"from"`
	To        string            `json:"to"`
	Entries   []zexec.DiffEntry `json:"entries"`
	Truncated bool              `json:"truncated"`
}

// Changes maps each entry to "<change><type>", such as "+F" for a created
// file or "M/" for a modified directory (zfs diff -F). zfs diff prints
// absolute paths; the keys are relative to mountpoint ("." for the
// mountpoint itself), and paths outside it stay absolute. A rename is
// keyed by its old path and its value ends in " -> <new path>".
func (d Diff) Changes(mountpoint string) map[string]string {
	prefix := strings.TrimSuffix(mountpoint, "/") + "/"
	rel := func(p string) string {
		if p+"/" == prefix {
			return "."
		}
		if r, ok := strings.CutPrefix(p, prefix); ok {
			return r
		}
		return p
	}
	out := make(map[string]string, len(d.Entries))
	for _, e := range d.Entries {
		v := e.Change + e.Type
		if e.NewPath != "" {
			v += " -> " + rel(e.NewPath)
		}
		out[rel(e.Path)] = v
	}
	return out
}
