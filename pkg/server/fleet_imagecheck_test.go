package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/fleet/fleettest"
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

// tagScanner pins every image to a fixed digest and blocks "*:bad" tags.
type tagScanner struct{}

func (tagScanner) Run(_ context.Context, image string, _ imagecheck.Policy) (imagecheck.VulnSummary, imagecheck.SignatureResult, error) {
	vs := imagecheck.VulnSummary{Counts: map[string]int{}, Digest: imagecheck.Pin(image, "x@sha256:0123abcd")}
	if strings.HasSuffix(image, ":bad") {
		vs.Counts["CRITICAL"], vs.Total = 1, 1
	}
	return vs, imagecheck.SignatureResult{}, nil
}

func gatedServer(t *testing.T) (*Server, *fleettest.Server, *auth.AuditLog) {
	t.Helper()
	s, fk := fleetTestServer(t)
	s.imageCheckPolicyOverride = &imagecheck.Policy{}
	s.imageChecks = &imagecheck.Service{Scanner: tagScanner{}}
	audit := auth.NewAuditLog("", 0)
	a, err := auth.New(auth.Config{Mode: auth.ModeNone}, audit)
	if err != nil {
		t.Fatal(err)
	}
	s.auth = a
	return s, fk, audit
}

func overrides(l *auth.AuditLog) int {
	n := 0
	for _, e := range l.Entries(auth.AuditQuery{}) {
		if e.Event == "imagecheck.override" {
			n++
		}
	}
	return n
}

func TestFleetImageGatePinsDigest(t *testing.T) {
	s, fk, _ := gatedServer(t)
	body := `{"fleet":{"metadata":{"name":"bf"},"spec":{"template":{"spec":{"os":{"image":"quay.io/os:good"}}}}}}`
	_ = fleetDo(s, "POST", "/api/fleet/fleets", body)
	waitImageCheck(t, s, "quay.io/os:good")
	if w := fleetDo(s, "POST", "/api/fleet/fleets", body); w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	if got := fk.Fleets["bf"].Spec.Template.OSImage(); got != "quay.io/os@sha256:0123abcd" {
		t.Fatalf("rolled out %q, want the checked digest", got)
	}
}

func TestFleetRollbackIsGated(t *testing.T) {
	s, fk, audit := gatedServer(t)
	f := fleet.Fleet{APIVersion: "v1beta1", Kind: "Fleet"}
	f.Metadata.Name = "bf"
	f.Spec.Selector = &fleet.LabelSelector{MatchLabels: map[string]string{"os": "bf"}}
	f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "quay.io/os:bad"}}
	fk.PutFleet(f) // v1: an image the check now blocks
	f.Metadata.Generation = 2
	f.Metadata.Annotations = nil
	f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "quay.io/os@sha256:feed"}}
	fk.PutFleet(f) // v2: current

	rb := `{"confirm":"bf","templateVersion":"v1"}`
	_ = fleetDo(s, "POST", "/api/fleet/fleets/bf/rollback", rb)
	waitImageCheck(t, s, "quay.io/os:bad")
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bf/rollback", rb); w.Code != 409 || !strings.Contains(w.Body.String(), "image blocked") {
		t.Fatalf("blocked rollback %d %s", w.Code, w.Body)
	}
	if overrides(audit) != 0 {
		t.Fatal("override audited without one")
	}
	over := `{"confirm":"bf","templateVersion":"v1","imageCheckOverride":"quay.io/os:bad"}`
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bf/rollback", over); w.Code != 200 {
		t.Fatalf("override rollback %d %s", w.Code, w.Body)
	}
	if overrides(audit) != 1 {
		t.Fatalf("override audits: %d", overrides(audit))
	}
}

func TestFleetOverrideAuditedOnlyAfterWrite(t *testing.T) {
	s, fk, audit := gatedServer(t)
	fk.AddFleet("bf", nil) // the create below conflicts
	body := `{"fleet":{"metadata":{"name":"bf"},"spec":{"selector":{"matchLabels":{"a":"b"}},"template":{"spec":{"os":{"image":"quay.io/os:bad"}}}}},"imageCheckOverride":"quay.io/os:bad"}`
	_ = fleetDo(s, "POST", "/api/fleet/fleets", body)
	waitImageCheck(t, s, "quay.io/os:bad")
	if w := fleetDo(s, "POST", "/api/fleet/fleets", body); w.Code < 400 {
		t.Fatalf("create over existing fleet: %d %s", w.Code, w.Body)
	}
	if n := overrides(audit); n != 0 {
		t.Fatalf("failed write audited as override: %d", n)
	}
}

// gateScanner holds every check until gate is closed, then fails it.
type gateScanner struct {
	gate  chan struct{}
	calls *atomic.Int32
}

func (g gateScanner) Run(context.Context, string, imagecheck.Policy) (imagecheck.VulnSummary, imagecheck.SignatureResult, error) {
	<-g.gate
	g.calls.Add(1)
	return imagecheck.VulnSummary{}, imagecheck.SignatureResult{}, errors.New("registry denied")
}

// lastOverride is the newest imagecheck.override audit entry.
func lastOverride(l *auth.AuditLog) (auth.AuditEntry, bool) {
	for _, e := range l.Entries(auth.AuditQuery{}) {
		if e.Event == "imagecheck.override" {
			return e, true
		}
	}
	return auth.AuditEntry{}, false
}

// fleetImageBody is a PUT /api/fleet/fleets/<name> body that sets the OS
// image, with imageCheckOverride when override is set.
func fleetImageBody(name, image, override string) string {
	b := `{"fleet":{"metadata":{"name":"` + name + `"},"spec":{"selector":{"matchLabels":{"os":"bf"}},"template":{"spec":{"os":{"image":"` + image + `"}}}}}`
	if override != "" {
		b += `,"imageCheckOverride":"` + override + `"`
	}
	return b + "}"
}

// TestFleetApplyOverrideWhileImageCheckRunning checks that a typed
// override goes through while the image check runs and after it failed,
// is audited with why the check did not pass, and that the failed check
// is not restarted by the next write (F12). Without an override both
// writes still get 409.
func TestFleetApplyOverrideWhileImageCheckRunning(t *testing.T) {
	s, fk, audit := gatedServer(t)
	sc := gateScanner{gate: make(chan struct{}), calls: &atomic.Int32{}}
	s.imageChecks = &imagecheck.Service{Scanner: sc}
	released := false
	release := func() {
		if !released {
			released = true
			close(sc.gate)
		}
	}
	t.Cleanup(release)
	for _, name := range []string{"bf", "bf2"} {
		f := fleet.Fleet{APIVersion: "v1beta1", Kind: "Fleet"}
		f.Metadata.Name = name
		f.Spec.Selector = &fleet.LabelSelector{MatchLabels: map[string]string{"os": "bf"}}
		f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "quay.io/os:v1"}}
		fk.PutFleet(f)
	}
	const img = "quay.io/os:new"

	// Running: no override is 409 and names the override, an override
	// goes through.
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bf", fleetImageBody("bf", img, "")); w.Code != 409 || !strings.Contains(w.Body.String(), "image check running for "+img) ||
		!strings.Contains(w.Body.String(), "type the image as imageCheckOverride") {
		t.Fatalf("write without override while running: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bf", fleetImageBody("bf", img, img)); w.Code != 200 {
		t.Fatalf("override while running: %d %s", w.Code, w.Body)
	}
	if got := fk.Fleets["bf"].Spec.Template.OSImage(); got != img {
		t.Errorf("fleet bf rolls out %q, want the typed %s (no digest yet)", got, img)
	}
	if e, ok := lastOverride(audit); !ok || e.Reason != "image check still running" {
		t.Errorf("override audit while running: %+v (found %v), want reason %q", e, ok, "image check still running")
	}

	// Failed: the error is kept, so no override is 409 "failed" (naming
	// image-check --force for the image) and an override goes through
	// without a new check.
	release()
	waitImageCheck(t, s, img)
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bf2", fleetImageBody("bf2", img, "")); w.Code != 409 || !strings.Contains(w.Body.String(), "image check failed (registry denied)") ||
		!strings.Contains(w.Body.String(), "bootyctl fleet image-check --force "+img) {
		t.Fatalf("write without override after the check failed: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bf2", fleetImageBody("bf2", img, img)); w.Code != 200 {
		t.Fatalf("override after the check failed: %d %s", w.Code, w.Body)
	}
	if e, ok := lastOverride(audit); !ok || e.Reason != "image check failed: registry denied" {
		t.Errorf("override audit after the error: %+v (found %v), want reason %q", e, ok, "image check failed: registry denied")
	}
	if n := overrides(audit); n != 2 {
		t.Errorf("override audits: %d, want 2", n)
	}
	if n := sc.calls.Load(); n != 1 {
		t.Errorf("scanner ran %d times, want 1 (the failed check is kept)", n)
	}
}

func TestOverrideReason(t *testing.T) {
	for _, tc := range []struct {
		rep  imagecheck.Report
		want string
	}{
		{imagecheck.Report{State: imagecheck.StateRunning}, "image check still running"},
		{imagecheck.Report{State: imagecheck.StateError, Error: "registry denied"}, "image check failed: registry denied"},
		{imagecheck.Report{State: imagecheck.StateDone, Decision: imagecheck.Decision{Blocked: true, Reasons: []string{"no signature", "2 vulnerabilities at or above CRITICAL"}}}, "no signature; 2 vulnerabilities at or above CRITICAL"},
		{imagecheck.Report{State: imagecheck.StateDone}, "image check did not resolve a digest"},
		{imagecheck.Report{State: imagecheck.StateDone, PinnedImage: "quay.io/os@sha256:0123abcd"}, "image check passed"},
	} {
		if got := overrideReason(tc.rep); got != tc.want {
			t.Errorf("overrideReason(%+v) = %q, want %q", tc.rep, got, tc.want)
		}
	}
}
