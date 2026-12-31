package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/auth/authtest"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/monitor"
	"github.com/jeefy/booty/pkg/platform"
)

type authRoute struct {
	method, path string
	want         auth.Role
}

// authMatrix lists every route Booty serves with the role it needs.
// Machine endpoints are auth.Public; keep docs/auth.md in sync.
var authMatrix = []authRoute{
	// Machine and login endpoints.
	{"GET", "/", auth.Public},
	{"GET", "/healthz", auth.Public},
	{"GET", "/ignition.json?mac=02:00:00:00:00:01", auth.Public},
	{"GET", "/ignition/user.json?mac=02:00:00:00:00:01", auth.Public},
	{"GET", "/ignition/builtin.json?mac=02:00:00:00:00:01", auth.Public},
	{"GET", "/booty.ipxe?mac=02:00:00:00:00:01", auth.Public},
	{"GET", "/update-check?mac=02:00:00:00:00:01", auth.Public},
	{"GET", "/version.txt", auth.Public},
	{"GET", "/version.json", auth.Public},
	{"POST", "/booted?mac=02:00:00:00:00:01", auth.Public},
	{"POST", "/health?mac=02:00:00:00:00:01", auth.Public},
	{"POST", "/cluster/ready?mac=02:00:00:00:00:01", auth.Public},
	{"POST", "/fleet/enroll", auth.Public},
	{"GET", "/fleet/k0s?arch=amd64", auth.Public},
	{"GET", "/fleet/join.sh", auth.Public},
	{"GET", "/fleet/bundle/0123456789abcdef", auth.Public},
	{"POST", "/alerts/notify", auth.Public},
	{"POST", "/alerts/webhook/r1", auth.Public},
	{"GET", "/monitor/apps", auth.Public},
	{"GET", "/monitor/apps/x/history", auth.Optional},
	{"GET", "/data/flatcar/x", auth.Public},
	{"GET", "/ui/index.html", auth.Public},
	{"GET", "/boot/ipxe.efi", auth.Public},
	{"GET", "/bluefin/02:00:00:00:00:01/bluefin-node.ign", auth.Public},
	{"POST", "/bluefin/02:00:00:00:00:01/installed", auth.Public},
	{"GET", "/auth/login", auth.Public},
	{"GET", "/auth/callback", auth.Public},
	{"POST", "/auth/logout", auth.Public},
	{"GET", "/auth/me", auth.Public},
	{"GET", "/auth/config", auth.Public},
	{"POST", "/register", auth.Optional},
	// Reads.
	{"GET", "/hosts?mac=02:00:00:00:00:01", auth.RoleViewer},
	{"GET", "/booty.json", auth.RoleViewer},
	{"GET", "/info", auth.RoleViewer},
	{"GET", "/flatcar/pin", auth.RoleViewer},
	{"GET", "/config", auth.RoleViewer},
	{"GET", "/config/template?name=ignition.yaml", auth.RoleViewer},
	{"POST", "/config/template/validate", auth.RoleViewer},
	{"GET", "/cluster", auth.RoleViewer},
	{"GET", "/platform/status", auth.RoleViewer},
	{"GET", "/apps", auth.RoleViewer},
	{"GET", "/apps/catalog", auth.RoleViewer},
	{"GET", "/apps/catalog/search?q=x", auth.RoleViewer},
	{"GET", "/apps/repos", auth.RoleViewer},
	{"GET", "/apps/x", auth.RoleViewer},
	{"GET", "/alerts/receivers", auth.RoleViewer},
	{"GET", "/alerts/active", auth.RoleViewer},
	{"GET", "/alerts/silences", auth.RoleViewer},
	{"GET", "/alerts/rules", auth.RoleViewer},
	{"GET", "/autopilot", auth.RoleViewer},
	{"GET", "/autopilot/reports/x.md", auth.RoleViewer},
	{"GET", "/power", auth.RoleViewer},
	{"GET", "/storage", auth.RoleViewer},
	{"GET", "/api/zfs", auth.RoleViewer},
	{"POST", "/api/zfs/preview", auth.RoleViewer},
	{"GET", "/api/zfs/pools", auth.RoleViewer},
	{"GET", "/api/zfs/events", auth.RoleViewer},
	{"GET", "/api/fleet/enrollmentrequests", auth.RoleViewer},
	{"GET", "/api/fleet/enrollmentrequests/dev1", auth.RoleViewer},
	{"GET", "/api/fleet/devices", auth.RoleViewer},
	{"GET", "/api/fleet/devices/ws1", auth.RoleViewer},
	{"GET", "/api/fleet/devices/ws1/rendered", auth.RoleViewer},
	{"GET", "/api/fleet/devices/ws1/console", auth.RoleOperator},
	{"GET", "/api/fleet/fleets", auth.RoleViewer},
	{"GET", "/api/fleet/events", auth.RoleViewer},
	{"GET", "/api/fleet/stream", auth.RoleViewer},
	{"GET", "/api/zfs/metrics?node=n", auth.RoleViewer},
	{"GET", "/api/zfs/snapshots/list", auth.RoleViewer},
	// Mutations.
	{"POST", "/unregister", auth.RoleOperator},
	{"POST", "/flatcar/pin", auth.RoleOperator},
	{"PUT", "/config/template?name=ignition.yaml", auth.RoleOperator},
	{"POST", "/cluster/taint-control-plane", auth.RoleOperator},
	{"POST", "/platform/promote", auth.RoleOperator},
	{"POST", "/platform/mode", auth.RoleOperator},
	{"POST", "/platform/bootstrap", auth.RoleOperator},
	{"POST", "/platform/config", auth.RoleOperator},
	{"POST", "/apps", auth.RoleOperator},
	{"POST", "/apps/repos", auth.RoleOperator},
	{"DELETE", "/apps/repos/x", auth.RoleOperator},
	{"PUT", "/apps/x", auth.RoleOperator},
	{"DELETE", "/apps/x", auth.RoleOperator},
	{"POST", "/apps/x/secrets", auth.RoleOperator},
	{"POST", "/alerts/receivers", auth.RoleOperator},
	{"DELETE", "/alerts/receivers/x", auth.RoleOperator},
	{"POST", "/alerts/test", auth.RoleOperator},
	{"POST", "/alerts/silences", auth.RoleOperator},
	{"DELETE", "/alerts/silences/x", auth.RoleOperator},
	{"PUT", "/alerts/rules/x", auth.RoleOperator},
	{"POST", "/fleet/token", auth.RoleOperator},
	{"DELETE", "/fleet/token", auth.RoleOperator},
	{"POST", "/autopilot/host/02:00:00:00:00:01/clear", auth.RoleOperator},
	{"POST", "/autopilot/bluefin/release/1/clear", auth.RoleOperator},
	{"POST", "/power/02:00:00:00:00:01/reboot", auth.RoleOperator},
	{"POST", "/api/zfs/jobs", auth.RoleOperator},
	{"POST", "/api/fleet/enrollment-bundles", auth.RoleOperator},
	{"POST", "/api/fleet/enrollmentrequests/dev1/approve", auth.RoleOperator},
	{"POST", "/api/fleet/enrollmentrequests/dev1/deny", auth.RoleOperator},
	{"PUT", "/api/fleet/devices/ws1/labels", auth.RoleOperator},
	{"POST", "/api/fleet/devices/ws1/resume", auth.RoleOperator},
	{"POST", "/api/fleet/devices/ws1/decommission", auth.RoleOperator},
	{"POST", "/api/zfs/objects", auth.RoleOperator},
	{"POST", "/somewhere/unknown", auth.RoleOperator},
	{"GET", "/somewhere/unknown", auth.RoleViewer},
	// Admin.
	{"GET", "/cluster/kubeconfig", auth.RoleAdmin},
	{"GET", "/auth/audit", auth.RoleAdmin},
	{"GET", "/auth/settings", auth.RoleAdmin},
}

func TestRouteRoleMatrix(t *testing.T) {
	s := &Server{}
	for _, c := range authMatrix {
		if got := s.routeRole(httptest.NewRequest(c.method, c.path, nil)); got != c.want {
			t.Errorf("%s %s needs %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

type authEnv struct {
	srv    *httptest.Server
	p      *authtest.Provider
	tokens map[auth.Role]string
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	return newAuthEnvWith(t, Options{})
}

// newAuthEnvWith is newAuthEnv with extra handler options (o.WebDir,
// o.BootFiles and o.Auth are filled in).
func newAuthEnvWith(t *testing.T, o Options) *authEnv {
	t.Helper()
	_, dir := newTestServer(t)
	p := authtest.New(t)
	a, err := auth.New(auth.Config{
		Mode: auth.ModeOIDC, Issuer: p.Issuer(), ClientID: "booty", SessionKey: bytes.Repeat([]byte("k"), 32),
		Mapping: auth.Mapping{Admin: []string{"admins"}, Operator: []string{"ops"}, Viewer: []string{"viewers"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &authEnv{p: p, tokens: map[auth.Role]string{}}
	for role, group := range map[auth.Role]string{auth.RoleNone: "nobody", auth.RoleViewer: "viewers", auth.RoleOperator: "ops", auth.RoleAdmin: "admins"} {
		e.tokens[role] = p.Sign(map[string]any{"iss": p.Issuer(), "sub": group, "aud": "booty", "email": group + "@x", "groups": []string{group}, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	}
	o.WebDir, o.BootFiles, o.Auth = dir, testBootFiles, a
	e.srv = httptest.NewServer(NewHandler(o))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *authEnv) do(t *testing.T, method, path, token string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// TestAuthEnforcedOnEveryRoute sends every route without credentials and
// one role short of what it needs; the handler must never run.
func TestAuthEnforcedOnEveryRoute(t *testing.T) {
	e := newAuthEnv(t)
	for _, c := range authMatrix {
		if c.want == auth.Public || c.want == auth.Optional {
			if st, body := e.do(t, c.method, c.path, "", nil); st == 401 || st == 403 {
				t.Errorf("machine route %s %s refused without credentials: %d %s", c.method, c.path, st, body)
			}
			continue
		}
		if st, _ := e.do(t, c.method, c.path, "", nil); st != 401 {
			t.Errorf("%s %s without credentials = %d, want 401", c.method, c.path, st)
		}
		if st, _ := e.do(t, c.method, c.path, e.tokens[c.want-1], nil); st != 403 {
			t.Errorf("%s %s as %v = %d, want 403", c.method, c.path, c.want-1, st)
		}
	}
	for _, path := range []string{"/booty.json", "/info", "/storage", "/auth/me"} {
		if st, body := e.do(t, "GET", path, e.tokens[auth.RoleViewer], nil); st != 200 {
			t.Errorf("viewer GET %s = %d %s", path, st, body)
		}
	}
	if st, body := e.do(t, "GET", "/auth/audit?result=denied&limit=5", e.tokens[auth.RoleAdmin], nil); st != 200 || !strings.Contains(body, `"result":"denied"`) {
		t.Errorf("admin audit = %d %s", st, body)
	}
	if st, _ := e.do(t, "GET", "/auth/audit?since=bogus", e.tokens[auth.RoleAdmin], nil); st != 400 {
		t.Errorf("bad since = %d", st)
	}
}

func TestRegisterSelfRegistrationOnly(t *testing.T) {
	e := newAuthEnv(t)
	host := map[string]any{"mac": "02:00:00:00:00:42", "hostname": "new", "os": "flatcar"}
	if st, body := e.do(t, "POST", "/register", "", host); st != 200 {
		t.Fatalf("anonymous create = %d %s", st, body)
	}
	host["hostname"] = "hijacked"
	if st, _ := e.do(t, "POST", "/register", "", host); st != 403 {
		t.Fatalf("anonymous overwrite = %d, want 403", st)
	}
	if st, _ := e.do(t, "POST", "/register", e.tokens[auth.RoleViewer], host); st != 403 {
		t.Fatalf("viewer overwrite = %d, want 403", st)
	}
	if st, _ := e.do(t, "POST", "/register", "garbage", host); st != 401 {
		t.Fatalf("invalid token = %d, want 401", st)
	}
	if h, _ := hardware.Get("02:00:00:00:00:42"); h.Hostname != "new" {
		t.Fatalf("hostname changed to %q", h.Hostname)
	}
	host["hostname"] = "renamed"
	if st, body := e.do(t, "POST", "/register", e.tokens[auth.RoleOperator], host); st != 200 {
		t.Fatalf("operator overwrite = %d %s", st, body)
	}
	if h, _ := hardware.Get("02:00:00:00:00:42"); h.Hostname != "renamed" {
		t.Fatalf("hostname %q", h.Hostname)
	}
	if st, body := e.do(t, "GET", "/auth/audit?route=/register", e.tokens[auth.RoleAdmin], nil); st != 200 || !strings.Contains(body, `"user":"ops@x"`) || !strings.Contains(body, `"target":"mac=02:00:00:00:00:42"`) {
		t.Fatalf("audit = %d %s", st, body)
	}
}

func TestZFSActorIsAuthenticatedUser(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/zfs/jobs", nil)
	r.Header.Set("X-Booty-User", "spoofed")
	if got := zfsActor(r); got != "anonymous" {
		t.Fatalf("unauthenticated actor = %q", got)
	}
	r = r.WithContext(auth.WithIdentity(r.Context(), &auth.Identity{Username: "alice"}))
	if got := zfsActor(r); got != "alice" {
		t.Fatalf("actor = %q", got)
	}
}

// TestMonitorHistoryAcceptsNotifyTokenUnderOIDC sends the deploy
// watchdog's request through the whole handler: the notify token must
// get past the OIDC middleware, not only the handler's own check (A1).
func TestMonitorHistoryAcceptsNotifyTokenUnderOIDC(t *testing.T) {
	e := newAuthEnvWith(t, Options{NotifyToken: "nt", Monitor: monitor.New(nil, nil, nil)})
	get := func(hdr string) int {
		t.Helper()
		req, _ := http.NewRequest("GET", e.srv.URL+"/monitor/apps/x/history", nil)
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	for _, c := range []struct {
		name, hdr string
		want      int
	}{
		{"notify token", "Bearer nt", 200},
		{"notify token, lower-case scheme", "bearer nt", 200},
		{"wrong token", "Bearer wrong", 401},
		{"no credentials", "", 401},
		{"viewer", "Bearer " + e.tokens[auth.RoleViewer], 200},
		{"role none", "Bearer " + e.tokens[auth.RoleNone], 401},
	} {
		if got := get(c.hdr); got != c.want {
			t.Errorf("%s: GET /monitor/apps/x/history = %d, want %d", c.name, got, c.want)
		}
	}
	for _, p := range []string{"/hosts", "/cluster/kubeconfig", "/platform/status"} {
		if st, _ := e.do(t, http.MethodGet, p, "nt", nil); st != http.StatusUnauthorized {
			t.Errorf("GET %s with the notify token = %d, want 401", p, st)
		}
	}
}

// TestLogoutRefusesCrossOrigin: /auth/logout is public, so the handler
// checks the Origin itself. A cross-site form POST carries no session
// (SameSite=Lax) but must not clear the user's cookies either (A2).
func TestLogoutRefusesCrossOrigin(t *testing.T) {
	e := newAuthEnv(t)
	// post returns the status, the cookies the answer clears and how many
	// Set-Cookie headers it has.
	post := func(origin string) (int, map[string]bool, int) {
		t.Helper()
		req, _ := http.NewRequest("POST", e.srv.URL+"/auth/logout", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		cleared := map[string]bool{}
		for _, c := range res.Cookies() {
			if c.MaxAge < 0 {
				cleared[c.Name] = true
			}
		}
		return res.StatusCode, cleared, len(res.Header.Values("Set-Cookie"))
	}
	// Origin: null, as a sandboxed page sends, has no host and is refused
	// like a foreign Origin.
	for _, origin := range []string{"https://evil.example", "null"} {
		if st, _, set := post(origin); st != http.StatusForbidden || set != 0 {
			t.Errorf("logout with Origin %q = %d with %d Set-Cookie, want 403 and none", origin, st, set)
		}
	}
	for _, origin := range []string{"", e.srv.URL} {
		st, cleared, _ := post(origin)
		if st != http.StatusNoContent || !cleared[auth.SessionCookie] || !cleared[auth.CSRFCookie] {
			t.Errorf("logout with Origin %q = %d clearing %v, want 204 clearing both cookies", origin, st, cleared)
		}
	}
}

// TestDexIdentityNeedsAdmin: an operator may switch the bundled Dex on and
// set its URLs, but the fields that decide who can log in (the static
// user, the connector and the secrets) need the admin role (A9).
func TestDexIdentityNeedsAdmin(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	e := newAuthEnvWith(t, Options{Platform: pm})
	hash := "$2y$10$" + strings.Repeat("a", 53)
	identity := []struct {
		field string
		dex   map[string]any
	}{
		{"adminEmail", map[string]any{"adminEmail": "ops@x", "adminPasswordHash": hash}},
		{"adminPasswordHash", map[string]any{"adminPasswordHash": hash}},
		{"connector", map[string]any{"connector": map[string]any{"type": "github", "id": "github", "name": "GitHub"}}},
		{"clearConnector", map[string]any{"clearConnector": true}},
		{"clientSecret", map[string]any{"clientSecret": "s"}},
		{"connectorSecret", map[string]any{"connectorSecret": "s"}},
	}
	post := func(role auth.Role, dex map[string]any) (int, string) {
		t.Helper()
		return e.do(t, "POST", "/platform/config", e.tokens[role], map[string]any{"addons": map[string]any{"dex": dex}})
	}
	for _, c := range identity {
		if st, body := post(auth.RoleOperator, c.dex); st != http.StatusForbidden {
			t.Errorf("operator sets dex %s: %d %s, want 403", c.field, st, body)
		}
	}
	if d := pm.State().Addons.Dex; d != (platform.DexConfig{}) {
		t.Fatalf("an operator changed the Dex settings: %+v", d)
	}
	urls := map[string]any{"enabled": false, "issuer": "https://dex.lab.booty.test", "bootyURL": "https://booty.lab.booty.test"}
	if st, body := post(auth.RoleOperator, urls); st != http.StatusOK {
		t.Errorf("operator sets the dex URLs: %d %s, want 200", st, body)
	}
	for _, c := range identity {
		if st, body := post(auth.RoleAdmin, c.dex); st == http.StatusForbidden {
			t.Errorf("admin sets dex %s: %d %s", c.field, st, body)
		}
	}
	if got := pm.State().Addons.Dex.AdminEmail; got != "ops@x" {
		t.Errorf("after the admin's change adminEmail = %q, want ops@x", got)
	}
}

// TestDexIdentityAllowedWithoutAuth: under --auth=none every caller is an
// admin, so the Dex identity fields TestDexIdentityNeedsAdmin keeps from
// an operator stay settable.
func TestDexIdentityAllowedWithoutAuth(t *testing.T) {
	_, dir := newTestServer(t)
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(Options{WebDir: dir, BootFiles: testBootFiles, Platform: pm}))
	t.Cleanup(srv.Close)
	if r := do(t, http.MethodPost, srv.URL+"/platform/config", `{"addons":{"dex":{"adminEmail":"a@lab.booty.test"}}}`); r.status != http.StatusOK {
		t.Fatalf("POST /platform/config = %d %s, want 200", r.status, r.body)
	}
	if got := pm.State().Addons.Dex.AdminEmail; got != "a@lab.booty.test" {
		t.Errorf("adminEmail = %q, want a@lab.booty.test", got)
	}
}
