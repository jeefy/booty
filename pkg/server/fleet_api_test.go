package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/fleet/fleettest"
)

func fleetTestServer(t *testing.T) (*Server, *fleettest.Server) {
	t.Helper()
	fk := fleettest.New()
	t.Cleanup(fk.Close)
	c, err := fleet.New(fk.Config())
	if err != nil {
		t.Fatal(err)
	}
	return &Server{fleetOverride: c, nowFunc: time.Now}, fk
}

func fleetDo(s *Server, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if strings.HasPrefix(path, "/fleet/bundle/") {
		s.handleFleetBundleDownload(w, req)
	} else {
		s.handleFleetAPI(w, req)
	}
	return w
}

func TestFleetAPIEnrollmentQueue(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddER("dev1", map[string]string{"agent": "x"}, time.Now())
	fk.AddER("dev2", nil, time.Now().Add(-time.Minute))
	fk.AddFleet("bluefin", map[string]string{"os": "bluefin"})

	if w := fleetDo(s, "GET", "/api/fleet/enrollmentrequests?state=pending", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"Pending"`) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/enrollmentrequests?state=bogus", ""); w.Code != 400 {
		t.Fatalf("bad state: %d", w.Code)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev1/approve", `{"labels":{"ring":"canary","gpu":"nvidia","site":""},"fleet":"bluefin"}`); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	got := fk.Approvals["dev1"]
	want := map[string]string{"ring": "canary", "gpu": "nvidia", "os": "bluefin", "fleet": "bluefin"}
	if !got.Approved || len(got.Labels) != len(want) {
		t.Fatalf("approval %+v", got)
	}
	for k, v := range want {
		if got.Labels[k] != v {
			t.Fatalf("label %s=%q, want %q (%+v)", k, got.Labels[k], v, got.Labels)
		}
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev1/deny", ""); w.Code != 409 {
		t.Fatalf("decide twice: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/approve", `{"labels":{"os":"other"},"fleet":"bluefin"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "conflicts") {
		t.Fatalf("conflict: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/approve", `{"labels":{"bad key":"x"}}`); w.Code != 400 {
		t.Fatalf("bad label: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/approve", `{"fleet":"nope"}`); w.Code != 404 {
		t.Fatalf("missing fleet: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/deny", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"Denied"`) {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/enrollmentrequests/nope", ""); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
	if w := fleetDo(s, "GET", "/api/fleet/bogus", ""); w.Code != 404 {
		t.Fatalf("bogus: %d", w.Code)
	}
}

// TestFleetDenyMarksRequestDenied checks F15: Flight Control 1.4.1
// ignores an approval with approved: false, so a deny sets the condition
// Denied=True through the status subresource.
func TestFleetDenyMarksRequestDenied(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddER("dev2", nil, time.Now())
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/deny", ""); w.Code != 200 {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/enrollmentrequests?state=denied", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"name":"dev2"`) {
		t.Errorf("denied requests: %d %s, want dev2", w.Code, w.Body)
	}
	fk.Mu.Lock()
	st := fk.ERs["dev2"].Status
	fk.Mu.Unlock()
	var denied *fleet.Condition
	for i, c := range st.Conditions {
		if c.Type == "Denied" {
			denied = &st.Conditions[i]
		}
	}
	if denied == nil || denied.Status != "True" || denied.Reason == "" || !strings.Contains(denied.Message, "via Booty") || denied.LastTransitionTime == nil {
		t.Fatalf("stored status %+v, want a condition Denied=True with a reason, a message and a time", st)
	}
	if w := fleetDo(s, "POST", "/api/fleet/enrollmentrequests/dev2/approve", ""); w.Code != 409 {
		t.Errorf("approve after deny: %d %s, want 409", w.Code, w.Body)
	}
}

func TestFleetAPIDevicesEvents(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddDevice("ws1", map[string]string{"ring": "canary"}, "Online", time.Now())
	fk.AddFleet("bluefin", nil)
	fk.Events = []fleet.Event{{Reason: "DeviceConnected", InvolvedObject: struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}{"Device", "ws1"}}}

	if w := fleetDo(s, "GET", "/api/fleet/devices?labelSelector=ring%3Dcanary&status=Online", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"ws1"`) {
		t.Fatalf("devices: %d %s", w.Code, w.Body)
	}
	if last := fk.Requests[len(fk.Requests)-1]; !strings.Contains(last, "status.summary.status%3DOnline") {
		t.Fatalf("field selector not sent: %s", last)
	}
	if w := fleetDo(s, "GET", "/api/fleet/devices?status=a,b", ""); w.Code != 400 {
		t.Fatalf("injection: %d", w.Code)
	}
	if w := fleetDo(s, "GET", "/api/fleet/devices/ws1", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "bluefin:stable") {
		t.Fatalf("device: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "PUT", "/api/fleet/devices/ws1/labels", `{"labels":{"ring":"stable"}}`); w.Code != 200 || fk.Devices["ws1"].Metadata.Labels["ring"] != "stable" {
		t.Fatalf("labels: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "PUT", "/api/fleet/devices/ws1/labels", `{"labels":{"ring":"has space"}}`); w.Code != 400 {
		t.Fatalf("bad labels: %d", w.Code)
	}
	if w := fleetDo(s, "GET", "/api/fleet/fleets", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"bluefin"`) {
		t.Fatalf("fleets: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/events?device=ws1&since=1h", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "DeviceConnected") {
		t.Fatalf("events: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/events?reason=a,b", ""); w.Code != 400 {
		t.Fatalf("event injection: %d", w.Code)
	}
	if w := fleetDo(s, "GET", "/api/fleet/events?since=yesterday", ""); w.Code != 400 {
		t.Fatalf("bad since: %d", w.Code)
	}
}

func TestFleetAPIEnrollmentBundle(t *testing.T) {
	s, _ := fleetTestServer(t)
	w := fleetDo(s, "POST", "/api/fleet/enrollment-bundles", `{"ttl":"2d","labels":{"site":"home"}}`)
	if w.Code != 201 {
		t.Fatalf("bundle: %d %s", w.Code, w.Body)
	}
	var b fleetBundleResponse
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.ConfigYAML, "agent-api.fleet.home.lan") || !strings.Contains(b.Ignition, "config.yaml") || b.QRPNG == "" {
		t.Fatalf("bundle %+v", b)
	}
	if png, _ := base64.StdEncoding.DecodeString(b.QRPNG); !strings.HasPrefix(string(png), "\x89PNG") {
		t.Fatal("qr is not a PNG")
	}
	i := strings.Index(b.InstallCommand, "/fleet/bundle/")
	if i < 0 {
		t.Fatal(b.InstallCommand)
	}
	path := strings.Fields(b.InstallCommand[i:])[0]
	if w := fleetDo(s, "GET", path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), b.ConfigYAML) {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "GET", path, ""); w.Code != 404 {
		t.Fatalf("second download: %d", w.Code)
	}
	for _, bad := range []string{`{"ttl":"5m"}`, `{"ttl":"400d"}`, `{"labels":{"x":"a b"}}`, `{"bogus":1}`} {
		if w := fleetDo(s, "POST", "/api/fleet/enrollment-bundles", bad); w.Code != 400 {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	// Expired ids are refused.
	id, _ := s.bundles.put("x", time.Now().Add(-time.Hour))
	if w := fleetDo(s, "GET", "/fleet/bundle/"+id, ""); w.Code != 404 {
		t.Fatalf("expired: %d", w.Code)
	}
}

func TestFleetAPIBundleScriptRuns(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	s, _ := fleetTestServer(t)
	id, _ := s.bundles.put("enrollment-service: {}\n", time.Now())
	w := fleetDo(s, "GET", "/fleet/bundle/"+id, "")
	script := w.Body.String()
	// Run the heredoc part against a temp root.
	dir := t.TempDir()
	script = strings.ReplaceAll(script, "/etc/flightctl", filepath.Join(dir, "etc/flightctl"))
	script = strings.ReplaceAll(script, "systemctl", "true")
	script = strings.Replace(script, "if ! command -v flightctl-agent", "if false && ! command -v flightctl-agent", 1)
	f := filepath.Join(dir, "s.sh")
	_ = os.WriteFile(f, []byte(script), 0o700)
	if out, err := osexec.Command("/bin/sh", f).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "etc/flightctl/config.yaml"))
	if string(got) != "enrollment-service: {}\n" {
		t.Fatalf("config %q", got)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "etc/flightctl/config.yaml")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestFleetAPIStream(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddER("dev1", nil, time.Now())
	fk.AddDevice("ws1", nil, "Online", time.Now())
	old := fleetStreamInterval
	fleetStreamInterval = 10 * time.Millisecond
	defer func() { fleetStreamInterval = old }()
	srv := httptest.NewServer(http.HandlerFunc(s.handleFleetAPI))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/fleet/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var saw []string
	added := false
	for sc.Scan() {
		l := sc.Text()
		if !strings.HasPrefix(l, "event: ") {
			continue
		}
		saw = append(saw, l[7:])
		if l == "event: ready" && !added {
			fk.AddER("dev2", nil, time.Now())
			added = true
		} else if added && l == "event: enrollments" {
			break
		}
	}
	if strings.Join(saw, ",") != "enrollments,devices,ready,enrollments" {
		t.Fatalf("events: %v", saw)
	}
}

// TestFleetAPIRolesAndAudit runs approvals through the full handler: a
// viewer is refused, an operator succeeds and the audit log names them.
func TestFleetAPIRolesAndAudit(t *testing.T) {
	fk := fleettest.New()
	defer fk.Close()
	c, err := fleet.New(fk.Config())
	if err != nil {
		t.Fatal(err)
	}
	old := serverCreated
	serverCreated = func(s *Server) { s.fleetOverride = c }
	defer func() { serverCreated = old }()
	e := newAuthEnv(t)
	fk.AddER("dev1", nil, time.Now())

	if st, body := e.do(t, "GET", "/api/fleet/enrollmentrequests", e.tokens[auth.RoleViewer], nil); st != 200 || !strings.Contains(body, "dev1") {
		t.Fatalf("viewer list: %d %s", st, body)
	}
	if st, _ := e.do(t, "POST", "/api/fleet/enrollmentrequests/dev1/approve", e.tokens[auth.RoleViewer], map[string]any{}); st != 403 {
		t.Fatalf("viewer approve: %d", st)
	}
	if st, body := e.do(t, "POST", "/api/fleet/enrollmentrequests/dev1/approve", e.tokens[auth.RoleOperator], map[string]any{"labels": map[string]string{"ring": "canary"}}); st != 200 {
		t.Fatalf("operator approve: %d %s", st, body)
	}
	_, body := e.do(t, "GET", "/auth/audit?route=/api/fleet/", e.tokens[auth.RoleAdmin], nil)
	if !strings.Contains(body, `"user":"ops@x"`) || !strings.Contains(body, "fleet/enrollmentrequests/dev1/approve") {
		t.Fatalf("audit: %s", body)
	}
}

func TestFleetAPIStreamCap(t *testing.T) {
	s, _ := fleetTestServer(t)
	for range maxStreams {
		if !s.streams.acquire(maxStreams) {
			t.Fatal("slot refused below the cap")
		}
	}
	rec := httptest.NewRecorder()
	s.handleFleetAPI(rec, httptest.NewRequest("GET", "/api/fleet/stream", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", rec.Code)
	}
	s.streams.release()
	if !s.streams.acquire(maxStreams) {
		t.Fatal("released slot not reusable")
	}
}
