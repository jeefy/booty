//go:build e2e

package e2e_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// fakeM is a stand-in for *testing.M whose Run calls the func.
type fakeM func() int

func (f fakeM) Run() int { return f() }

// TestRunRemovesBinDir: run removes the binaries' temp dir on every
// return path, because TestMain calls os.Exit only after run has
// returned (S4).
func TestRunRemovesBinDir(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		buildErr error
		want     int
	}{
		{"tests pass", 0, nil, 0},
		{"tests fail", 1, nil, 1},
		{"build fails", 0, errors.New("fake build error"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			var dir string
			m := fakeM(func() int {
				if _, err := os.Stat(filepath.Join(dir, "booty")); err != nil {
					t.Errorf("bin dir gone while the tests run: %v", err)
				}
				return tc.code
			})
			got := run(m, func(d string) error {
				dir = d
				if err := os.WriteFile(filepath.Join(d, "booty"), []byte("bin"), 0o755); err != nil {
					return err
				}
				return tc.buildErr
			})
			if got != tc.want {
				t.Errorf("run = %d, want %d", got, tc.want)
			}
			if dir == "" {
				t.Fatal("run never called build")
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("bin dir %s still exists after run (stat err %v)", dir, err)
			}
		})
	}
}
