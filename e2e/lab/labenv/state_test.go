package labenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultStateRoot(t *testing.T) {
	t.Setenv("LAB_STATE", "")
	if got := DefaultStateRoot(); got != "/var/tmp/booty-lab" {
		t.Fatalf("DefaultStateRoot() = %q", got)
	}
	dir := t.TempDir()
	t.Setenv("LAB_STATE", dir)
	if got := DefaultStateRoot(); got != dir {
		t.Fatalf("DefaultStateRoot() with LAB_STATE = %q, want %q", got, dir)
	}
}

func TestStatePaths(t *testing.T) {
	s := State{Root: "/lab"}
	t.Setenv("XDG_CACHE_HOME", "/cache")
	for _, tc := range []struct{ got, want string }{
		{s.Path("a", "b"), "/lab/a/b"},
		{s.SSHKey(), "/lab/ssh/id_ed25519"},
		{s.KnownHosts(), "/lab/ssh/known_hosts"},
		{s.CADir(), "/lab/ca"},
		{s.BinDir(), "/lab/bin"},
		{s.BootyDataDir(), "/lab/booty-data"},
		{s.VMDir("node1"), "/lab/vms/node1"},
		{s.CheckpointDir(3), "/lab/checkpoints/phase3"},
		{s.RunsDir(), "/lab/runs"},
		{s.CacheDir(), "/cache/booty-lab"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestEnsureLayout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	s := State{Root: root}
	if err := os.MkdirAll(s.Path("ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{root, s.BinDir(), s.BootyDataDir(), s.Path("vms"), s.Path("checkpoints"), s.RunsDir(), s.CacheDir()} {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() {
			t.Errorf("%s: not a directory (%v)", d, err)
		}
	}
	for _, d := range []string{s.Path("ssh"), s.CADir()} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %o, want 700", d, fi.Mode().Perm())
		}
	}
}
