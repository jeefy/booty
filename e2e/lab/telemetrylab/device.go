package telemetrylab

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labtest"
)

// What ws1 runs for telemetry. The OTel config, CA and certificate paths are
// the ones Booty's fleet provider writes (pkg/fleet/telemetry.go
// TelemetryProvider and OTelCertRequest); node_exporter listens where that
// config scrapes it.
// The textfile directory is the lab's choice for the ws image (F11: the
// device prerequisites are undocumented).
const (
	OTelConfigPath  = "/etc/otelcol/config.yaml"
	OTelCertFile    = "/etc/otelcol/certs/otel.crt"
	OTelKeyFile     = "/etc/otelcol/certs/otel.key"
	OTelCAFile      = "/etc/otelcol/certs/ca.crt"
	NodeExporterURL = "http://127.0.0.1:9101/metrics"
	TextfileDir     = "/var/lib/node_exporter/textfile_collector"
)

// The live WorkstationHot input: a textfile-collector file on ws1 that
// reports HotCelsius on chip HotChip. Its HELP text and label names match
// node_exporter's hwmon collector, so it merges with real sensors.
const (
	HotFile     = TextfileDir + "/booty_lab_hot.prom"
	HotChip     = "booty_lab"
	HotCelsius  = 95
	HotTextfile = "# HELP node_hwmon_temp_celsius Hardware monitor for temperature (input)\n" +
		"# TYPE node_hwmon_temp_celsius gauge\n" +
		"node_hwmon_temp_celsius{chip=\"booty_lab\",sensor=\"temp1\"} 95\n"
)

// RequiredCollectors are the node_exporter collectors behind the health
// panel's temperature and battery and the bootc alert
// (pkg/server/fleet_health.go, pkg/platform/telemetry.go).
var RequiredCollectors = []string{"hwmon", "powersupplyclass", "textfile"}

// Sample is one sample of a Prometheus text exposition.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// Samples returns the samples of the metric name in a Prometheus text
// exposition such as node_exporter's /metrics.
func Samples(text, name string) ([]Sample, error) {
	var out []Sample
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, name)
		if !ok || rest == "" || (rest[0] != '{' && rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		s := Sample{Labels: map[string]string{}}
		if rest[0] == '{' {
			labels, after, err := parseLabels(rest[1:])
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			s.Labels, rest = labels, after
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 || len(fields) > 2 {
			return nil, fmt.Errorf("line %d: want a value and an optional timestamp after the labels", i+1)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		s.Value = v
		out = append(out, s)
	}
	return out, nil
}

// parseLabels parses `a="x",b="y"}` and returns the labels and the text
// after the closing brace.
func parseLabels(s string) (map[string]string, string, error) {
	labels := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		if strings.HasPrefix(s, "}") {
			return labels, s[1:], nil
		}
		key, rest, ok := strings.Cut(s, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || !strings.HasPrefix(rest, `"`) {
			return nil, "", errors.New("malformed label set")
		}
		var val strings.Builder
		i := 1
		for ; i < len(rest) && rest[i] != '"'; i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
				if rest[i] == 'n' {
					val.WriteByte('\n')
				} else {
					val.WriteByte(rest[i])
				}
				continue
			}
			val.WriteByte(rest[i])
		}
		if i >= len(rest) {
			return nil, "", fmt.Errorf("label %s: unterminated value", key)
		}
		labels[key] = val.String()
		s = rest[i+1:]
	}
}

// CheckNodeExporter checks ws1's node_exporter metrics: every
// RequiredCollectors collector is enabled (it reports
// node_scrape_collector_success; hwmon and powersupplyclass may report 0 on
// a VM without sensors or batteries) and the textfile collector works.
func CheckNodeExporter(metrics string) error {
	samples, err := Samples(metrics, "node_scrape_collector_success")
	if err != nil {
		return err
	}
	got := map[string]float64{}
	for _, s := range samples {
		got[s.Labels["collector"]] = s.Value
	}
	var errs []error
	for _, c := range RequiredCollectors {
		if _, ok := got[c]; !ok {
			errs = append(errs, fmt.Errorf("node_exporter collector %s is not enabled", c))
		}
	}
	if v, ok := got["textfile"]; ok && v != 1 {
		errs = append(errs, fmt.Errorf("node_exporter textfile collector reports success %v", v))
	}
	return errors.Join(errs...)
}

// Health is `bootyctl fleet health <device>` output: Booty's deviceHealth
// (pkg/server/fleet_health.go).
type Health struct {
	Available      bool      `json:"available"`
	Message        string    `json:"message,omitempty"`
	LastReport     time.Time `json:"lastReport,omitzero"`
	Stale          bool      `json:"stale"`
	CPUPercent     *float64  `json:"cpuPercent,omitempty"`
	MemoryPercent  *float64  `json:"memoryPercent,omitempty"`
	DiskPercent    *float64  `json:"diskPercent,omitempty"`
	BatteryPercent *float64  `json:"batteryPercent,omitempty"`
	TemperatureC   *float64  `json:"temperatureC,omitempty"`
}

// ParseHealth decodes `bootyctl fleet health` output strictly.
func ParseHealth(out string) (Health, error) {
	var h Health
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		return Health{}, fmt.Errorf("fleet health: %w", err)
	}
	return h, nil
}

// CheckHealth checks that the health is live at now: available, not stale,
// a last report at most maxAge old, CPU, memory and disk present, and the
// temperature equal to wantTemp.
func CheckHealth(h Health, now time.Time, maxAge time.Duration, wantTemp float64) error {
	if !h.Available {
		return fmt.Errorf("fleet health is not available: %s", h.Message)
	}
	var errs []error
	if h.Stale {
		errs = append(errs, errors.New("the device is stale"))
	}
	if h.LastReport.IsZero() {
		errs = append(errs, errors.New("the device never reported"))
	} else if age := now.Sub(h.LastReport); age > maxAge {
		errs = append(errs, fmt.Errorf("the last report is %s old, want at most %s", age.Round(time.Second), maxAge))
	}
	for _, f := range []struct {
		name string
		v    *float64
	}{{"cpuPercent", h.CPUPercent}, {"memoryPercent", h.MemoryPercent}, {"diskPercent", h.DiskPercent}} {
		if f.v == nil {
			errs = append(errs, fmt.Errorf("%s is missing", f.name))
		}
	}
	if h.TemperatureC == nil {
		errs = append(errs, errors.New("temperatureC is missing"))
	} else if math.Abs(*h.TemperatureC-wantTemp) > 0.001 {
		errs = append(errs, fmt.Errorf("temperatureC is %v, want %v", *h.TemperatureC, wantTemp))
	}
	return errors.Join(errs...)
}

// AlertState returns the state ("pending" or "firing") of the alert name
// for device in alerts, or "" when there is none. Firing wins over pending.
func AlertState(alerts []labtest.PromAlert, name, device string) string {
	state := ""
	for _, a := range alerts {
		if a.Name != name || a.Labels["device_id"] != device {
			continue
		}
		if a.State == "firing" || state == "" {
			state = a.State
		}
	}
	return state
}
