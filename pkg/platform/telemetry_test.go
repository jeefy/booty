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
	if got := prom["metric_expiration"]; got != "30m" {
		t.Errorf("metric_expiration = %v, want 30m (the exporter keeps a series that long after its last sample)", got)
	}
}

// gatewayListener is a listener of homelab-gateway.
type gatewayListener struct {
	Name     string `yaml:"name"`
	Protocol string `yaml:"protocol"`
	Port     int    `yaml:"port"`
	Hostname string `yaml:"hostname"`
	TLS      struct {
		Mode string `yaml:"mode"`
	} `yaml:"tls"`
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
				if l.TLS.Mode != "Passthrough" {
					t.Errorf("listener %s serves %s:%s with TLS mode %q, want Passthrough (the device's mTLS ends at the flightctl telemetry gateway)", l.Name, host, port, l.TLS.Mode)
				}
				return
			}
		}
	}
	t.Errorf("devices send telemetry to %s:%s, but homelab-gateway serves %s over TLS only on ports %v", host, port, host, ports)
}

// F21: while telemetry is on, Booty's flightctl values set an env on the
// telemetry gateway that names the forward, and drop it when telemetry is
// off, so the toggle changes the gateway's pod template (no helm needed).
func TestTelemetryForwardEnv(t *testing.T) {
	forwardEnv := func(st State) []string {
		t.Helper()
		var v struct {
			TelemetryGateway struct {
				ExtraEnvs []struct {
					Name  string `yaml:"name"`
					Value string `yaml:"value"`
				} `yaml:"extraEnvs"`
			} `yaml:"telemetryGateway"`
		}
		if err := yaml.Unmarshal(RenderAddonFiles("http://git/r.git", st)["flightctl/values.yaml"], &v); err != nil {
			t.Fatal(err)
		}
		var vals []string
		for _, e := range v.TelemetryGateway.ExtraEnvs {
			if e.Name == TelemetryForwardEnv {
				vals = append(vals, e.Value)
			}
		}
		return vals
	}
	on := telemetryState(t)
	off := on
	off.Addons.Fleet.Telemetry = false
	if got := forwardEnv(on); !slices.Equal(got, []string{TelemetryCollectorOTLP}) {
		t.Errorf("telemetry on: telemetryGateway.extraEnvs %s = %v, want [%s]", TelemetryForwardEnv, got, TelemetryCollectorOTLP)
	}
	if got := forwardEnv(off); len(got) != 0 {
		t.Errorf("telemetry off: telemetryGateway.extraEnvs %s = %v, want none", TelemetryForwardEnv, got)
	}
}

// F21: the flightctl telemetry gateway reads its ConfigMap only at start, and
// chart 1.4.1's Deployment carries no checksum of it. Turning telemetry on or
// off must change the gateway's pod template, or the running gateway keeps
// the forward it started with.
func TestTelemetryToggleRestartsGateway(t *testing.T) {
	podTemplate := func(st State) string {
		t.Helper()
		values := string(RenderAddonFiles("http://git/r.git", st)["flightctl/values.yaml"])
		docs := helmTemplate(t, "flightctl", FleetNamespace, "oci://quay.io/flightctl/charts/flightctl", "", FleetChartVersion, values)
		d := findObject(docs, "Deployment", "flightctl-telemetry-gateway")
		if d == nil {
			t.Fatal("no Deployment flightctl-telemetry-gateway")
		}
		spec, _ := d["spec"].(map[string]any)
		b, err := yaml.Marshal(spec["template"])
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	on := telemetryState(t)
	off := on
	off.Addons.Fleet.Telemetry = false
	if podTemplate(on) == podTemplate(off) {
		t.Error("the flightctl-telemetry-gateway pod template is the same with telemetry on and off, so a toggle leaves the running gateway on its old forward")
	}
}
