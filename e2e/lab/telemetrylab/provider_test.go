package telemetrylab

import (
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/fleet"
)

const testDomain = "fleet.lab.booty.test"

// The lab checks ws1 at the paths Booty's provider writes.
func TestDevicePathsAreBootys(t *testing.T) {
	var paths []string
	for _, f := range fleet.TelemetryProvider(testDomain, nil)["inline"].([]any) {
		paths = append(paths, f.(map[string]any)["path"].(string))
	}
	for _, p := range []string{OTelConfigPath, OTelCAFile} {
		if !slices.Contains(paths, p) {
			t.Errorf("Booty's provider writes %v, not %s", paths, p)
		}
	}
	for _, p := range []string{OTelCertFile, OTelKeyFile} {
		if !strings.Contains(fleet.OTelCertRequest, "-path: "+p+"\n") {
			t.Errorf("Booty's certificate request does not store %s", p)
		}
	}
}

func TestOTLPEndpoint(t *testing.T) {
	want := "telemetry." + testDomain + ":4317"
	got, err := OTLPEndpoint(fleet.OTelConfig(want))
	if err != nil || got != want {
		t.Errorf("OTLPEndpoint = %q, %v; want %q", got, err, want)
	}
	for _, bad := range []string{"receivers: {}\n", "exporters: [\n"} {
		if got, err := OTLPEndpoint(bad); err == nil {
			t.Errorf("OTLPEndpoint(%q) = %q, want an error", bad, got)
		}
	}
}
