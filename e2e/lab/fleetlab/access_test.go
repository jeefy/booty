package fleetlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
)

const labServer = "http://10.77.0.11:8080"

func TestBearerToken(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cache := func(server, token string, expiry time.Time) []byte {
		b, err := json.Marshal(map[string]any{server: map[string]any{
			"idToken": token, "refreshToken": "refresh-secret", "expiry": expiry,
			"clientID": "booty", "tokenURL": "https://dex.lab.booty.test/token",
		}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tok, err := BearerToken(cache(labServer, "id-secret", now.Add(time.Hour)), labServer, now, 30*time.Second)
	if err != nil || tok != "id-secret" {
		t.Fatalf("BearerToken = %q, %v", tok, err)
	}
	for name, c := range map[string]struct {
		cache  []byte
		server string
	}{
		"expired":        {cache(labServer, "id-secret", now.Add(10*time.Second)), labServer},
		"other server":   {cache("http://10.77.0.12:8080", "id-secret", now.Add(time.Hour)), labServer},
		"no token":       {cache(labServer, "", now.Add(time.Hour)), labServer},
		"not JSON":       {[]byte("id-secret"), labServer},
		"trailing slash": {cache(labServer, "id-secret", now.Add(time.Hour)), labServer + "/"},
	} {
		_, err := BearerToken(c.cache, c.server, now, 30*time.Second)
		if err == nil {
			t.Errorf("%s: BearerToken succeeded", name)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error echoes the cache: %v", name, err)
		}
	}
}

func meJSON(t *testing.T, me auth.Me) []byte {
	t.Helper()
	b, err := json.Marshal(me)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCheckMe(t *testing.T) {
	admin := &auth.Identity{Username: "admin@lab.booty.test", Role: auth.RoleAdmin, Method: "bearer"}
	raw := meJSON(t, auth.Me{Mode: auth.ModeOIDC, Authenticated: true, Identity: admin})
	if !strings.Contains(string(raw), `"role":"admin"`) {
		t.Fatalf("auth.Role does not marshal as text: %s", raw)
	}
	id, err := CheckMe(raw, auth.RoleAdmin)
	if err != nil || id.Username != admin.Username {
		t.Fatalf("CheckMe = %+v, %v", id, err)
	}
	session := *admin
	session.Method = "session"
	viewer := *admin
	viewer.Role = auth.RoleViewer
	for name, me := range map[string]auth.Me{
		"auth none":         {Mode: "none", Authenticated: true, Identity: admin},
		"not authenticated": {Mode: auth.ModeOIDC},
		"session":           {Mode: auth.ModeOIDC, Authenticated: true, Identity: &session},
		"viewer":            {Mode: auth.ModeOIDC, Authenticated: true, Identity: &viewer},
	} {
		if _, err := CheckMe(meJSON(t, me), auth.RoleAdmin); err == nil {
			t.Errorf("%s: CheckMe succeeded", name)
		}
	}
	if _, err := CheckMe([]byte("<html>"), auth.RoleAdmin); err == nil {
		t.Error("CheckMe accepted HTML")
	}
}

func TestCheckStatus(t *testing.T) {
	const domain = "fleet.lab.booty.test"
	// The fields pkg/server/fleet.go fleetStatus writes.
	good := `{"enabled":true,"apiURL":"https://api.fleet.lab.booty.test",` +
		`"agentURL":"https://agent-api.fleet.lab.booty.test","issuer":"https://dex.lab.booty.test",` +
		`"domain":"fleet.lab.booty.test","telemetry":true,"imageChecks":false,"version":"v1.2.0","devices":0}`
	s, err := CheckStatus([]byte(good), domain)
	if err != nil || s.Version != "v1.2.0" || s.Devices == nil || *s.Devices != 0 {
		t.Fatalf("CheckStatus = %+v, %v", s, err)
	}
	for name, raw := range map[string]string{
		"disabled":     `{"enabled":false}`,
		"other domain": strings.ReplaceAll(good, "fleet.lab.booty.test", "fleet.example.com"),
		"unreachable":  strings.Replace(good, `"devices":0}`, `"error":"dial tcp: refused"}`, 1),
		"no version":   strings.Replace(good, `"version":"v1.2.0",`, "", 1),
		"not JSON":     "<html>",
	} {
		if _, err := CheckStatus([]byte(raw), domain); err == nil {
			t.Errorf("%s: CheckStatus succeeded", name)
		}
	}
}

func TestAudit(t *testing.T) {
	route := ConsoleRoute("ws 1")
	if route != "/api/fleet/devices/ws%201/console" {
		t.Fatalf("ConsoleRoute = %q", route)
	}
	es := []auth.AuditEntry{
		{User: "admin", Method: http.MethodGet, Route: route, Status: http.StatusForbidden, Result: "denied", Auth: "bearer"},
		{User: "admin", Method: http.MethodGet, Route: route, Status: http.StatusSwitchingProtocols, Result: "ok",
			Event: "console.start", Session: "s1", Reason: "lab phase 6"},
		{User: "admin", Route: route, Status: http.StatusSwitchingProtocols, Result: "ok", Event: "console.stop", Session: "s1"},
	}
	raw, err := json.Marshal(map[string]any{"entries": es})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseAudit(raw)
	if err != nil || len(got) != 3 {
		t.Fatalf("ParseAudit = %d entries, %v", len(got), err)
	}
	if e, ok := ConsoleStart(got, "admin", route, "lab phase 6"); !ok || e.Session != "s1" {
		t.Errorf("ConsoleStart = %+v, %v", e, ok)
	}
	for _, c := range [][3]string{{"other", route, "lab phase 6"}, {"admin", route, "other"}, {"admin", "/x", "lab phase 6"}} {
		if _, ok := ConsoleStart(got, c[0], c[1], c[2]); ok {
			t.Errorf("ConsoleStart(%q) matched", c)
		}
	}
	if _, ok := CrossOriginDenied(got, "admin", route); !ok {
		t.Error("CrossOriginDenied found nothing")
	}
	if _, ok := CrossOriginDenied(got[1:], "admin", route); ok {
		t.Error("CrossOriginDenied matched a console session")
	}
	if _, err := ParseAudit([]byte("[]")); err == nil {
		t.Error("ParseAudit accepted a list")
	}
}

func TestConsoleUpgrade(t *testing.T) {
	var origins []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !auth.IsWebSocketUpgrade(r):
			http.Error(w, "not an upgrade", http.StatusBadRequest)
		case !slices.Equal(auth.Subprotocols(r), []string{fleet.ConsoleProtocol}):
			http.Error(w, "subprotocols", http.StatusBadRequest)
		case r.URL.Path != ConsoleRoute("ws1") || r.URL.Query().Get("reason") != "lab check" || r.URL.Query().Get("tty") != "false":
			http.Error(w, "url "+r.URL.String(), http.StatusBadRequest)
		case r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Sec-WebSocket-Key") == "" ||
			r.Header.Get("Sec-WebSocket-Version") != "13":
			http.Error(w, "headers", http.StatusBadRequest)
		default:
			origins = append(origins, (*auth.Authenticator)(nil).SameOrigin(r))
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	for _, origin := range []string{"http://attacker.invalid", srv.URL} {
		req, err := ConsoleUpgrade(context.Background(), srv.URL+"/", "ws1", "lab check", "tok", origin)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %s: status %d", origin, resp.StatusCode)
		}
	}
	if !slices.Equal(origins, []bool{false, true}) {
		t.Errorf("SameOrigin = %v, want [false true]", origins)
	}
}
