package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// TestPlatformConfigTakesTypedDexConnector: POST /platform/config takes a
// connector config with lists and bools and stores their types (A6).
func TestPlatformConfigTakesTypedDexConnector(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Options{Platform: pm})
	body := `{"addons":{"dex":{"enabled":true,"bootyURL":"https://booty.lab.booty.test","connector":{"type":"github","id":"github","name":"GitHub","config":{"clientID":"123","orgs":[{"name":"o","teams":["t"]}],"loadAllGroups":true}}}}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /platform/config = %d %s", rec.Code, rec.Body)
	}
	want := `{"clientID":"123","loadAllGroups":true,"orgs":[{"name":"o","teams":["t"]}]}`
	if got, _ := json.Marshal(pm.State().Addons.Dex.Connector.Config); string(got) != want {
		t.Errorf("stored connector config %s, want %s", got, want)
	}
}
