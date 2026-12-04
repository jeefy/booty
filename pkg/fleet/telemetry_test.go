package fleet

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSetTelemetry(t *testing.T) {
	tp := FleetTemplate{Spec: map[string]any{"config": []any{map[string]any{"name": "other"}}}}
	tp.SetTelemetry("fleet.home.lan", true)
	tp.SetTelemetry("fleet.home.lan", true)
	cfgs := tp.Spec["config"].([]any)
	if len(cfgs) != 2 || !tp.HasTelemetry() {
		t.Fatalf("config %v", cfgs)
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte(OTelConfig(TelemetryEndpoint("fleet.home.lan."))), &m); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(OTelConfig("x"), "/etc/otelcol/certs/otel.crt") || TelemetryEndpoint("a.b.") != "telemetry.a.b:4317" {
		t.Error("endpoint/certs")
	}
	tp.SetTelemetry("", false)
	if tp.HasTelemetry() || len(tp.Spec["config"].([]any)) != 1 {
		t.Error("not removed")
	}
}
