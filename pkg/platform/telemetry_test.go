package platform

import (
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/fleet"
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

// gatewayListener is a listener of homelab-gateway.
type gatewayListener struct {
	Name     string `yaml:"name"`
	Protocol string `yaml:"protocol"`
	Port     int    `yaml:"port"`
	Hostname string `yaml:"hostname"`
}

// gatewayListeners returns the listeners of the Gateway in manifest.
func gatewayListeners(t *testing.T, manifest string) []gatewayListener {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Listeners []gatewayListener `yaml:"listeners"`
			} `yaml:"spec"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			t.Fatal("no Gateway in the gateway manifest")
		}
		if err != nil {
			t.Fatal(err)
		}
		if doc.Kind == "Gateway" {
			return doc.Spec.Listeners
		}
	}
}

// listenerServes reports whether a listener hostname (exact or "*."
// wildcard) matches host.
func listenerServes(hostname, host string) bool {
	if rest, ok := strings.CutPrefix(hostname, "*"); ok {
		return strings.HasSuffix(host, rest) && len(host) > len(rest)
	}
	return hostname == host
}

// F20: the device collector must send to a port on which homelab-gateway
// serves telemetry.<fleet domain> with TLS passthrough (the device's mTLS
// ends at the flightctl telemetry gateway).
func TestTelemetryEndpointOnFleetListener(t *testing.T) {
	st := telemetryState(t)
	host, port, err := net.SplitHostPort(fleet.TelemetryEndpoint(st.FleetDomain()))
	if err != nil {
		t.Fatal(err)
	}
	var ports []int
	for _, l := range gatewayListeners(t, renderGatewayManifest(st)) {
		if l.Protocol == "TLS" && listenerServes(l.Hostname, host) {
			ports = append(ports, l.Port)
			if strconv.Itoa(l.Port) == port {
				return
			}
		}
	}
	t.Errorf("devices send telemetry to %s:%s, but homelab-gateway serves %s over TLS only on ports %v", host, port, host, ports)
}
