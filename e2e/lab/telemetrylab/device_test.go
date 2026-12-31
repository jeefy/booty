package telemetrylab

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labtest"
)

func TestHotTextfile(t *testing.T) {
	if filepath.Dir(HotFile) != TextfileDir || filepath.Ext(HotFile) != ".prom" {
		t.Errorf("HotFile = %s, want a .prom file in %s", HotFile, TextfileDir)
	}
	got, err := Samples(HotTextfile, "node_hwmon_temp_celsius")
	if err != nil {
		t.Fatal(err)
	}
	want := []Sample{{Labels: map[string]string{"chip": HotChip, "sensor": "temp1"}, Value: HotCelsius}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Samples(HotTextfile) = %v, want %v", got, want)
	}
}

const nodeExporterMetrics = `# HELP node_hwmon_temp_celsius Hardware monitor for temperature (input)
# TYPE node_hwmon_temp_celsius gauge
node_hwmon_temp_celsius{chip="booty_lab",sensor="temp1"} 95
node_hwmon_temp_celsius{chip="pci0000:00_0000:00:03_0",sensor="temp\"2\\"} 41.5 1766340000000
node_hwmon_temp_celsius_max{chip="booty_lab",sensor="temp1"} 100
# HELP node_scrape_collector_success node_exporter: Whether a collector succeeded.
# TYPE node_scrape_collector_success gauge
node_scrape_collector_success{collector="cpu"} 1
node_scrape_collector_success{collector="hwmon"} 0
node_scrape_collector_success{collector="powersupplyclass"} 1
node_scrape_collector_success{collector="textfile"} 1
node_textfile_scrape_error 0
`

func TestSamples(t *testing.T) {
	got, err := Samples(nodeExporterMetrics, "node_hwmon_temp_celsius")
	if err != nil {
		t.Fatal(err)
	}
	want := []Sample{
		{Labels: map[string]string{"chip": "booty_lab", "sensor": "temp1"}, Value: 95},
		{Labels: map[string]string{"chip": "pci0000:00_0000:00:03_0", "sensor": `temp"2\`}, Value: 41.5},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Samples() = %v, want %v", got, want)
	}
	got, err = Samples(nodeExporterMetrics, "node_textfile_scrape_error")
	if err != nil || !reflect.DeepEqual(got, []Sample{{Labels: map[string]string{}, Value: 0}}) {
		t.Errorf("Samples(unlabelled) = %v, %v", got, err)
	}
	for _, bad := range []string{
		"m{a=\"x\" 1\n",
		"m{a=x} 1\n",
		"m{a=\"x} 1\n",
		"m{a=\"x\"}\n",
		"m{a=\"x\"} one\n",
		"m 1 2 3\n",
	} {
		if s, err := Samples(bad, "m"); err == nil {
			t.Errorf("Samples(%q) = %v, want an error", bad, s)
		}
	}
}

func TestCheckNodeExporter(t *testing.T) {
	if err := CheckNodeExporter(nodeExporterMetrics); err != nil {
		t.Errorf("CheckNodeExporter() = %v, want nil (hwmon may report 0 on a VM)", err)
	}
	noHwmon := strings.Replace(nodeExporterMetrics, `node_scrape_collector_success{collector="hwmon"} 0`+"\n", "", 1)
	if err := CheckNodeExporter(noHwmon); err == nil || !strings.Contains(err.Error(), "collector hwmon is not enabled") {
		t.Errorf("CheckNodeExporter(no hwmon) = %v", err)
	}
	brokenTextfile := strings.Replace(nodeExporterMetrics, `{collector="textfile"} 1`, `{collector="textfile"} 0`, 1)
	if err := CheckNodeExporter(brokenTextfile); err == nil || !strings.Contains(err.Error(), "textfile collector reports success 0") {
		t.Errorf("CheckNodeExporter(textfile 0) = %v", err)
	}
	if err := CheckNodeExporter(""); err == nil || !strings.Contains(err.Error(), "collector powersupplyclass is not enabled") {
		t.Errorf("CheckNodeExporter(empty) = %v", err)
	}
}

// healthOut is `bootyctl fleet health` output: the server's JSON decoded
// into a map and indented, so keys are sorted.
const healthOut = `{
  "available": true,
  "cpuPercent": 3.25,
  "diskPercent": 41.5,
  "lastReport": "2026-12-21T18:00:00Z",
  "memoryPercent": 22.1,
  "stale": false,
  "temperatureC": 95
}
`

func TestParseHealth(t *testing.T) {
	h, err := ParseHealth(healthOut)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Available || h.Stale || !h.LastReport.Equal(time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)) ||
		h.CPUPercent == nil || *h.CPUPercent != 3.25 || h.BatteryPercent != nil || h.TemperatureC == nil || *h.TemperatureC != 95 {
		t.Errorf("ParseHealth() = %+v", h)
	}
	if _, err := ParseHealth(strings.Replace(healthOut, `"stale"`, `"staleness"`, 1)); err == nil {
		t.Error("ParseHealth accepted an unknown field")
	}
	off, err := ParseHealth(`{"available": false, "message": "workstation telemetry is off", "stale": false}`)
	if err != nil || off.Available || off.Message == "" {
		t.Errorf("ParseHealth(off) = %+v, %v", off, err)
	}
}

func TestCheckHealth(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 10, 0, 0, time.UTC)
	good, err := ParseHealth(healthOut)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckHealth(good, now, 30*time.Minute, HotCelsius); err != nil {
		t.Errorf("CheckHealth(good) = %v", err)
	}
	cool := 41.0
	for name, tc := range map[string]struct {
		edit func(h *Health)
		want string
	}{
		"unavailable": {func(h *Health) { h.Available, h.Message = false, "prometheus: 503" }, "not available: prometheus: 503"},
		"stale":       {func(h *Health) { h.Stale = true }, "the device is stale"},
		"never":       {func(h *Health) { h.LastReport = time.Time{} }, "never reported"},
		"old":         {func(h *Health) { h.LastReport = now.Add(-2 * time.Hour) }, "the last report is 2h0m0s old"},
		"no memory":   {func(h *Health) { h.MemoryPercent = nil }, "memoryPercent is missing"},
		"no temp":     {func(h *Health) { h.TemperatureC = nil }, "temperatureC is missing"},
		"cool":        {func(h *Health) { h.TemperatureC = &cool }, "temperatureC is 41, want 95"},
	} {
		t.Run(name, func(t *testing.T) {
			h := good
			tc.edit(&h)
			err := CheckHealth(h, now, 30*time.Minute, HotCelsius)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CheckHealth() = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestAlertState(t *testing.T) {
	alerts := []labtest.PromAlert{
		{Name: "WorkstationHot", State: "pending", Labels: map[string]string{"alertname": "WorkstationHot", "device_id": "ws1"}},
		{Name: "WorkstationHot", State: "firing", Labels: map[string]string{"alertname": "WorkstationHot", "device_id": "ws1"}},
		{Name: "WorkstationHot", State: "pending", Labels: map[string]string{"alertname": "WorkstationHot", "device_id": "ws9"}},
		{Name: "WorkstationDiskFull", State: "firing", Labels: map[string]string{"alertname": "WorkstationDiskFull", "device_id": "ws2"}},
	}
	for _, tc := range []struct{ name, device, want string }{
		{"WorkstationHot", "ws1", "firing"},
		{"WorkstationHot", "ws9", "pending"},
		{"WorkstationHot", "ws2", ""},
		{"WorkstationStale", "ws1", ""},
	} {
		if got := AlertState(alerts, tc.name, tc.device); got != tc.want {
			t.Errorf("AlertState(%s, %s) = %q, want %q", tc.name, tc.device, got, tc.want)
		}
	}
}
