package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/platform"
)

// prometheusProxyPath reaches kube-prometheus-stack's Prometheus through
// the API server service proxy (like Alertmanager).
const prometheusProxyPath = "/api/v1/namespaces/monitoring/services/monitoring-kube-prometheus-prometheus:9090/proxy/api/v1/query"

// deviceHealth is GET /api/fleet/devices/<name>/health.
type deviceHealth struct {
	// Available is false when telemetry is off or Prometheus unreachable.
	Available bool   `json:"available"`
	Message   string `json:"message,omitempty"`
	// LastReport is the newest sample time (zero = never reported).
	LastReport time.Time `json:"lastReport,omitzero"`
	Stale      bool      `json:"stale"`
	// Percentages and °C; nil when the device does not report them.
	CPUPercent     *float64 `json:"cpuPercent,omitempty"`
	MemoryPercent  *float64 `json:"memoryPercent,omitempty"`
	DiskPercent    *float64 `json:"diskPercent,omitempty"`
	BatteryPercent *float64 `json:"batteryPercent,omitempty"`
	TemperatureC   *float64 `json:"temperatureC,omitempty"`
}

// deviceHealthQueries map fields to PromQL (%s = quoted device id).
var deviceHealthQueries = map[string]string{
	"last":    `max(last_over_time(booty:workstation_last_report_timestamp{device_id=%s}[7d]))`,
	"cpu":     `100 * (1 - avg(system_cpu_utilization_ratio{device_id=%s,state="idle"}))`,
	"mem":     `100 * max(system_memory_utilization_ratio{device_id=%s,state="used"})`,
	"disk":    `100 * max(system_filesystem_utilization_ratio{device_id=%s,mountpoint=~"/|/var|/sysroot"})`,
	"battery": `min(node_power_supply_capacity{device_id=%s,power_supply=~"BAT.*"})`,
	"temp":    `max(node_hwmon_temp_celsius{device_id=%s})`,
}

type promDoer func(ctx context.Context, method, path string, body []byte, contentType ...string) (*http.Response, error)

func promQuery(ctx context.Context, do promDoer, q string) (float64, bool, error) {
	resp, err := do(ctx, http.MethodGet, prometheusProxyPath+"?query="+url.QueryEscape(q), nil)
	if err != nil {
		return 0, false, err
	}
	defer kubeadm.CloseBody(resp)
	if resp.StatusCode/100 != 2 {
		return 0, false, fmt.Errorf("prometheus: %w", kubeadm.StatusFromResponse(resp))
	}
	var out struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return 0, false, err
	}
	if len(out.Data.Result) == 0 {
		return 0, false, nil
	}
	s, _ := out.Data.Result[0].Value[1].(string)
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil, nil
}

func (s *Server) promDoer() promDoer {
	if s.promDo != nil {
		return s.promDo
	}
	if s.platformManager == nil {
		return nil
	}
	st := s.platformManager.State()
	if st.Monitoring != platform.MonitoringPrometheus || !st.Addons.Fleet.Telemetry {
		return nil
	}
	c, err := s.k8sClient()
	if err != nil || c == nil || !c.Configured() {
		return nil
	}
	return c.API().Do
}

// handleDeviceHealth reads the device's telemetry from Prometheus. The
// flightctl gateway labels samples with device_id = the device name.
func (s *Server) handleDeviceHealth(w http.ResponseWriter, r *http.Request, name string) {
	do := s.promDoer()
	if do == nil {
		writeJSON(w, http.StatusOK, deviceHealth{Message: "workstation telemetry is off (bootyctl platform fleet --telemetry; needs monitoring: prometheus)"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	id := strconv.Quote(name)
	h := deviceHealth{Available: true}
	vals := map[string]*float64{}
	for k, q := range deviceHealthQueries {
		v, ok, err := promQuery(ctx, do, fmt.Sprintf(q, id))
		if err != nil {
			writeJSON(w, http.StatusOK, deviceHealth{Message: err.Error()})
			return
		}
		if ok {
			vals[k] = &v
		}
	}
	if v := vals["last"]; v != nil {
		h.LastReport = time.Unix(int64(*v), 0).UTC()
	}
	h.Stale = h.LastReport.IsZero() || s.now().Sub(h.LastReport) > platform.TelemetryStaleHours*time.Hour
	h.CPUPercent, h.MemoryPercent, h.DiskPercent = vals["cpu"], vals["mem"], vals["disk"]
	h.BatteryPercent, h.TemperatureC = vals["battery"], vals["temp"]
	writeJSON(w, http.StatusOK, h)
}

// handleTelemetryConfig returns the fleet template config provider that
// installs the workstation otelcol config (the web editor and `bootyctl
// fleet telemetry <fleet>` insert it), with Flight Control's CA bundle.
func (s *Server) handleTelemetryConfig(w http.ResponseWriter, r *http.Request) {
	if s.platformManager == nil {
		writeError(w, http.StatusConflict, "the platform is not configured")
		return
	}
	st := s.platformManager.State()
	if !st.Addons.Fleet.Telemetry {
		writeError(w, http.StatusConflict, "workstation telemetry is off")
		return
	}
	c, err := s.fleetAPI(r.Context())
	if err != nil {
		fleetError(w, err)
		return
	}
	ca, err := c.EnrollmentCA(r.Context())
	if err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": fleet.TelemetryProvider(st.FleetDomain(), ca), "name": fleet.TelemetryConfigName})
}
