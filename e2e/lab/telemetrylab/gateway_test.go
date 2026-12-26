package telemetrylab

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// gatewayLine is the telemetry gateway's logrus line for a config whose
// telemetrygateway section is section.
func gatewayLine(section string) string {
	cfg := `{"database":{"type":"pgsql","password":"[REDACTED]"},"telemetrygateway":` + section + `,"encryption":{}}`
	return fmt.Sprintf("time=%q level=info msg=%q func=main.main file=%q\n",
		"2026-12-24T16:15:48Z", "Using config: "+cfg, "/app/cmd/flightctl-telemetry-gateway/main.go:33")
}

func TestGatewayForward(t *testing.T) {
	start := `time="2026-12-24T16:15:48Z" level=info msg="Starting telemetry gateway" func=main.main` + "\n"
	listening := `time="2026-12-24T16:15:49Z" level=info msg="Everything is ready. Begin running and processing data."` + "\n"
	withForward := gatewayLine(`{"listen":{"device":"0.0.0.0:4317"},"forward":{"endpoint":"` + platform.TelemetryCollectorOTLP + `"}}`)
	noForward := gatewayLine(`{"listen":{"device":"0.0.0.0:4317"},"export":{"prometheus":"0.0.0.0:9464"}}`)
	for _, tc := range []struct {
		name, log, want string
		found           bool
	}{
		{"forwarding", start + withForward + listening, platform.TelemetryCollectorOTLP, true},
		{"F21: started before the forward", start + noForward + listening, "", true},
		{"empty forward", start + gatewayLine(`{"forward":{"endpoint":""}}`), "", true},
		{"the last config wins", noForward + withForward, platform.TelemetryCollectorOTLP, true},
		{"no config line", start + listening, "", false},
		{"empty log", "", "", false},
	} {
		got, found, err := GatewayForward(tc.log)
		if err != nil || got != tc.want || found != tc.found {
			t.Errorf("%s: GatewayForward = %q, %v, %v; want %q, %v", tc.name, got, found, err, tc.want, tc.found)
		}
	}
	for name, log := range map[string]string{
		"not JSON":  `time="x" level=info msg="Using config: {not json"` + "\n",
		"truncated": strings.TrimSuffix(withForward, "\n")[:len(withForward)/2],
	} {
		if got, found, err := GatewayForward(log); err == nil {
			t.Errorf("%s: GatewayForward = %q, %v, want an error", name, got, found)
		}
	}
}
