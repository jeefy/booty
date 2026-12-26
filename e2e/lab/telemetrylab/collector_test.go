package telemetrylab

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/platform"
)

// renderedValues is Booty's fleet-telemetry/values.yaml with telemetry on.
func renderedValues(t *testing.T) []byte {
	t.Helper()
	st := platform.State{Addons: platform.AddonsConfig{Initialized: true, Fleet: platform.FleetConfig{Enabled: true, Telemetry: true}}}
	doc, ok := platform.RenderAddonFiles("https://git.example/lab.git", st)[CollectorValues]
	if !ok {
		t.Fatalf("Booty renders no %s with fleet telemetry on", CollectorValues)
	}
	return doc
}

func TestCollectorValuesIsBootys(t *testing.T) {
	if !slices.Contains(platform.TelemetryFiles, CollectorValues) {
		t.Errorf("CollectorValues = %s, not one of platform.TelemetryFiles %v", CollectorValues, platform.TelemetryFiles)
	}
	if CollectorNamespace != platform.TelemetryNamespace {
		t.Errorf("CollectorNamespace = %s, want platform.TelemetryNamespace %s", CollectorNamespace, platform.TelemetryNamespace)
	}
	// F18's cause: Booty turns on the conversion the chart's default image
	// rejects, and sets no image tag or command of its own.
	var v struct {
		Image   map[string]any `yaml:"image"`
		Command any            `yaml:"command"`
		Config  struct {
			Exporters struct {
				Prometheus struct {
					Conversion struct {
						Enabled bool `yaml:"enabled"`
					} `yaml:"resource_to_telemetry_conversion"`
				} `yaml:"prometheus"`
			} `yaml:"exporters"`
		} `yaml:"config"`
	}
	if err := yaml.Unmarshal(renderedValues(t), &v); err != nil {
		t.Fatal(err)
	}
	if !v.Config.Exporters.Prometheus.Conversion.Enabled {
		t.Error("Booty's collector values no longer enable resource_to_telemetry_conversion; recheck F18")
	}
	if _, ok := v.Image["tag"]; ok || v.Command != nil {
		t.Errorf("Booty's collector values set image.tag or command (%v, %v); recheck F18", v.Image["tag"], v.Command)
	}
}

func TestF18Crash(t *testing.T) {
	// The collector-contrib 0.166.0 log line, as `kubectl logs` printed it.
	crash := "Error: invalid configuration: exporters::prometheus: " +
		"resource_to_telemetry_conversion is disabled by the exporter.prometheus.DisableResourceToTelemetryConversion " +
		"feature gate; use resource_constant_labels instead\n2026/12/24 16:47:19 collector server run finished with error: invalid configuration\n"
	if !F18Crash(crash) {
		t.Errorf("F18Crash does not see F18 in %q", crash)
	}
	for _, log := range []string{"", "Everything is ready. Begin running and processing data.\n",
		"warn prometheusexporter@v0.166.0/factory.go:78 resource_to_telemetry_conversion is deprecated; use resource_constant_labels instead\n"} {
		if F18Crash(log) {
			t.Errorf("F18Crash(%q) = true", log)
		}
	}
}

func TestF18Values(t *testing.T) {
	in := renderedValues(t)
	out, changed, err := F18Values(in)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || !bytes.HasPrefix(out, in) {
		t.Fatalf("F18Values changed=%v; want Booty's values with a block appended:\n%s", changed, out)
	}
	var v struct {
		Mode    string `yaml:"mode"`
		Command struct {
			ExtraArgs []string `yaml:"extraArgs"`
		} `yaml:"command"`
	}
	if err := yaml.Unmarshal(out, &v); err != nil {
		t.Fatalf("F18Values output: %v\n%s", err, out)
	}
	if want := []string{F18Gate}; v.Mode != "deployment" || !reflect.DeepEqual(v.Command.ExtraArgs, want) {
		t.Errorf("F18Values output has mode %q and command.extraArgs %q, want deployment and %q", v.Mode, v.Command.ExtraArgs, want)
	}

	again, changed, err := F18Values(out)
	if err != nil || changed || !bytes.Equal(again, out) {
		t.Errorf("F18Values on its own output = changed %v, err %v; want it unchanged", changed, err)
	}

	noNewline, _, err := F18Values([]byte("mode: deployment"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(noNewline), "mode: deployment\n") {
		t.Errorf("F18Values does not end the last line before its block:\n%s", noNewline)
	}

	for _, bad := range []string{"command:\n  name: otelcol\n", "mode: [\n"} {
		if _, _, err := F18Values([]byte(bad)); err == nil {
			t.Errorf("F18Values(%q) gave no error", bad)
		}
	}
}
