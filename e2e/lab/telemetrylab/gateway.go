package telemetrylab

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// F21: `bootyctl platform fleet --telemetry` sets the telemetry gateway's
// forward to the in-cluster collector (platform.TelemetryCollectorOTLP) in
// its ConfigMap only. The gateway reads that file at start, and its
// Deployment carries no checksum of it, so the running gateway keeps
// dropping what devices send until something restarts it.
const (
	// TelemetryGateway is the gateway's Deployment in
	// platform.FleetNamespace.
	TelemetryGateway = "flightctl-telemetry-gateway"
	// TelemetryGatewayConfig is its ConfigMap, with key config.yaml.
	TelemetryGatewayConfig = "flightctl-telemetry-gateway-config"
	// TelemetryGatewayPods selects its pods.
	TelemetryGatewayPods = "flightctl.service=flightctl-telemetry-gateway"
)

const usingConfig = "Using config: "

var logMsg = regexp.MustCompile(`msg=("(?:[^"\\]|\\.)*")`)

// GatewayForward returns telemetrygateway.forward.endpoint of the last
// config the telemetry gateway logged at start ("" for none), and whether
// log has such a line at all.
func GatewayForward(log string) (string, bool, error) {
	var last string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, `msg="`+usingConfig) {
			last = line
		}
	}
	if last == "" {
		return "", false, nil
	}
	m := logMsg.FindStringSubmatch(last)
	if m == nil {
		return "", true, errors.New("telemetry gateway log: the config line is cut off")
	}
	msg, err := strconv.Unquote(m[1])
	if err != nil {
		return "", true, fmt.Errorf("telemetry gateway log: %w", err)
	}
	var cfg struct {
		TelemetryGateway struct {
			Forward *struct {
				Endpoint string `json:"endpoint"`
			} `json:"forward"`
		} `json:"telemetrygateway"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(msg, usingConfig)), &cfg); err != nil {
		return "", true, fmt.Errorf("telemetry gateway log: the config: %w", err)
	}
	if f := cfg.TelemetryGateway.Forward; f != nil {
		return f.Endpoint, true, nil
	}
	return "", true, nil
}
