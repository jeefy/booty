package platform

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// telemetryState is fleetState with workstation telemetry on (which needs
// the Prometheus monitoring stack).
func telemetryState(t *testing.T) State {
	t.Helper()
	st := fleetState()
	st.Monitoring = MonitoringPrometheus
	st.Addons.Fleet.Telemetry = true
	if err := ValidateState(st); err != nil {
		t.Fatal(err)
	}
	return st
}

// F18: chart 0.184.1 runs otel/opentelemetry-collector-contrib 0.166.0,
// which turns on the Beta gate
// exporter.prometheus.DisableResourceToTelemetryConversion. With the gate
// on, any resource_to_telemetry_conversion block fails config validation and
// the collector crash-loops; resource_constant_labels with included ["*"] is
// the documented equivalent of enabled: true.
func TestTelemetryCollectorPrometheusExporter(t *testing.T) {
	files := RenderAddonFiles("http://git/r.git", telemetryState(t))
	var v struct {
		Config struct {
			Exporters struct {
				Prometheus map[string]any `yaml:"prometheus"`
			} `yaml:"exporters"`
		} `yaml:"config"`
	}
	if err := yaml.Unmarshal(files["fleet-telemetry/values.yaml"], &v); err != nil {
		t.Fatal(err)
	}
	prom := v.Config.Exporters.Prometheus
	if prom == nil {
		t.Fatal("collector values have no prometheus exporter")
	}
	if _, ok := prom["resource_to_telemetry_conversion"]; ok {
		t.Errorf("prometheus exporter sets resource_to_telemetry_conversion, which collector-contrib 0.166.0 rejects: %v", prom)
	}
	labels, _ := prom["resource_constant_labels"].(map[string]any)
	included, _ := labels["included"].([]any)
	if !slices.Equal(included, []any{"*"}) {
		t.Errorf("resource_constant_labels.included = %v, want [*] (every resource attribute becomes a label)", labels["included"])
	}
	if got := prom["translation_strategy"]; got != "UnderscoreEscapingWithSuffixes" {
		t.Errorf("translation_strategy = %v, want UnderscoreEscapingWithSuffixes (the rules use suffixed metric names)", got)
	}
}
