package zfslab

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// nodeTools are commands the lab's node scripts must not need: Bluefin
// Server nodes lack them (see e2e/lab/bootstrap/layout_test.go).
var nodeTools = []string{"awk", "find", "xargs"}

// restrictedPath returns a PATH holding only the named host commands, so a
// script that needs anything else fails as it would on a node.
func restrictedPath(t *testing.T, tools ...string) string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("host lacks %s: %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func TestTreeStateScript(t *testing.T) {
	bin := restrictedPath(t, "bash", "stat", "sort")
	dir := filepath.Join(t.TempDir(), "p 5")
	write := func(name, data string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("hello.txt", "a\n")
	write("sub/deep/x.txt", "x\n")
	write(".hidden", "h\n")

	script := TreeStateScript(dir)
	for _, tool := range nodeTools {
		if strings.Contains(script, tool) {
			t.Errorf("TreeStateScript uses %s, which Bluefin Server nodes lack:\n%s", tool, script)
		}
	}
	state := func() string {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "bash"), "-c", script)
		cmd.Env = []string{"PATH=" + bin}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("TreeStateScript: %v\n%s", err, out)
		}
		return string(out)
	}

	base := state()
	for _, want := range []string{" .\n", " hello.txt\n", " sub/deep/x.txt\n", " .hidden\n", " sub\n"} {
		if !strings.Contains(base, want) {
			t.Errorf("state lacks a line ending %q:\n%s", want, base)
		}
	}
	if again := state(); again != base {
		t.Fatalf("state of an unchanged tree changed:\n%s\nthen\n%s", base, again)
	}

	old := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"mtime", func() {
			if err := os.Chtimes(filepath.Join(dir, "hello.txt"), old, old); err != nil {
				t.Fatal(err)
			}
		}},
		{"size", func() { write("hello.txt", "a\nb\n") }},
		{"new file", func() { write("new.txt", "") }},
		{"nested", func() { write("sub/deep/x.txt", "xy\n") }},
		{"removed", func() {
			if err := os.Remove(filepath.Join(dir, ".hidden")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		before := state()
		tc.change()
		if after := state(); after == before {
			t.Errorf("%s: state did not change:\n%s", tc.name, after)
		}
	}
}

func TestDigests(t *testing.T) {
	bin := restrictedPath(t, "sha256sum")
	dir := t.TempDir()
	files := map[string]string{"a.bin": "a\n", "b c.bin": strings.Repeat("z", 4096), "empty": ""}
	var paths, want []string
	for _, name := range []string{"a.bin", "b c.bin", "empty"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
		sum := sha256.Sum256([]byte(files[name]))
		want = append(want, hex.EncodeToString(sum[:]))
	}
	out, err := exec.Command(filepath.Join(bin, "sha256sum"), append([]string{"--"}, paths...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Digests(string(out))
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Digests(%q) = %q, %v, want %q", out, got, err, want)
	}

	for _, bad := range []string{"", "\n", "nothex  ./a\n", strings.Repeat("a", 63) + "  ./a\n"} {
		if got, err := Digests(bad); err == nil {
			t.Errorf("Digests(%q) = %q, want an error", bad, got)
		}
	}
}
