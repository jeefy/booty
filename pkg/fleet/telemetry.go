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
    endpoint: %[1]s
    tls:
      ca_file: %[2]s
      cert_file: %[3]s
      key_file: %[4]s
service:
  pipelines:
    metrics:
      receivers: [hostmetrics, prometheus/hwstats]
      processors: [resourcedetection, batch]
      exporters: [otlp]
`, endpoint, OTelCAPath, OTelCertPath, OTelKeyPath)
}

// Files Booty's telemetry provider writes on a device.
const (
	OTelConfigPath = "/etc/otelcol/config.yaml"
	// OTelCertDropIn is the certificate request in the agent's certs.d.
	OTelCertDropIn = "/etc/flightctl/certs.d/otel.yaml"
	// OTelCAPath is Flight Control's CA bundle, which signs the telemetry
	// gateway's server certificate (the collector config's tls.ca_file).
	OTelCAPath = "/etc/otelcol/certs/ca.crt"
	// OTelCertPath and OTelKeyPath are the collector's client certificate
	// and key, which the agent stores there (OTelCertRequest).
	OTelCertPath = "/etc/otelcol/certs/otel.crt"
	OTelKeyPath  = "/etc/otelcol/certs/otel.key"
	// OTelReloadHookPath holds OTelReloadHook. Its name differs from the
	// agent's own 00-default.yaml, which a file of the same name in
	// /etc/flightctl/hooks.d would replace.
	OTelReloadHookPath = "/etc/flightctl/hooks.d/afterupdating/50-booty-otel.yaml"
)

// OTelCertRequest is the flightctl agent's certs.d drop-in for the
// collector's client certificate: a CSR to the device service client signer
// (which wants a common name ending in -<device name>) stored where the
// collector config reads it. Fleet templates may reference only
// .metadata.name and .metadata.labels.<key>.
var OTelCertRequest = fmt.Sprintf(`# Managed by Booty (fleet telemetry).
name: otel
provisioner:
  type: csr
  config:
    signer: flightctl.io/device-svc-client
    common-name: otel-{{ .metadata.name }}
storage:
  type: filesystem
  config:
    cert-path: %s
    key-path: %s
`, OTelCertPath, OTelKeyPath)

// OTelReloadHook is an afterupdating hook that reloads the flightctl agent
// when an update changes certs.d: the agent reads certs.d only at start, on
// SIGHUP and hourly, and its default hook sends SIGHUP only for conf.d. The
// agent reads hooks.d when the hook runs, so the update that delivers this
// file also runs it. Removing the whole provider removes this hook in the
// same update, so that update reloads nothing; the agent drops the otel
// request at its next hourly certs.d read or restart. The removed op covers
// an update that drops only the request.
const OTelReloadHook = `# Managed by Booty (fleet telemetry).
- if:
  - path: /etc/flightctl/certs.d/
    op: [created, updated, removed]
  run: /bin/sh -c 'kill -HUP ${FLIGHTCTL_AGENT_PID}'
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

// TelemetryProvider is the inline config provider for a fleet template: the
// collector config, its certificate request, ca (Flight Control's CA bundle,
// Client.EnrollmentCA) and the hook that makes the agent read the request.
func TelemetryProvider(domain string, ca []byte) map[string]any {
	return map[string]any{
		"name": TelemetryConfigName,
		"inline": []any{
			map[string]any{"path": OTelConfigPath, "mode": 0o644, "content": OTelConfig(TelemetryEndpoint(domain))},
			map[string]any{"path": OTelCertDropIn, "mode": 0o644, "content": OTelCertRequest},
			map[string]any{"path": OTelCAPath, "mode": 0o644, "content": string(ca)},
			map[string]any{"path": OTelReloadHookPath, "mode": 0o644, "content": OTelReloadHook},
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

// SetTelemetry replaces Booty's telemetry provider with provider (from
// TelemetryProvider), or removes it when provider is nil, leaving other
// config providers untouched.
func (t *FleetTemplate) SetTelemetry(provider map[string]any) {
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
	if provider != nil {
		out = append(out, provider)
	}
	if len(out) == 0 {
		delete(t.Spec, "config")
		return
	}
	t.Spec["config"] = out
}
