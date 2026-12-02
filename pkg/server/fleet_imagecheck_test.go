package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/imagecheck"
)

type stubScanner struct{ vs imagecheck.VulnSummary }

func (s stubScanner) Run(context.Context, string, imagecheck.Policy) (imagecheck.VulnSummary, imagecheck.SignatureResult, error) {
	return s.vs, imagecheck.SignatureResult{}, nil
}

func waitImageCheck(t *testing.T, s *Server, image string) {
	t.Helper()
	p, _ := s.imageCheckPolicy()
	for i := 0; i < 500; i++ {
		if r, ok := s.imageChecks.Get(image, p); ok && r.State != imagecheck.StateRunning {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("check did not finish")
}

func TestFleetImageGate(t *testing.T) {
	s, _ := fleetTestServer(t)
	s.imageCheckPolicyOverride = &imagecheck.Policy{}
	s.imageChecks = &imagecheck.Service{Scanner: stubScanner{vs: imagecheck.VulnSummary{Counts: map[string]int{"CRITICAL": 2}, Total: 2}}}
	body := `{"fleet":{"metadata":{"name":"bf"},"spec":{"template":{"spec":{"os":{"image":"img:bad"}}}}}}`
	if w := fleetDo(s, "POST", "/api/fleet/fleets", body); w.Code != 409 || !strings.Contains(w.Body.String(), "running") {
		t.Fatalf("first create %d %s", w.Code, w.Body)
	}
	waitImageCheck(t, s, "img:bad")
	w := fleetDo(s, "POST", "/api/fleet/fleets", body)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "2 vulnerabilities at or above CRITICAL") {
		t.Fatalf("blocked create %d %s", w.Code, w.Body)
	}
	over := strings.Replace(body, `}}}}}}`, `}}}}},"imageCheckOverride":"img:bad"}`, 1)
	if w := fleetDo(s, "POST", "/api/fleet/fleets", over); w.Code != 201 || !strings.Contains(w.Body.String(), `"imageCheck"`) {
		t.Fatalf("override %d %s", w.Code, w.Body)
	}
	// Unchanged image: no gate.
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bf", body); w.Code != 200 {
		t.Fatalf("same image %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/imagechecks?image=img:bad", ""); !strings.Contains(w.Body.String(), `"blocked":true`) {
		t.Fatalf("get %s", w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/imagechecks", `{"image":"-x"}`); w.Code != 400 {
		t.Fatalf("bad ref %d", w.Code)
	}
}

func TestDeviceHealth(t *testing.T) {
	s, _ := fleetTestServer(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.nowFunc = func() time.Time { return now }
	var seen []string
	s.promDo = func(_ context.Context, _, path string, _ []byte, _ ...string) (*http.Response, error) {
		seen = append(seen, path)
		val := "42"
		if strings.Contains(path, "last_report") {
			val = "1764590400" // 2025-12-01: stale
		}
		if strings.Contains(path, "power_supply") {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"result":[]}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"result":[{"value":[0,"` + val + `"]}]}}`))}, nil
	}
	w := fleetDo(s, "GET", "/api/fleet/devices/dev1/health", "")
	var h deviceHealth
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if !h.Available || !h.Stale || h.CPUPercent == nil || *h.CPUPercent != 42 || h.BatteryPercent != nil {
		t.Fatalf("health %+v", h)
	}
	if !strings.Contains(strings.Join(seen, " "), "dev1") {
		t.Error("device id not in query")
	}
	s.promDo = nil
	w = fleetDo(s, "GET", "/api/fleet/devices/dev1/health", "")
	if !strings.Contains(w.Body.String(), "telemetry is off") {
		t.Errorf("off: %s", w.Body)
	}
}
