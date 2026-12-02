package exec

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Snapshot is one line of `zfs list -Hp -t snapshot -o
// name,guid,creation,<prop>`.
type Snapshot struct {
	// Name is dataset@snap.
	Name     string
	GUID     string
	Creation time.Time
	// Prop is the requested user property ("-" when unset).
	Prop string
}

// Dataset returns the part of Name before '@'.
func (s Snapshot) Dataset() string { d, _, _ := strings.Cut(s.Name, "@"); return d }

// Short returns the part of Name after '@'.
func (s Snapshot) Short() string { _, n, _ := strings.Cut(s.Name, "@"); return n }

// SnapshotArgs is the zfs argv listing the snapshots directly under
// dataset with property prop.
func SnapshotArgs(dataset, prop string) []string {
	if prop == "" {
		prop = "type"
	}
	return []string{"list", "-Hp", "-t", "snapshot", "-d", "1", "-s", "createtxg", "-o", "name,guid,creation," + prop, dataset}
}

// ParseSnapshots parses SnapshotArgs output (oldest first).
func ParseSnapshots(b []byte) ([]Snapshot, error) {
	var out []Snapshot
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) < 4 {
			return nil, fmt.Errorf("zfs list snapshots: malformed line %q", l)
		}
		c, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("zfs list snapshots: creation %q: %w", f[2], err)
		}
		out = append(out, Snapshot{Name: f[0], GUID: f[1], Creation: time.Unix(c, 0).UTC(), Prop: f[3]})
	}
	return out, nil
}

// ListSnapshots runs and parses SnapshotArgs.
func ListSnapshots(ctx context.Context, r Runner, dataset, prop string) ([]Snapshot, error) {
	b, err := r.Run(ctx, "zfs", SnapshotArgs(dataset, prop)...)
	if err != nil {
		return nil, err
	}
	return ParseSnapshots(b)
}

// DiffEntry is one line of `zfs diff -FHt`.
type DiffEntry struct {
	Time float64 `json:"time"`
	// Change is - (removed), + (created), M (modified) or R (renamed).
	Change string `json:"change"`
	// Type is the file type indicator: F file, / directory, @ symlink,
	// B block device, C char device, P pipe, = socket, > door, | event port.
	Type    string `json:"type"`
	Path    string `json:"path"`
	NewPath string `json:"newPath,omitempty"`
}

// ParseDiff parses `zfs diff -FHt` output. Paths keep zfs's \ooo escapes
// for non-printable bytes.
func ParseDiff(b []byte) ([]DiffEntry, error) {
	out := []DiffEntry{}
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if l == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) < 4 {
			return nil, fmt.Errorf("zfs diff: malformed line %q", l)
		}
		t, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			return nil, fmt.Errorf("zfs diff: time %q: %w", f[0], err)
		}
		e := DiffEntry{Time: t, Change: f[1], Type: f[2], Path: f[3]}
		if len(f) > 4 {
			e.NewPath = f[4]
		}
		out = append(out, e)
	}
	return out, nil
}
