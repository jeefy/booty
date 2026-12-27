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
	if !strings.Contains(OTelConfig("x"), "/etc/otelcol/certs/otel.crt") {
		t.Error("certs")
	}
	tp.SetTelemetry("", false)
	if tp.HasTelemetry() || len(tp.Spec["config"].([]any)) != 1 {
		t.Error("not removed")
	}
}

// F20: homelab-gateway serves telemetry.<fleet domain> only on its fleet-tls
// listener (TLS passthrough, port 443); nothing listens on 4317 there.
func TestTelemetryEndpoint(t *testing.T) {
	if got, want := TelemetryEndpoint("a.b."), "telemetry.a.b:443"; got != want {
		t.Errorf("TelemetryEndpoint(a.b.) = %s, want %s", got, want)
	}
	if !strings.Contains(OTelConfig(TelemetryEndpoint("a.b")), "endpoint: telemetry.a.b:443\n") {
		t.Error("the collector config does not send to port 443")
	}
}
