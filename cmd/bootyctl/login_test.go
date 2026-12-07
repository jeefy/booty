package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/auth/authtest"
)

func fakeBooty(t *testing.T, p *authtest.Provider) *httptest.Server {
	t.Helper()
	a, err := auth.New(auth.Config{
		Mode: auth.ModeOIDC, Issuer: p.Issuer(), ClientID: "booty", CLIClientID: "bootyctl",
		SessionKey: bytes.Repeat([]byte("k"), 32), Mapping: auth.Mapping{Operator: []string{"ops"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/config", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(a.ClientConfig(r.Context()))
	})
	mux.HandleFunc("/auth/me", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(a.Describe(r)) })
	mux.Handle("/platform/status", a.Middleware(func(*http.Request) auth.Role { return auth.RoleViewer }, auth.QueryTarget, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"distribution":"k0s"}`))
	})))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestLoginDeviceFlowRefreshLogout(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cfg", "booty", "tokens.json")
	t.Setenv("BOOTY_TOKEN_CACHE", cache)
	t.Setenv("BOOTY_TOKEN", "")
	p := authtest.New(t)
	p.Claims = map[string]any{"email": "op@example.com", "groups": []string{"ops"}}
	srv := fakeBooty(t, p)

	if _, err := run(t, "--server", srv.URL, "status"); err == nil || !strings.Contains(err.Error(), "bootyctl login") {
		t.Fatalf("unauthenticated status: %v", err)
	}
	go func() {
		for {
			if polls, _ := p.Counts(); polls > 0 {
				p.ApproveDevice()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	out, err := run(t, "--server", srv.URL, "login")
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if !strings.Contains(out, "ABCD-EFGH") || !strings.Contains(out, "op@example.com") || !strings.Contains(out, "operator") {
		t.Fatalf("login output:\n%s", out)
	}
	st, err := os.Stat(cache)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token cache perm: %v %v", err, st)
	}
	if dst, _ := os.Stat(filepath.Dir(cache)); dst.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir perm %v", dst.Mode())
	}
	if out, err := run(t, "--server", srv.URL, "whoami"); err != nil || !strings.Contains(out, "Role:    operator") {
		t.Fatalf("whoami: %v\n%s", err, out)
	}

	// An ID token about to expire is refreshed before the request.
	m, _ := loadTokens()
	ct := m[srv.URL]
	ct.Expiry = time.Now().Add(10 * time.Second)
	m[srv.URL] = ct
	if err := saveTokens(m); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "--server", srv.URL, "whoami"); err != nil {
		t.Fatal(err)
	}
	if _, refreshes := p.Counts(); refreshes != 1 {
		t.Fatalf("refreshes = %d", refreshes)
	}

	if out, err := run(t, "--server", srv.URL, "logout"); err != nil || !strings.Contains(out, "Logged out") {
		t.Fatalf("logout: %v %s", err, out)
	}
	if out, _ := run(t, "--server", srv.URL, "whoami"); !strings.Contains(out, "Not logged in") {
		t.Fatalf("after logout:\n%s", out)
	}
}

func TestLoginAuthDisabled(t *testing.T) {
	t.Setenv("BOOTY_TOKEN_CACHE", filepath.Join(t.TempDir(), "tokens.json"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"mode":"none","authenticated":true}`))
	}))
	defer srv.Close()
	if out, err := run(t, "--server", srv.URL, "login"); err != nil || !strings.Contains(out, "disabled") {
		t.Fatalf("login: %v %s", err, out)
	}
}

func TestBootyTokenEnv(t *testing.T) {
	t.Setenv("BOOTY_TOKEN_CACHE", filepath.Join(t.TempDir(), "tokens.json"))
	p := authtest.New(t)
	p.Claims = map[string]any{"groups": []string{"ops"}, "email": "ci@x"}
	srv := fakeBooty(t, p)
	t.Setenv("BOOTY_TOKEN", p.IDToken("bootyctl", ""))
	if out, err := run(t, "--server", srv.URL, "whoami"); err != nil || !strings.Contains(out, "ci@x") {
		t.Fatalf("whoami with BOOTY_TOKEN: %v %s", err, out)
	}
}
