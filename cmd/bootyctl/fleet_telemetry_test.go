package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// telemetryProviderJSON is the provider the stub Booty serves at
// /api/fleet/telemetryconfig.
const telemetryProviderJSON = `{"name":"booty-telemetry","inline":[{"path":"/etc/otelcol/certs/ca.crt","mode":420,"content":"server CA"}]}`

// stubTelemetryServer is a Booty API with fleet bluefin (one other config
// provider) and telemetry on; it records each request body by method and
// path.
func stubTelemetryServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.Method+" "+r.URL.Path] = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/fleet/status":
			_, _ = w.Write([]byte(`{"domain":"fleet.home.lan","telemetry":true}`))
		case "GET /api/fleet/telemetryconfig":
			_, _ = w.Write([]byte(`{"name":"booty-telemetry","provider":` + telemetryProviderJSON + `}`))
		case "GET /api/fleet/fleets/bluefin":
			_, _ = w.Write([]byte(`{"fleet":{"metadata":{"name":"bluefin"},"spec":{"template":{"spec":{"config":[{"name":"motd","inline":[{"path":"/etc/motd","content":"hi"}]}]}}}}}`))
		case "PUT /api/fleet/fleets/bluefin":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// putConfig is spec.template.spec.config of the fleet a PUT body carries.
func putConfig(t *testing.T, body string) []any {
	t.Helper()
	var put struct {
		Fleet struct {
			Spec struct {
				Template struct {
					Spec struct {
						Config []any `json:"config"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"fleet"`
	}
	if err := json.Unmarshal([]byte(body), &put); err != nil {
		t.Fatalf("PUT body %q: %v", body, err)
	}
	return put.Fleet.Spec.Template.Spec.Config
}

// F19: the provider carries Flight Control's CA, which only Booty's server
// reads, so `fleet telemetry <fleet>` puts the server's provider in the
// fleet instead of building one.
func TestFleetTelemetryUsesServerProvider(t *testing.T) {
	srv, got := stubTelemetryServer(t)
	out, err := runCLI(t, "", "--server", srv.URL, "fleet", "telemetry", "bluefin")
	if err != nil || !strings.HasSuffix(out, "updated bluefin\n") {
		t.Fatalf("fleet telemetry bluefin: %v\n%s", err, out)
	}
	var want any
	if err := json.Unmarshal([]byte(telemetryProviderJSON), &want); err != nil {
		t.Fatal(err)
	}
	cfgs := putConfig(t, got["PUT /api/fleet/fleets/bluefin"])
	if len(cfgs) != 2 || !reflect.DeepEqual(cfgs[1], want) {
		t.Errorf("PUT config %v, want motd and the server's provider %v", cfgs, want)
	}

	delete(got, "GET /api/fleet/telemetryconfig")
	if out, err := runCLI(t, "", "--server", srv.URL, "fleet", "telemetry", "bluefin", "--off"); err != nil {
		t.Fatalf("--off: %v\n%s", err, out)
	}
	if cfgs := putConfig(t, got["PUT /api/fleet/fleets/bluefin"]); len(cfgs) != 1 {
		t.Errorf("--off PUT config %v, want only motd", cfgs)
	}
	if _, ok := got["GET /api/fleet/telemetryconfig"]; ok {
		t.Error("--off fetched the provider")
	}

	if out, err := runCLI(t, "", "--server", srv.URL, "fleet", "telemetry", "bluefin", "--domain", "other.lan"); err == nil || !strings.Contains(err.Error(), "--domain") {
		t.Errorf("--domain with a fleet: err %v, want one naming --domain\n%s", err, out)
	}
	if out, err := runCLI(t, "", "--server", srv.URL, "fleet", "telemetry", "--off"); err == nil || !strings.Contains(err.Error(), "--off") {
		t.Errorf("--off without a fleet: err %v\n%s", err, out)
	}
}
