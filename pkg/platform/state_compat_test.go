package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStateDropsPXEEnabled checks that state.json no longer carries
// pxeEnabled and that a state file written by an older Booty, which has it,
// still opens (B11).
func TestStateDropsPXEEnabled(t *testing.T) {
	raw, err := json.Marshal(DefaultState(ModeSolo, "10.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pxeEnabled") {
		t.Fatalf("state JSON still has pxeEnabled: %s", raw)
	}

	dir := t.TempDir()
	old := `{"mode":"solo","controlPlaneEndpoint":"10.0.0.1","pxeEnabled":true}`
	if err := os.WriteFile(filepath.Join(dir, StateFileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(dir, ModeSolo, "10.0.0.1")
	if err != nil {
		t.Fatalf("Open a state file with pxeEnabled: %v", err)
	}
	if got := m.State().Mode; got != ModeSolo {
		t.Fatalf("mode = %q, want solo", got)
	}
}
