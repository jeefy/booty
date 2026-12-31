package infra

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/versions"
)

// fakeRelease writes a release directory that versions.LoadBluefinManifest
// accepts: manifest.json plus every file it names.
func fakeRelease(t *testing.T, dir, version string) {
	t.Helper()
	m := versions.BluefinManifest{
		Version:    version,
		NetbootUKI: versions.BluefinNetbootUKI(version),
		DDI:        versions.BluefinDDI(version),
		Sysexts:    map[string]versions.BluefinSysext{"zfs": {File: "zfs_" + version + ".raw", Sha256: "00"}},
		SHA256Sums: map[string]string{},
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Files() {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRelease(t *testing.T) {
	dir := t.TempDir()
	fakeRelease(t, dir, "26.12.4748")
	if err := checkRelease(dir, "26.12.4748"); err != nil {
		t.Fatalf("complete release: %v", err)
	}
	if err := checkRelease(dir, "26.12.9999"); err == nil {
		t.Error("a release of another version passed")
	}
	if err := os.Truncate(filepath.Join(dir, "zfs_26.12.4748.raw"), 0); err != nil {
		t.Fatal(err)
	}
	if err := checkRelease(dir, "26.12.4748"); err == nil {
		t.Error("an empty sysext passed")
	}
	if err := os.Remove(filepath.Join(dir, "zfs_26.12.4748.raw")); err != nil {
		t.Fatal(err)
	}
	if err := checkRelease(dir, "26.12.4748"); err == nil {
		t.Error("a missing sysext passed")
	}
	// A directory with an entry has a non-zero size on every filesystem.
	if err := os.MkdirAll(filepath.Join(dir, "zfs_26.12.4748.raw", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkRelease(dir, "26.12.4748"); err == nil {
		t.Error("a directory in place of the sysext passed")
	}
	if err := checkRelease(t.TempDir(), "26.12.4748"); err == nil {
		t.Error("an empty directory passed")
	}
}

func TestSeedArgs(t *testing.T) {
	want := []string{
		"--dataDir=/c/.seed",
		"--serverIP=10.77.0.1",
		"--httpPort=18080",
		"--tftpPort=16969",
		"--bluefinVersion=26.12.4748",
		"--flatcarChannel=none",
		"--coreOSChannel=none",
		"--platform=off",
		"--auth=none",
	}
	if got := seedArgs("/c/.seed", "26.12.4748"); !slices.Equal(got, want) {
		t.Errorf("seedArgs:\n got %q\nwant %q", got, want)
	}
}

func TestEnsureBluefinFromCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	v := testVersions()
	cached := filepath.Join(BluefinCacheDir(env.State), "26.12.4748")
	fakeRelease(t, cached, "26.12.4748")

	// The cache is complete, so no seed Booty runs: the binary does not exist.
	for range 2 {
		if err := EnsureBluefin(context.Background(), env, v, "/nonexistent/booty"); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(env.State.BootyDataDir(), "bluefin")
	if err := checkRelease(filepath.Join(dir, "26.12.4748"), "26.12.4748"); err != nil {
		t.Fatalf("data dir release: %v", err)
	}
	for _, link := range []string{"current", "lastGood"} {
		target, err := os.Readlink(filepath.Join(dir, link))
		if err != nil || target != "26.12.4748" {
			t.Errorf("%s -> %q (%v), want 26.12.4748", link, target, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Errorf("data dir bluefin/ holds %d entries, want the release and two links", len(entries))
	}
}
