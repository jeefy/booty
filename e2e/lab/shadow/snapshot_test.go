package shadow

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotDiff(t *testing.T) {
	root := t.TempDir()
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	write(t, filepath.Join(root, "hardware.json"), "{}", 0o600)
	write(t, filepath.Join(root, "config", "ignition.yaml"), "variant: flatcar", 0o600)
	write(t, filepath.Join(root, "undionly.kpxe"), "pxe", 0o644)
	write(t, filepath.Join(root, "gone.txt"), "x", 0o644)
	if err := os.Symlink("undionly.kpxe", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"hardware.json", "config/ignition.yaml", "undionly.kpxe", "gone.txt"} {
		if err := os.Chtimes(filepath.Join(root, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	before, err := Snapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if e := before["config/ignition.yaml"]; e.Type != 'f' || e.Size != 16 || e.Mode != 0o600 {
		t.Fatalf("entry = %+v", e)
	}
	if e := before["link"]; e.Type != 'l' || e.Link != "undionly.kpxe" {
		t.Fatalf("link entry = %+v", e)
	}
	if _, ok := before["."]; ok {
		t.Fatal("snapshot lists the root")
	}

	// What a run does: rewrite hardware.json, add auth/ and platform/, chmod
	// one file, delete one, and touch a directory (ignored).
	write(t, filepath.Join(root, "hardware.json"), "{}", 0o600)
	write(t, filepath.Join(root, "auth", "notify.token"), "secret", 0o600)
	if err := os.Mkdir(filepath.Join(root, "platform"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "undionly.kpxe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "config", "new.tmp"), "", 0o600)
	if err := os.Remove(filepath.Join(root, "config", "new.tmp")); err != nil {
		t.Fatal(err)
	}
	after, err := Snapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	got := Diff(before, after)
	want := []Change{
		{"auth", Added}, {"auth/notify.token", Added}, {"gone.txt", Removed},
		{"hardware.json", Changed}, {"platform", Added}, {"undionly.kpxe", Changed},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Diff =\n%v\nwant\n%v", got, want)
	}

	base := []Change{{"hardware.json", Changed}, {"undionly.kpxe", Added}}
	extra := Extra(got, base)
	wantExtra := []Change{{"auth", Added}, {"auth/notify.token", Added}, {"gone.txt", Removed}, {"platform", Added}, {"undionly.kpxe", Changed}}
	if !slices.Equal(extra, wantExtra) {
		t.Fatalf("Extra =\n%v\nwant\n%v", extra, wantExtra)
	}

	in, out := SplitDir(extra, "auth")
	if !slices.Equal(in, []Change{{"auth", Added}, {"auth/notify.token", Added}}) || len(out) != 3 {
		t.Fatalf("SplitDir = %v | %v", in, out)
	}
	if s := (Change{"auth", Added}).String(); s != "added auth" {
		t.Fatalf("String = %q", s)
	}
}

func TestFilesUnder(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "auth", "notify.token"), "s", 0o600)
	write(t, filepath.Join(root, "auth", "sub", "session.key"), "s", 0o600)
	write(t, filepath.Join(root, "platform", "state.json"), "{}", 0o600)
	write(t, filepath.Join(root, "hardware.json"), "{}", 0o600)
	if err := os.Mkdir(filepath.Join(root, "platform", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := FilesUnder(root, "auth", "platform", "cluster")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"auth/notify.token", "auth/sub/session.key", "platform/state.json"}
	if !slices.Equal(got, want) {
		t.Fatalf("FilesUnder = %v, want %v", got, want)
	}
}

func TestRollbackProbe(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "auth", "session.key"), "s", 0o600)
	write(t, filepath.Join(root, "cluster", "pki", "ca.key"), "s", 0o600)
	write(t, filepath.Join(root, "hardware.json"), "{}", 0o600)
	write(t, filepath.Join(root, "flatcar", "stable", "x.vmlinuz"), "k", 0o644)
	got, err := RollbackProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"auth/session.key", "auth/shadow-canary", "cluster/pki/ca.key", "cluster/shadow-canary", "hardware.json", "platform/shadow-canary"}
	if !slices.Equal(got, want) {
		t.Fatalf("RollbackProbe = %v, want %v", got, want)
	}
	empty := t.TempDir()
	if _, err := RollbackProbe(empty); err == nil || !strings.Contains(err.Error(), "hardware.json") {
		t.Fatalf("RollbackProbe(no hardware.json) = %v, want an error naming hardware.json", err)
	}
	if files, err := FilesUnder(empty, rollbackTrees...); err != nil || len(files) != 0 {
		t.Errorf("RollbackProbe wrote %v (%v) into a clone without hardware.json", files, err)
	}
}

func TestAuthViolations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes []Change
		want    []Change
	}{
		{"nothing", nil, nil},
		{"audit log created with auth/", []Change{{"auth", Added}, {"auth/audit.jsonl", Added}}, nil},
		{"audit log appended", []Change{{"auth/audit.jsonl", Changed}}, nil},
		{"rotated audit log", []Change{{"auth/audit.jsonl", Changed}, {"auth/audit.jsonl.1", Added}}, nil},
		{"notify token", []Change{{"auth", Added}, {"auth/notify.token", Added}}, []Change{{"auth", Added}, {"auth/notify.token", Added}}},
		{"audit log and session key", []Change{{"auth", Added}, {"auth/audit.jsonl", Added}, {"auth/session.key", Added}}, []Change{{"auth/session.key", Added}}},
		{"other audit file", []Change{{"auth/audit.jsonl", Changed}, {"auth/audit.jsonl.2", Added}}, []Change{{"auth/audit.jsonl.2", Added}}},
		{"audit log removed", []Change{{"auth/audit.jsonl", Removed}}, []Change{{"auth/audit.jsonl", Removed}}},
		{"rotated audit log removed", []Change{{"auth/audit.jsonl.1", Removed}}, []Change{{"auth/audit.jsonl.1", Removed}}},
		{"auth mode changed", []Change{{"auth", Changed}}, []Change{{"auth", Changed}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AuthViolations(tc.changes); !slices.Equal(got, tc.want) {
				t.Errorf("AuthViolations(%v) = %v, want %v", tc.changes, got, tc.want)
			}
		})
	}
}
