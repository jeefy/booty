//go:build linux

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCheckWritable(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(file, "a"), filepath.Join(file, "b")
	got := checkWritable(
		filepath.Join(root, "missing", "child"), // nearest ancestor is the writable root
		a,
		a+"/", // the same directory after filepath.Clean: reported once
		b,
	)
	want := []string{
		"cannot create " + a + ": " + file + " is not a directory",
		"cannot create " + b + ": " + file + " is not a directory",
	}
	if !slices.Equal(got, want) {
		t.Errorf("checkWritable =\n%q\nwant\n%q", got, want)
	}
	// root is writable, so this is where a create-and-check probe would
	// succeed and leave something behind.
	if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Errorf("checkWritable created %s (stat err %v)", filepath.Join(root, "missing"), err)
	}
	if got := checkWritable(); len(got) != 0 {
		t.Errorf("checkWritable() = %q, want none", got)
	}
}

func TestCheckWritableReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write to a 0555 directory")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "bin")
	want := []string{"cannot write " + target + ": " + dir + ": permission denied"}
	if got := checkWritable(target); !slices.Equal(got, want) {
		t.Errorf("checkWritable = %q, want %q", got, want)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("checkWritable created %s (stat err %v)", target, err)
	}
}
