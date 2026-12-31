package versions

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/state"
	"github.com/spf13/viper"
)

func TestSweepStaleTemp(t *testing.T) {
	dir := setupVerify(t)
	write := func(rel string, age time.Duration) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fresh := write("flatcar/1.0/kernel.1.tmp", 0)
	busy := write("coreos/1.0/kernel.2.tmp", 0)
	topFresh := write("secureboot/x.3.tmp", 0)
	topOld := write("secureboot/y.4.tmp", time.Hour)
	keep := write("flatcar/1.0/kernel", time.Hour)

	unlock, ok := state.TryLockCoreOSUpdate()
	if !ok {
		t.Fatal("coreos lock busy")
	}
	SweepStaleTemp()
	unlock()

	for p, want := range map[string]bool{fresh: false, busy: true, topFresh: true, topOld: false, keep: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v want %v", p, err == nil, want)
		}
	}
}

// TestSweepStaleTempSkipsLocalPathVolumes checks that the startup sweep
// leaves alone the local-path volumes older homelab hosts keep in the data
// dir: their temp files belong to the cluster's workloads (S9). It runs over
// every spelling of --dataDir, relative and with trailing slashes, since the
// skip only matches the walked path when both are cleaned the same way.
func TestSweepStaleTempSkipsLocalPathVolumes(t *testing.T) {
	dir := setupVerify(t)
	write := func(t *testing.T, rel string) string {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-time.Hour)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name    string
		dataDir string
		chdir   bool
	}{
		{name: "absolute", dataDir: dir},
		{name: "trailing slash", dataDir: dir + "/"},
		{name: "double slash", dataDir: dir + "//"},
		{name: "dot segment", dataDir: dir + "/./"},
		{name: "relative", dataDir: "./" + filepath.Base(dir) + "/", chdir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.chdir {
				t.Chdir(filepath.Dir(dir))
			}
			viper.Set(config.DataDir, tc.dataDir)
			volume := write(t, config.LocalPathDir+"/pvc-1_gitea_gitea-data/gitea/queues/000001.tmp")
			stale := write(t, "secureboot/y.4.tmp")

			SweepStaleTemp()

			if _, err := os.Stat(volume); err != nil {
				t.Errorf("--dataDir %q: the sweep removed %s from a local-path volume: %v", tc.dataDir, volume, err)
			}
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Errorf("--dataDir %q: %s: stat err=%v, want it swept", tc.dataDir, stale, err)
			}
		})
	}
}
