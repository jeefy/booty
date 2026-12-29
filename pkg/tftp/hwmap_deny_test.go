package tftp

import (
	"os"
	"path/filepath"
	"testing"
)

// TestOpenDeniesAbsoluteHardwareMap covers S8: an absolute hardware map
// path names <dataDir>/hw.json, which TFTP must not serve.
func TestOpenDeniesAbsoluteHardwareMap(t *testing.T) {
	dir := setupDataDir(t)
	if err := os.WriteFile(filepath.Join(dir, "hw.json"), []byte(`{"canary":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{HardwareMap: "/hw.json"})
	if r, err := h.open("hw.json"); err == nil {
		readAll(t, r)
		t.Error("hw.json (the hardware map) must not be served over TFTP")
	}
}
