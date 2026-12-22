//go:build linux

package platform

import (
	"path/filepath"
	"testing"
)

func TestOnReadOnlyFS(t *testing.T) {
	dir := t.TempDir()
	if OnReadOnlyFS(dir) {
		t.Errorf("OnReadOnlyFS(%s) = true for a writable temp dir", dir)
	}
	if OnReadOnlyFS(filepath.Join(dir, "missing", "child")) {
		t.Errorf("OnReadOnlyFS on a missing child of a writable dir = true")
	}
}

func TestMountReadOnlyStatfsError(t *testing.T) {
	if mountReadOnly(filepath.Join(t.TempDir(), "missing")) {
		t.Error("mountReadOnly must report false when statfs fails")
	}
}
