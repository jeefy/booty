package labenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWriteFileScript(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	file := filepath.ToSlash(filepath.Join(dir, "sub", "it's.env"))
	content := "A='quoted' $HOME `x`\n\\n\"double\"\nlast line without newline"
	for _, mode := range []os.FileMode{0o600, 0o644} {
		out, err := exec.Command("bash", "-c", WriteFileScript(file, content, mode)).CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, out)
		}
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != content {
			t.Errorf("content = %q, want %q", got, content)
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("mode = %o, want %o", fi.Mode().Perm(), mode)
		}
	}
	left, err := filepath.Glob(filepath.Join(dir, "sub", "*.env.*"))
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %v %v", left, err)
	}
}
