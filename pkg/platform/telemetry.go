package platform

import (
	"fmt"

	"github.com/jeefy/booty/pkg/imagecheck"
)

// renderTelemetryValues configures the in-cluster OpenTelemetry Collector
// that receives what the flightctl telemetry gateway forwards (OTLP/HTTP on
// 4318, cluster-internal; see telemetryGatewayValues) and exposes it for
// Prometheus. There is no log store on the platform, so only metrics are
// exported.
func renderTelemetryValues() string {
	return fmt.Sprintf(`# Rendered by Booty (addons.fleet.telemetry). Edits are overwritten on the next sync.
mode: deployment
replicaCount: 1
image:
  repository: %s
# Only the flightctl telemetry gateway sends here; devices reach the gateway
# over mTLS at telemetry.<fleet domain>.
ports:
  otlp:
    enabled: true
  otlp-http:
    enabled: true
  jaeger-compact:
    enabled: false
  jaeger-thrift:
    enabled: false
  jaeger-grpc:
    enabled: false
  zipkin:
    enabled: false
  metrics:
    enabled: true
  promexporter:
    enabled: true
    containerPort: 9464
    servicePort: 9464
    protocol: TCP
config:
  receivers:
    jaeger: null
    zipkin: null
    prometheus: null
    otlp:
      protocols:
        grpc:
          endpoint: ${env:MY_POD_IP}:4317
        http:
          endpoint: ${env:MY_POD_IP}:4318
  processors:
    batch: {}
    memory_limiter:
      check_interval: 5s
      limit_percentage: 80
      spike_limit_percentage: 25
  exporters:
    debug: null
    prometheus:
      endpoint: ${env:MY_POD_IP}:9464
      # device_id/org_id arrive as datapoint attributes (deviceattrs);
      # resource attributes (host.name, os.*) become labels too. Not
      # resource_to_telemetry_conversion: collector-contrib 0.166.0 rejects
      # it (feature gate exporter.prometheus.DisableResourceToTelemetryConversion).
      resource_constant_labels:
        included: ["*"]
      # The alert rules and the device health panel use the suffixed
      # names (system_uptime_seconds, ..._utilization_ratio).
      translation_strategy: UnderscoreEscapingWithSuffixes
      metric_expiration: 30m
  service:
    pipelines:
      metrics:
        receivers: [otlp]
        processors: [memory_limiter, batch]
        exporters: [prometheus]
      traces: null
      logs: null
serviceMonitor:
  enabled: true
  extraLabels:
    release: monitoring
  metricsEndpoints:
    - port: promexporter
      interval: 60s
resources:
  requests:
    cpu: 50m
    memory: 128Mi
  limits:
    memory: 512Mi
`, OTelCollectorImage)
}

// Telemetry thresholds the alert rules and the device health panel share.
const (
	TelemetryStaleHours   = 72
	TelemetryDiskPercent  = 90
	TelemetryMemPercent   = 95
	TelemetryTempCelsius  = 90
	TelemetryBatteryLowPc = 10
)

// renderTelemetryRules alert on workstations that stopped reporting and on
// resource thresholds. Metric names follow the collector's Prometheus
// exporter naming for the hostmetrics receiver and Booty's device config
// (pkg/fleet.OTelConfig).
func renderTelemetryRules() string {
	return fmt.Sprintf(`apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: booty-fleet-telemetry
  namespace: monitoring
  labels:
    booty.homelab/rule-pack: fleet-telemetry
spec:
  groups:
    - name: booty.fleet-telemetry
      rules:
        - record: booty:workstation_last_report_timestamp
          expr: max by (device_id) (timestamp(system_uptime_seconds))
        - alert: WorkstationStale
          expr: time() - max_over_time(booty:workstation_last_report_timestamp[%dh]) > %d * 3600
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Workstation {{ $labels.device_id }} has not reported telemetry for over %d hours"
        - alert: WorkstationDiskFull
          expr: max by (device_id, mountpoint) (system_filesystem_utilization_ratio{mountpoint=~"/|/var|/sysroot"}) * 100 > %d
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "Workstation {{ $labels.device_id }} {{ $labels.mountpoint }} is {{ $value | humanize }}%% full"
        - alert: WorkstationMemoryPressure
          expr: max by (device_id) (system_memory_utilization_ratio{state="used"}) * 100 > %d
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "Workstation {{ $labels.device_id }} memory is {{ $value | humanize }}%% used"
        - alert: WorkstationHot
          expr: max by (device_id) (node_hwmon_temp_celsius) > %d
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Workstation {{ $labels.device_id }} runs at {{ $value }}°C"
        - alert: WorkstationBatteryLow
          expr: min by (device_id) (node_power_supply_capacity{power_supply=~"BAT.*"}) < %d and on (device_id) min by (device_id) (node_power_supply_online{power_supply=~"AC.*|ADP.*"}) == 0
          for: 10m
          labels:
            severity: info
          annotations:
            summary: "Workstation {{ $labels.device_id }} battery at {{ $value }}%% on battery power"
        - alert: WorkstationBootcUpdateFailing
          expr: max by (device_id) (booty_bootc_staged_failed) > 0
          for: 1h
          labels:
            severity: warning
          annotations:
            summary: "Workstation {{ $labels.device_id }} has a failed bootc update"
`, TelemetryStaleHours*2, TelemetryStaleHours, TelemetryStaleHours, TelemetryDiskPercent, TelemetryMemPercent, TelemetryTempCelsius, TelemetryBatteryLowPc)
}

func renderTrivyValues() string {
	return `# Rendered by Booty (addons.fleet.imageChecks). Edits are overwritten on the next sync.
# Trivy in client/server mode: the server keeps the vulnerability DB,
# Booty's scan pods (booty-imagecheck) are the clients.
trivy:
  # Cluster-internal only; the Service is ClusterIP.
  serverToken: ""
  ignoreUnfixed: false
persistence:
  enabled: true
  size: 5Gi
resources:
  requests:
    cpu: 100m
    memory: 512Mi
  limits:
    memory: 2Gi
`
}

// renderImageCheckPodTemplate carries the scan client images so Renovate
// bumps them in Git; Booty's runner reads it before each scan.
func renderImageCheckPodTemplate() string {
	return fmt.Sprintf(`apiVersion: v1
kind: PodTemplate
metadata:
  name: %s
  namespace: %s
template:
  spec:
    containers:
      - name: trivy
        image: %s
      - name: cosign
        image: %s
`, imagecheck.PodTemplateName, imagecheck.Namespace, imagecheck.DefaultTrivyImage, imagecheck.DefaultCosignImage)
}

// TelemetryForwardEnv is set on the flightctl telemetry gateway to its
// forward endpoint while telemetry is on. The gateway reads its ConfigMap
// only at start, and the chart's Deployment carries no checksum of it, so
// this env is what changes the pod template, and restarts the gateway, when
// telemetry is turned on or off.
const TelemetryForwardEnv = "BOOTY_TELEMETRY_FORWARD"

// telemetryGatewayValues forwards the flightctl telemetry gateway to the
// in-cluster collector when telemetry is on.
func telemetryGatewayValues(st State) string {
	if !st.Addons.Fleet.Telemetry {
		return ""
	}
	return fmt.Sprintf(`# Workstation telemetry (F5): devices -> telemetry.<domain> (passthrough,
# device mTLS) -> this gateway -> OpenTelemetry Collector -> Prometheus.
# Plain OTLP/HTTP inside the cluster (an http:// URL selects the gateway's
# otlphttp exporter without TLS).
telemetryGateway:
  # The gateway reads the forward only at start: this env restarts it when
  # telemetry is turned on or off.
  extraEnvs:
    - name: %s
      value: %s
  forward:
    endpoint: %s
`, TelemetryForwardEnv, yamlQuote(TelemetryCollectorOTLP), yamlQuote(TelemetryCollectorOTLP))
}
