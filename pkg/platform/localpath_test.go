package platform

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/config"
)

// TestLocalPathStorageDirOutsideDataDir keeps local-path volumes out of the
// tree Booty serves (S7): new hosts put them outside DefaultDataDir, and the
// directory older hosts keep theirs in stays on the deny list.
func TestLocalPathStorageDirOutsideDataDir(t *testing.T) {
	if !filepath.IsAbs(LocalPathStorageDir) || filepath.Clean(LocalPathStorageDir) != LocalPathStorageDir {
		t.Fatalf("LocalPathStorageDir %q must be a clean absolute path", LocalPathStorageDir)
	}
	if LocalPathStorageDir == DefaultDataDir || strings.HasPrefix(LocalPathStorageDir, DefaultDataDir+"/") {
		t.Errorf("LocalPathStorageDir %q is inside DefaultDataDir %q, which /data/ and TFTP serve", LocalPathStorageDir, DefaultDataDir)
	}
	if want := `"paths": ["` + LocalPathStorageDir + `"]`; !strings.Contains(string(LocalPathManifest("")), want) {
		t.Errorf("LocalPathManifest(\"\") has no %s", want)
	}
	if legacy := filepath.Join(DefaultDataDir, config.LocalPathDir); legacy != "/var/lib/booty/local-path" {
		t.Errorf("DefaultDataDir/config.LocalPathDir is %q, want /var/lib/booty/local-path, the storage dir of hosts set up before the move", legacy)
	}
	if !config.DeniedDataPathFor(config.LocalPathDir+"/pvc-1_ns_claim/data", "hardware.json") {
		t.Errorf("%s/ must stay denied: hosts set up before the move keep their volumes there", config.LocalPathDir)
	}
}
