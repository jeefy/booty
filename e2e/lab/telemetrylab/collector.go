package telemetrylab

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// The in-cluster collector Booty deploys with telemetry on
// (pkg/platform/fleet.go renderFleetFiles): an Argo CD Application from the
// opentelemetry-collector chart with the values file in Booty's repo.
const (
	CollectorApp        = "fleet-telemetry"
	CollectorNamespace  = "fleet-telemetry"
	CollectorDeployment = "fleet-telemetry-opentelemetry-collector"
	CollectorValues     = "fleet-telemetry/values.yaml"
)

// F18: Booty pins chart 0.184.1, whose default image is
// otel/opentelemetry-collector-contrib:0.166.0, and renders a Prometheus
// exporter with resource_to_telemetry_conversion enabled
// (pkg/platform/telemetry.go renderTelemetryValues). That image ships the
// Beta feature gate exporter.prometheus.DisableResourceToTelemetryConversion
// turned on, so the collector refuses the config and crash-loops.
const (
	// F18Log is the collector's error.
	F18Log = "resource_to_telemetry_conversion is disabled by the exporter.prometheus.DisableResourceToTelemetryConversion feature gate"
	// F18Gate turns the gate off again.
	F18Gate = "--feature-gates=-exporter.prometheus.DisableResourceToTelemetryConversion"
)

const f18Block = `# booty-lab (F18): collector-contrib 0.166.0, the chart's default image,
# rejects resource_to_telemetry_conversion while this Beta gate is on.
command:
  extraArgs:
    - ` + F18Gate + `
`

// F18Crash reports whether a collector log shows F18.
func F18Crash(log string) bool {
	return strings.Contains(log, F18Log)
}

// F18Values returns Booty's collector values with F18Gate added to the
// chart's command.extraArgs, and whether that changed them. Values that
// already carry the gate come back unchanged; values with any other
// command are refused rather than overwritten.
func F18Values(values []byte) ([]byte, bool, error) {
	var top map[string]yaml.Node
	if err := yaml.Unmarshal(values, &top); err != nil {
		return nil, false, fmt.Errorf("collector values: %w", err)
	}
	if node, ok := top["command"]; ok {
		var cmd struct {
			ExtraArgs []string `yaml:"extraArgs"`
		}
		if err := node.Decode(&cmd); err == nil && slices.Equal(cmd.ExtraArgs, []string{F18Gate}) {
			return values, false, nil
		}
		return nil, false, fmt.Errorf("collector values already set command (line %d); the F18 workaround would replace it", node.Line)
	}
	out := bytes.Clone(values)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, f18Block...)
	if err := yaml.Unmarshal(out, &top); err != nil {
		return nil, false, fmt.Errorf("collector values with the F18 gate: %w", err)
	}
	return out, true, nil
}
