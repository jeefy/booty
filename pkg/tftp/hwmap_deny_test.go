package tftp

import (
	"os"
	"path/filepath"
	"strings"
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
	r, err := h.open("hw.json")
	if err == nil {
		readAll(t, r)
		t.Error("hw.json (the hardware map) must not be served over TFTP")
	} else if !strings.Contains(err.Error(), "is not served") {
		t.Errorf("error %q, want the deny list's \"is not served\"", err)
	}
}
