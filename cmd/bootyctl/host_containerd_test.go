package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/platform"
)

// B24: up and join write k0s's containerd registry drop-in before k0s
// starts. Their writes need root and systemd, so the dry runs pin that each
// command names it; pkg/cluster/k0s pins its contents.
const wantUpDropIn = "\n--- /etc/k0s/containerd.d/booty-registry.toml ---\n" +
	"version = 3\n\n[plugins.\"io.containerd.cri.v1.images\".registry]\n  config_path = \"/etc/containerd/certs.d\"\n"

func TestUpDryRunPrintsContainerdDropIn(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	out, err := runCLI(t, "", "up", "--dry-run", "--endpoint", "192.0.2.10")
	if err != nil {
		t.Fatalf("up --dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, wantUpDropIn) {
		t.Errorf("up --dry-run lacks %q:\n%s", wantUpDropIn, out)
	}
}

func TestJoinDryRunNamesContainerdDropIn(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	stubHostChecks(t, platform.UsrLocal, false, nil)
	out, err := runJoin(t, srv.URL, "--dry-run")
	if err != nil {
		t.Fatalf("join --dry-run: %v\n%s", err, out)
	}
	if want := "write /etc/k0s/containerd.d/booty-registry.toml"; !strings.Contains(out, want) {
		t.Errorf("join --dry-run lacks %q:\n%s", want, out)
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("dry run enrolled %d time(s)", n)
	}
}

// k0s restarts containerd on every write in its containerd.d directory, even
// one with the same bytes, so a re-run of up or join leaves a drop-in that
// already holds the contents alone (B24).
func TestWriteK0sFileKeepsAnUnchangedFile(t *testing.T) {
	f := k0s.ContainerdRegistryFile()
	f.Path = filepath.Join(t.TempDir(), "containerd.d", "booty-registry.toml")
	var out bytes.Buffer
	if err := writeK0sFile(&out, f); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if first.Mode() != 0o644 || out.Len() != 0 {
		t.Fatalf("first write: mode %v, output %q", first.Mode(), out.String())
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(f.Path, old, old); err != nil {
		t.Fatal(err)
	}

	if err := writeK0sFile(&out, f); err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) || !second.ModTime().Equal(old) {
		t.Errorf("an unchanged drop-in was rewritten: same file %v, mtime %v, want %v", os.SameFile(first, second), second.ModTime(), old)
	}
	if want := "Keeping " + f.Path + " (unchanged)\n"; out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}

	if err := os.Chmod(f.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := writeK0sFile(&out, f); err != nil {
		t.Fatal(err)
	}
	fixed, err := os.Stat(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Mode() != 0o644 || out.Len() != 0 {
		t.Errorf("a drop-in with the wrong mode: mode %v, output %q", fixed.Mode(), out.String())
	}

	f.Contents += "# changed\n"
	if err := writeK0sFile(&out, f); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(f.Path); err != nil || string(got) != f.Contents {
		t.Errorf("a changed drop-in was not rewritten: %q, %v", got, err)
	}
	if strings.Contains(out.String(), "Keeping") {
		t.Errorf("a changed drop-in printed Keeping: %q", out.String())
	}
}
