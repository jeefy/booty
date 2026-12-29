package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"

	"github.com/jeefy/booty/pkg/config"
)

// TestDataHandlerDeniesAbsoluteHardwareMap covers S8: BOOTY_HARDWAREMAP=/hw.json
// loads <dataDir>/hw.json, so /data/hw.json must stay denied.
func TestDataHandlerDeniesAbsoluteHardwareMap(t *testing.T) {
	srv, dir := newTestServer(t)
	viper.Set(config.HardwareMap, "/hw.json")
	t.Cleanup(func() { viper.Set(config.HardwareMap, "hardware.json") })
	if err := os.WriteFile(filepath.Join(dir, "hw.json"), []byte(`{"canary":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/data/hw.json", "/data//hw.json", "/data/config/../hw.json"} {
		if r := do(t, http.MethodGet, srv.URL+p, ""); r.status != http.StatusNotFound {
			t.Errorf("%s: status %d want 404 (body=%q)", p, r.status, r.body)
		}
	}
}
