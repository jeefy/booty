package auth_test

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/auth/authtest"
)

func TestRoleMapping(t *testing.T) {
	m := auth.Mapping{Admin: []string{"admins", "user:root@x"}, Operator: []string{"ops"}, Viewer: []string{"*"}}
	cases := []struct {
		user   string
		groups []string
		want   auth.Role
	}{
		{"a@x", []string{"admins", "ops"}, auth.RoleAdmin},
		{"ROOT@x", nil, auth.RoleAdmin},
		{"b@x", []string{"ops"}, auth.RoleOperator},
		{"c@x", nil, auth.RoleViewer},
	}
	for _, c := range cases {
		if got := m.RoleFor(c.user, c.groups); got != c.want {
			t.Errorf("RoleFor(%q,%v) = %v, want %v", c.user, c.groups, got, c.want)
		}
	}
	if got := (auth.Mapping{Operator: []string{"ops"}}).RoleFor("x", []string{"other"}); got != auth.RoleNone {
		t.Errorf("unmapped user got %v", got)
	}
	if got := (auth.Mapping{Default: auth.RoleViewer}).RoleFor("x", nil); got != auth.RoleViewer {
		t.Errorf("default role: %v", got)
	}
	for _, s := range []string{"viewer", "Operator", "admin", "none", ""} {
		if _, err := auth.ParseRole(s); err != nil {
			t.Errorf("ParseRole(%q): %v", s, err)
		}
	}
	if _, err := auth.ParseRole("root"); err == nil {
		t.Error("ParseRole(root) succeeded")
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "auth", "session.key")
	k1, err := auth.LoadOrCreateKey(p)
	if err != nil || len(k1) != 32 {
		t.Fatalf("create: %v %d", err, len(k1))
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("perm: %v %v", err, st.Mode())
	}
	k2, err := auth.LoadOrCreateKey(p)
	if err != nil || string(k1) != string(k2) {
		t.Fatalf("reload differs: %v", err)
	}
	if err := os.WriteFile(p, []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.LoadOrCreateKey(p); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestNewValidation(t *testing.T) {
	key := make([]byte, 32)
	for _, cfg := range []auth.Config{
		{Mode: "ldap"},
		{Mode: auth.ModeOIDC, ClientID: "c", SessionKey: key},
		{Mode: auth.ModeOIDC, Issuer: "not a url", ClientID: "c", SessionKey: key},
		{Mode: auth.ModeOIDC, Issuer: "https://i", ClientID: "c"},
		{Mode: auth.ModeOIDC, Issuer: "https://i", ClientID: "c", SessionKey: key, PublicURL: "booty"},
	} {
		if _, err := auth.New(cfg, nil); err == nil {
			t.Errorf("New(%+v) succeeded", cfg)
		}
	}
}

type env struct {
	p    *authtest.Provider
	a    *auth.Authenticator
	srv  *httptest.Server
	path string
}

const webClient, cliClient = "booty", "bootyctl"

func newEnv(t *testing.T, publicHTTPS bool) *env {
	t.Helper()
	p := authtest.New(t)
	p.Claims = map[string]any{"email": "op@example.com", "groups": []string{"ops"}}
	e := &env{p: p, path: filepath.Join(t.TempDir(), "audit.jsonl")}
	mux := http.NewServeMux()
	var a *auth.Authenticator
	mux.HandleFunc("/auth/login", func(w http.ResponseWriter, r *http.Request) { a.HandleLogin(w, r) })
	mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) { a.HandleCallback(w, r) })
	mux.HandleFunc("/ui/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ui") })
	policy := func(r *http.Request) auth.Role {
		switch {
		case r.URL.Path == "/public":
			return auth.Public
		case r.URL.Path == "/admin":
			return auth.RoleAdmin
		case auth.Mutating(r.Method):
			return auth.RoleOperator
		}
		return auth.RoleViewer
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.SetAuditTarget(r, "thing/x")
		_, _ = io.WriteString(w, auth.Actor(r))
	})
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/ui/") {
			mux.ServeHTTP(w, r)
			return
		}
		a.Middleware(policy, auth.QueryTarget, api).ServeHTTP(w, r)
	}))
	t.Cleanup(e.srv.Close)
	pub := ""
	if publicHTTPS {
		pub = "https://booty.example"
	}
	var err error
	a, err = auth.New(auth.Config{
		Mode: auth.ModeOIDC, Issuer: p.Issuer(), ClientID: webClient, ClientSecret: "s", CLIClientID: cliClient,
		SessionKey: []byte(strings.Repeat("k", 32)), PublicURL: pub,
		Mapping: auth.Mapping{Admin: []string{"admins"}, Operator: []string{"ops"}, Viewer: []string{"viewers"}},
	}, auth.NewAuditLog(e.path, 0))
	if err != nil {
		t.Fatal(err)
	}
	e.a = a
	return e
}

func (e *env) do(t *testing.T, method, path string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestBearerMatrix(t *testing.T) {
	e := newEnv(t, false)
	op := e.p.IDToken(cliClient, "")
	viewer := e.p.Sign(map[string]any{"iss": e.p.Issuer(), "sub": "v", "aud": webClient, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": "v@x", "groups": []string{"viewers"}})
	nobody := e.p.Sign(map[string]any{"iss": e.p.Issuer(), "sub": "n", "aud": webClient, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": []string{"x"}})
	expired := e.p.Sign(map[string]any{"iss": e.p.Issuer(), "sub": "v", "aud": webClient, "exp": time.Now().Add(-time.Hour).Unix(), "iat": time.Now().Add(-2 * time.Hour).Unix(), "groups": []string{"ops"}})
	wrongAud := e.p.Sign(map[string]any{"iss": e.p.Issuer(), "sub": "v", "aud": "other", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": []string{"ops"}})
	wrongIss := e.p.Sign(map[string]any{"iss": "https://evil", "sub": "v", "aud": webClient, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": []string{"ops"}})
	other := authtest.New(t)
	other.Claims = map[string]any{"groups": []string{"admins"}}
	forged := other.IDToken(webClient, "")

	cases := []struct {
		name, method, path string
		hdr                map[string]string
		want               int
	}{
		{"public without creds", "POST", "/public", nil, 200},
		{"no creds", "GET", "/x", nil, 401},
		{"malformed header", "GET", "/x", map[string]string{"Authorization": "Basic abc"}, 401},
		{"garbage token", "GET", "/x", bearer("abc.def.ghi"), 401},
		{"expired", "GET", "/x", bearer(expired), 401},
		{"wrong audience", "GET", "/x", bearer(wrongAud), 401},
		{"wrong issuer", "GET", "/x", bearer(wrongIss), 401},
		{"other provider's key", "GET", "/x", bearer(forged), 401},
		{"unmapped user reads", "GET", "/x", bearer(nobody), 403},
		{"viewer reads", "GET", "/x", bearer(viewer), 200},
		{"viewer mutates", "POST", "/x", bearer(viewer), 403},
		{"operator mutates without CSRF (bearer)", "POST", "/x", bearer(op), 200},
		{"operator admin route", "GET", "/admin", bearer(op), 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, body := e.do(t, c.method, c.path, c.hdr); got != c.want {
				t.Fatalf("%s %s = %d (%s), want %d", c.method, c.path, got, body, c.want)
			}
		})
	}
	if _, body := e.do(t, "POST", "/x?mac=aa", bearer(op)); body != "op@example.com" {
		t.Fatalf("actor = %q", body)
	}
	got := e.a.Audit.Entries(auth.AuditQuery{User: "op@example.com", Result: "ok"})
	if len(got) == 0 || got[0].Target != "thing/x" || got[0].Auth != "bearer" || got[0].Role != auth.RoleOperator {
		t.Fatalf("audit: %+v", got)
	}
	if d := e.a.Audit.Entries(auth.AuditQuery{Result: "denied"}); len(d) == 0 {
		t.Fatal("denied mutation not audited")
	}
	reloaded := auth.NewAuditLog(e.path, 0)
	if n := len(reloaded.Entries(auth.AuditQuery{})); n != len(e.a.Audit.Entries(auth.AuditQuery{})) {
		t.Fatalf("persisted %d entries", n)
	}
	if n := len(e.a.Audit.Entries(auth.AuditQuery{Limit: 1})); n != 1 {
		t.Fatalf("limit: %d", n)
	}
}

// login runs the browser flow against the fake provider and returns the
// client holding the cookies.
func login(t *testing.T, e *env) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	res, err := c.Get(e.srv.URL + "/auth/login?return=/ui/%23/zfs")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 || res.Request.URL.Path != "/ui/" || res.Request.URL.Fragment != "/zfs" {
		t.Fatalf("login ended at %d %s", res.StatusCode, res.Request.URL)
	}
	return c
}

func cookie(c *http.Client, u, name string) *http.Cookie {
	pu, _ := url.Parse(u)
	for _, ck := range c.Jar.Cookies(pu) {
		if ck.Name == name {
			return ck
		}
	}
	return nil
}

func TestSessionLoginAndCSRF(t *testing.T) {
	e := newEnv(t, false)
	c := login(t, e)
	csrf := cookie(c, e.srv.URL, auth.CSRFCookie)
	if csrf == nil || cookie(c, e.srv.URL, auth.SessionCookie) == nil {
		t.Fatal("session cookies missing")
	}
	send := func(method string, hdr map[string]string) int {
		req, _ := http.NewRequest(method, e.srv.URL+"/x", nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if s := send("GET", nil); s != 200 {
		t.Fatalf("GET with session = %d", s)
	}
	if s := send("POST", nil); s != 403 {
		t.Fatalf("POST without CSRF = %d", s)
	}
	if s := send("POST", map[string]string{auth.CSRFHeader: "wrong"}); s != 403 {
		t.Fatalf("POST with wrong CSRF = %d", s)
	}
	if s := send("DELETE", map[string]string{auth.CSRFHeader: csrf.Value}); s != 200 {
		t.Fatalf("DELETE with CSRF = %d", s)
	}
	req := httptest.NewRequest("GET", "/auth/me", nil)
	for _, ck := range c.Jar.Cookies(mustURL(e.srv.URL)) {
		req.AddCookie(ck)
	}
	me := e.a.Describe(req)
	if !me.Authenticated || me.Identity.Role != auth.RoleOperator || me.CSRFToken != csrf.Value || me.Identity.Method != "session" {
		t.Fatalf("me: %+v", me)
	}
	// A tampered session is rejected.
	sess := cookie(c, e.srv.URL, auth.SessionCookie)
	bad := httptest.NewRequest("GET", "/x", nil)
	bad.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: "x" + sess.Value})
	if _, err := e.a.Identify(bad); err == nil {
		t.Fatal("tampered session accepted")
	}
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }

func TestLoginCookieFlags(t *testing.T) {
	e := newEnv(t, true)
	rec := httptest.NewRecorder()
	e.a.HandleLogin(rec, httptest.NewRequest("GET", "/auth/login?return=//evil.com", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("login: %d", rec.Code)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if got := loc.Query().Get("redirect_uri"); got != "https://booty.example/auth/callback" {
		t.Fatalf("redirect_uri %q", got)
	}
	ck := rec.Result().Cookies()[0]
	if !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
		t.Fatalf("state cookie flags: %+v", ck)
	}
	// Completing the flow at the fake provider gives the session cookies.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	code, err := noFollow.Do(mustReq(t, loc.String()))
	if err != nil {
		t.Fatal(err)
	}
	_ = code.Body.Close()
	cb, _ := url.Parse(code.Header.Get("Location"))
	req := httptest.NewRequest("GET", "/auth/callback?"+cb.RawQuery, nil)
	req.AddCookie(ck)
	rec = httptest.NewRecorder()
	e.a.HandleCallback(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/ui/" {
		t.Fatalf("callback: %d %s (open redirect must fall back to /ui/)", rec.Code, rec.Header().Get("Location"))
	}
	for _, c := range rec.Result().Cookies() {
		if !c.Secure || c.SameSite != http.SameSiteLaxMode {
			t.Fatalf("cookie %s flags: %+v", c.Name, c)
		}
		if c.Name == auth.SessionCookie && !c.HttpOnly {
			t.Fatal("session cookie must be HttpOnly")
		}
		if c.Name == auth.CSRFCookie && c.HttpOnly {
			t.Fatal("CSRF cookie must be readable by the UI")
		}
	}
	// Replaying the callback without the state cookie fails.
	rec = httptest.NewRecorder()
	e.a.HandleCallback(rec, httptest.NewRequest("GET", "/auth/callback?"+cb.RawQuery, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("callback without state: %d", rec.Code)
	}
}

func mustReq(t *testing.T, u string) *http.Request {
	t.Helper()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestNoneMode(t *testing.T) {
	a, err := auth.New(auth.Config{Mode: auth.ModeNone}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := a.Middleware(func(*http.Request) auth.Role { return auth.RoleAdmin }, auth.QueryTarget, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, auth.Actor(r))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x?mac=aa", nil))
	if rec.Code != 200 || rec.Body.String() != "anonymous" {
		t.Fatalf("none mode: %d %s", rec.Code, rec.Body)
	}
	if e := a.Audit.Entries(auth.AuditQuery{}); len(e) != 1 || e[0].Target != "mac=aa" || e[0].Auth != "none" {
		t.Fatalf("audit: %+v", e)
	}
	if cc := a.ClientConfig(t.Context()); cc.Mode != auth.ModeNone || cc.Issuer != "" {
		t.Fatalf("client config: %+v", cc)
	}
}

func TestClientConfig(t *testing.T) {
	e := newEnv(t, false)
	cc := e.a.ClientConfig(t.Context())
	if cc.ClientID != cliClient || cc.DeviceAuthorizationEndpoint != e.p.Issuer()+"/device/code" || cc.Scopes[len(cc.Scopes)-1] != "offline_access" {
		t.Fatalf("client config: %+v", cc)
	}
}

func TestWebSocketUpgradeCSRFAndOrigin(t *testing.T) {
	e := newEnv(t, false)
	c := login(t, e)
	csrf := cookie(c, e.srv.URL, auth.CSRFCookie)
	op := e.p.IDToken(webClient, "")
	send := func(cl *http.Client, hdr map[string]string) int {
		req, _ := http.NewRequest("GET", e.srv.URL+"/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	same := e.srv.URL
	cases := []struct {
		name string
		cl   *http.Client
		hdr  map[string]string
		want int
	}{
		{"session without CSRF subprotocol", c, map[string]string{"Origin": same, "Sec-WebSocket-Protocol": "v5.channel.k8s.io"}, 403},
		{"session with wrong CSRF", c, map[string]string{"Origin": same, "Sec-WebSocket-Protocol": "v5.channel.k8s.io, booty.csrf.nope"}, 403},
		{"session cross-origin", c, map[string]string{"Origin": "https://evil.example", "Sec-WebSocket-Protocol": "v5.channel.k8s.io, booty.csrf." + csrf.Value}, 403},
		{"session same-origin with CSRF", c, map[string]string{"Origin": same, "Sec-WebSocket-Protocol": "v5.channel.k8s.io, booty.csrf." + csrf.Value}, 200},
		{"session CSRF in query is not accepted", c, map[string]string{"Origin": same}, 403},
		{"bearer without Origin", http.DefaultClient, map[string]string{"Authorization": "Bearer " + op}, 200},
		{"bearer cross-origin", http.DefaultClient, map[string]string{"Authorization": "Bearer " + op, "Origin": "http://evil.example"}, 403},
	}
	for _, tc := range cases {
		if got := send(tc.cl, tc.hdr); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
	entries := e.a.Audit.Entries(auth.AuditQuery{Route: "/ws", Result: "denied"})
	if len(entries) != 5 {
		t.Fatalf("denied upgrades audited: %d", len(entries))
	}
}
