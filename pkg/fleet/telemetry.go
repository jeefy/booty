package fleet

import (
	"fmt"
	"strings"
)

// TelemetryConfigName is the inline config provider Booty manages in a
// fleet template (spec.config[].name).
const TelemetryConfigName = "booty-telemetry"

// OTelConfig is the workstation otelcol config. hostmetrics covers
// CPU/memory/disk/filesystem/load/uptime. Temperature, battery and bootc
// status come from a node_exporter on 127.0.0.1:9101 (hwmon,
// power_supply and a textfile collector writing booty_bootc_*), which the
// image must ship; without it that scrape just fails and the panels stay
// empty. journald is not collected: the flightctl telemetry gateway
// forwards metrics only and the platform has no log store.
func OTelConfig(endpoint string) string {
	return fmt.Sprintf(`# Managed by Booty (fleet telemetry). Edits are overwritten.
receivers:
  hostmetrics:
    collection_interval: 60s
    scrapers:
      cpu: {metrics: {system.cpu.utilization: {enabled: true}}}
      memory: {metrics: {system.memory.utilization: {enabled: true}}}
      load: {}
      disk: {}
      filesystem:
        metrics: {system.filesystem.utilization: {enabled: true}}
        exclude_fs_types: {fs_types: [tmpfs, devtmpfs, overlay, squashfs, composefs], match_type: strict}
      network: {}
      system: {metrics: {system.uptime: {enabled: true}}}
  prometheus/hwstats:
    config:
      scrape_configs:
        - job_name: hwstats
          scrape_interval: 60s
          static_configs: [{targets: ["127.0.0.1:9101"]}]
processors:
  batch: {}
  resourcedetection:
    detectors: [system, env]
exporters:
  otlp:
    endpoint: %s
    tls:
      ca_file: /etc/otelcol/certs/ca.crt
      cert_file: /etc/otelcol/certs/otel.crt
      key_file: /etc/otelcol/certs/otel.key
service:
  pipelines:
    metrics:
      receivers: [hostmetrics, prometheus/hwstats]
      processors: [resourcedetection, batch]
      exporters: [otlp]
`, endpoint)
}

// OTelCertRequest asks the flightctl agent for the collector's client
// certificate (signed by the device service CA, CN otel-<device id>).
const OTelCertRequest = `# Managed by Booty (fleet telemetry).
cert-name: otel
signer: flightctl.io/device-svc-client
common-name: otel-{{.DEVICE_ID}}
output:
  cert-file: /etc/otelcol/certs/otel.crt
  key-file: /etc/otelcol/certs/otel.key
  ca-file: /etc/otelcol/certs/ca.crt
`

// GatewayPort is the port of homelab-gateway's TLS passthrough listener for
// the fleet domain (pkg/platform renderFleetGatewayListener). It serves every
// fleet host, telemetry.<fleet domain> included; the Gateway has no listener
// on 4317, the telemetry gateway's own port.
const GatewayPort = 443

// TelemetryEndpoint is the device-facing OTLP endpoint: the telemetry host on
// the fleet domain's Gateway listener, which passes the device's mTLS through
// to the flightctl telemetry gateway.
func TelemetryEndpoint(domain string) string {
	return fmt.Sprintf("telemetry.%s:%d", strings.Trim(domain, "."), GatewayPort)
}

// TelemetryProvider is the inline config provider for a fleet template.
func TelemetryProvider(domain string) map[string]any {
	return map[string]any{
		"name": TelemetryConfigName,
		"inline": []any{
			map[string]any{"path": "/etc/otelcol/config.yaml", "mode": 0o644, "content": OTelConfig(TelemetryEndpoint(domain))},
			map[string]any{"path": "/etc/flightctl/certs.d/otel.yaml", "mode": 0o644, "content": OTelCertRequest},
		},
	}
}

// HasTelemetry reports whether the template carries Booty's provider.
func (t FleetTemplate) HasTelemetry() bool {
	cfgs, _ := t.Spec["config"].([]any)
	for _, c := range cfgs {
		if m, ok := c.(map[string]any); ok && m["name"] == TelemetryConfigName {
			return true
		}
	}
	return false
}

// SetTelemetry adds (or refreshes) or removes Booty's telemetry provider,
// leaving other config providers untouched.
func (t *FleetTemplate) SetTelemetry(domain string, on bool) {
	if t.Spec == nil {
		t.Spec = map[string]any{}
	}
	cfgs, _ := t.Spec["config"].([]any)
	out := make([]any, 0, len(cfgs)+1)
	for _, c := range cfgs {
		if m, ok := c.(map[string]any); ok && m["name"] == TelemetryConfigName {
			continue
		}
		out = append(out, c)
	}
	if on {
		out = append(out, TelemetryProvider(domain))
	}
	if len(out) == 0 {
		delete(t.Spec, "config")
		return
	}
	t.Spec["config"] = out
}
