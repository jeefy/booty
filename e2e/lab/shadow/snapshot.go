package shadow

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Entry is what Snapshot keeps of one path. Contents are not hashed: a
// Booty data dir holds multi-GB release images, and a rewrite shows in
// the size or the mtime anyway.
type Entry struct {
	Type    byte // 'f' regular file, 'd' directory, 'l' symlink, 'o' other
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
	Link    string
}

// Snapshot walks root and returns its entries keyed by slash-separated
// path relative to root. root itself is not listed.
func Snapshot(root string) (map[string]Entry, error) {
	out := map[string]Entry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		e := Entry{Type: 'o', Mode: fi.Mode().Perm(), Size: fi.Size(), ModTime: fi.ModTime()}
		switch {
		case fi.Mode().IsRegular():
			e.Type = 'f'
		case fi.IsDir():
			e = Entry{Type: 'd', Mode: fi.Mode().Perm()}
		case fi.Mode()&fs.ModeSymlink != 0:
			e.Type = 'l'
			if e.Link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		out[filepath.ToSlash(rel)] = e
		return nil
	})
	return out, err
}

// same reports whether e and o are the same entry. Directories compare by
// type and mode only.
func (e Entry) same(o Entry) bool {
	return e.Type == o.Type && e.Mode == o.Mode && e.Size == o.Size && e.ModTime.Equal(o.ModTime) && e.Link == o.Link
}

// ChangeKind says how a path changed between two snapshots.
type ChangeKind string

// Change kinds.
const (
	Added   ChangeKind = "added"
	Removed ChangeKind = "removed"
	Changed ChangeKind = "changed"
)

// Change is one changed path.
type Change struct {
	Path string
	Kind ChangeKind
}

func (c Change) String() string { return string(c.Kind) + " " + c.Path }

// Diff lists the paths that differ from before to after, sorted by path.
// Directories only count as changed when their type or mode changes, so a
// file created and removed again leaves no trace.
func Diff(before, after map[string]Entry) []Change {
	var out []Change
	for p, a := range after {
		b, ok := before[p]
		switch {
		case !ok:
			out = append(out, Change{p, Added})
		case !a.same(b):
			out = append(out, Change{p, Changed})
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			out = append(out, Change{p, Removed})
		}
	}
	slices.SortFunc(out, func(x, y Change) int { return strings.Compare(x.Path, y.Path) })
	return out
}

// Extra returns the changes of pr that base does not have with the same
// path and kind: what the #104 run did to its clone beyond what v1.1.0 did
// to its own.
func Extra(pr, base []Change) []Change {
	var out []Change
	for _, c := range pr {
		if !slices.Contains(base, c) {
			out = append(out, c)
		}
	}
	return out
}

// SplitDir splits changes into those at or below dir and the rest.
func SplitDir(changes []Change, dir string) (in, out []Change) {
	for _, c := range changes {
		if c.Path == dir || strings.HasPrefix(c.Path, dir+"/") {
			in = append(in, c)
		} else {
			out = append(out, c)
		}
	}
	return in, out
}

// AuthAuditLog is the one auth/ file the shadow run's #104 (--platform=off,
// --auth=none) may add or append to (S1): Booty records every mutating
// request on a non-public route there in every mode, an anonymous
// POST /register included. At 8 MB it is rotated to AuthAuditLog+".1", the
// same log.
const AuthAuditLog = "auth/audit.jsonl"

// AuthViolations returns the auth/ changes shadow/no-auth-platform-off
// fails on: all of them except an added or changed audit log (AuthAuditLog
// or its ".1" rotation), and except the added auth directory itself when
// that log is in it.
func AuthViolations(changes []Change) []Change {
	isAudit := func(c Change) bool {
		return (c.Path == AuthAuditLog || c.Path == AuthAuditLog+".1") && c.Kind != Removed
	}
	audit := slices.ContainsFunc(changes, isAudit)
	var out []Change
	for _, c := range changes {
		if isAudit(c) || (audit && c.Path == "auth" && c.Kind == Added) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// FilesUnder lists the regular files below each of dirs in root, as sorted
// slash-separated relative paths. A missing dir contributes nothing.
func FilesUnder(root string, dirs ...string) ([]string, error) {
	var out []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return err
				}
				out = append(out, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	slices.Sort(out)
	return out, nil
}

// rollbackTrees and rollbackFiles are what shadow check 5 probes on a
// rollback clone: the data-dir trees that hold the homelab release's
// secrets and the cluster CA, and the hardware map. A rolled-back release
// must serve none of them over TFTP or /data/.
var (
	rollbackTrees = []string{"auth", "platform", "cluster"}
	rollbackFiles = []string{"hardware.json"}
)

// RollbackProbe writes a canary into each of rollbackTrees under root, so
// the probe is meaningful when #104 left a tree empty, and returns the files
// to probe: every regular file under rollbackTrees plus rollbackFiles, sorted
// and slash-separated. A missing rollbackFiles entry is an error, returned
// before any canary is written, because a production copy always has its
// hardware map: a clone without it is broken, not a release that failed.
func RollbackProbe(root string) ([]string, error) {
	for _, f := range rollbackFiles {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			return nil, fmt.Errorf("the rollback clone has no %s: %w", f, err)
		}
	}
	for _, dir := range rollbackTrees {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(root, dir, "shadow-canary"), []byte("canary\n"), 0o600); err != nil {
			return nil, err
		}
	}
	files, err := FilesUnder(root, rollbackTrees...)
	if err != nil {
		return nil, err
	}
	files = append(files, rollbackFiles...)
	slices.Sort(files)
	return files, nil
}
