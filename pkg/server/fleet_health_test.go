package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/platform"
)

// telemetryPlatform is a platform manager with the fleet addon and
// workstation telemetry on.
func telemetryPlatform(t *testing.T) *platform.Manager {
	t.Helper()
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(func(st *platform.State) error {
		st.Monitoring = platform.MonitoringPrometheus
		st.Networking.Exposure, st.Networking.Domain = platform.ExposureCustom, "home.lan"
		st.Addons.Fleet = platform.FleetConfig{Enabled: true, Telemetry: true, Issuer: "https://idp.example.com"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return pm
}

// F19: the collector checks the telemetry gateway's certificate against
// the CA file its config names, so the provider must ship that file, and
// its content is Flight Control's CA bundle (GET /api/v1/enrollmentconfig).
func TestTelemetryConfigCarriesFleetCA(t *testing.T) {
	s, fk := fleetTestServer(t)
	if w := fleetDo(s, "GET", "/api/fleet/telemetryconfig", ""); w.Code != http.StatusConflict {
		t.Fatalf("without a platform: %d %s", w.Code, w.Body)
	}
	s.setPlatformManager(telemetryPlatform(t))
	w := fleetDo(s, "GET", "/api/fleet/telemetryconfig", "")
	if w.Code != http.StatusOK {
		t.Fatalf("telemetryconfig: %d %s", w.Code, w.Body)
	}
	var got struct {
		Name     string `json:"name"`
		Provider struct {
			Name   string `json:"name"`
			Inline []struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			} `json:"inline"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range got.Provider.Inline {
		files[f.Path] = f.Content
	}
	var cfg struct {
		Exporters struct {
			OTLP struct {
				Endpoint string            `yaml:"endpoint"`
				TLS      map[string]string `yaml:"tls"`
			} `yaml:"otlp"`
		} `yaml:"exporters"`
	}
	if err := yaml.Unmarshal([]byte(files["/etc/otelcol/config.yaml"]), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Exporters.OTLP.Endpoint != "telemetry.fleet.home.lan:443" {
		t.Errorf("collector endpoint %q", cfg.Exporters.OTLP.Endpoint)
	}
	caFile := cfg.Exporters.OTLP.TLS["ca_file"]
	if files[caFile] != string(fk.CAPEM()) {
		t.Errorf("the provider writes %q (the collector's ca_file) as %q, want Flight Control's CA bundle", caFile, files[caFile])
	}
	if !slices.Contains(fk.Requests, "GET /api/v1/enrollmentconfig") {
		t.Errorf("Booty did not read the CA from the enrollment config: %v", fk.Requests)
	}
	var hooks []string
	for p := range files {
		if strings.HasPrefix(p, "/etc/flightctl/hooks.d/afterupdating/") {
			hooks = append(hooks, p)
		}
	}
	if len(hooks) != 1 {
		t.Errorf("the provider ships afterupdating hooks %v, want one that reloads the agent", hooks)
	}

	fk.Mu.Lock()
	fk.EnrollmentCA = []byte("not a cert")
	fk.Mu.Unlock()
	if w := fleetDo(s, "GET", "/api/fleet/telemetryconfig", ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a bad enrollment CA: %d %s, want 503", w.Code, w.Body)
	}
	pm := telemetryPlatform(t)
	if _, err := pm.UpdateConfig(func(st *platform.State) error { st.Addons.Fleet.Telemetry = false; return nil }); err != nil {
		t.Fatal(err)
	}
	s.setPlatformManager(pm)
	if w := fleetDo(s, "GET", "/api/fleet/telemetryconfig", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "telemetry is off") {
		t.Errorf("telemetry off: %d %s, want 409 telemetry is off", w.Code, w.Body)
	}
}
