package login

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	fakeRedirect = "http://booty.invalid/auth/callback"
	fakeEmail    = "admin@lab.booty.test"
	fakePassword = "pw-'quoted' & <secret>"
)

// fakeDex serves the pages of Dex's password connector that DexAccepts
// walks: /auth redirects to /auth/local, whose form posts to
// /auth/local/login; success redirects through /approval to the client.
func fakeDex(t *testing.T, action string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	discovery := func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                        srv.URL,
			"token_endpoint":                srv.URL + "/token",
			"device_authorization_endpoint": srv.URL + "/device/code",
			"scopes_supported":              []string{"openid"},
		})
	}
	mux.HandleFunc("/.well-known/openid-configuration", discovery)
	mux.HandleFunc("/other/.well-known/openid-configuration", discovery)
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != WebClientID || q.Get("redirect_uri") != fakeRedirect || q.Get("response_type") != "code" || q.Get("state") != "labprobe" {
			http.Error(w, "bad authorize request "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "dex", Value: "1", Path: "/"})
		http.Redirect(w, r, "/auth/local?state=abc", http.StatusFound)
	})
	mux.HandleFunc("/auth/local", func(w http.ResponseWriter, r *http.Request) {
		if action == "" {
			_, _ = fmt.Fprint(w, `<html><body>no form here</body></html>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<form method="post" action="%s">
<input type="text" id="login" name="login">
<input type="password" id="password" name="password">
<button type="submit" id="submit-login">Login</button>
</form>`, action)
	})
	mux.HandleFunc("/auth/local/login", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("dex"); err != nil || r.Method != http.MethodPost || r.URL.Query().Get("state") != "abc" {
			http.Error(w, "bad login request", http.StatusBadRequest)
			return
		}
		switch {
		case r.PostFormValue("login") == "denied@lab.booty.test":
			http.Redirect(w, r, fakeRedirect+"?error=access_denied&state=labprobe", http.StatusSeeOther)
		case r.PostFormValue("login") == "nocode@lab.booty.test":
			http.Redirect(w, r, fakeRedirect+"?state=labprobe", http.StatusSeeOther)
		case r.PostFormValue("login") == fakeEmail && r.PostFormValue("password") == fakePassword:
			http.Redirect(w, r, "/approval?req=1", http.StatusSeeOther)
		case r.PostFormValue("login") == "teapot@lab.booty.test":
			w.WriteHeader(http.StatusTeapot)
		default:
			_, _ = fmt.Fprint(w, `<div id="login-error" class="dex-error-box">Invalid Email Address and password.</div>`)
		}
	})
	mux.HandleFunc("/approval", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fakeRedirect+"?code=the-code&state=labprobe", http.StatusSeeOther)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDexAccepts(t *testing.T) {
	ctx := context.Background()
	srv := fakeDex(t, "/auth/local/login?back=&amp;state=abc")
	for _, c := range []struct {
		email, password string
		want            bool
		wantErr         bool
	}{
		{fakeEmail, fakePassword, true, false},
		{fakeEmail, "wrong", false, false},
		{"denied@lab.booty.test", fakePassword, false, true},
		{"nocode@lab.booty.test", fakePassword, false, true},
		{"teapot@lab.booty.test", fakePassword, false, true},
	} {
		ok, err := DexAccepts(ctx, srv.Client(), srv.URL, WebClientID, fakeRedirect, c.email, c.password)
		if ok != c.want || (err != nil) != c.wantErr {
			t.Errorf("%s: got %t, %v; want %t, error %t", c.email, ok, err, c.want, c.wantErr)
		}
		if err != nil && (strings.Contains(err.Error(), c.password) || strings.Contains(err.Error(), "the-code")) {
			t.Errorf("%s: error %q leaks a secret", c.email, err)
		}
	}
}

func TestDexAcceptsRejectsOddForms(t *testing.T) {
	ctx := context.Background()
	for name, action := range map[string]string{
		"no form":        "",
		"foreign action": "https://evil.example/steal",
	} {
		srv := fakeDex(t, action)
		if ok, err := DexAccepts(ctx, srv.Client(), srv.URL, WebClientID, fakeRedirect, fakeEmail, fakePassword); ok || err == nil {
			t.Errorf("%s: got %t, %v; want an error", name, ok, err)
		}
	}
}

func TestDiscover(t *testing.T) {
	ctx := context.Background()
	srv := fakeDex(t, "/auth/local/login")
	d, err := Discover(ctx, srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if d.Issuer != srv.URL || d.TokenEndpoint != srv.URL+"/token" || d.DeviceAuthorizationEndpoint != srv.URL+"/device/code" {
		t.Errorf("Discover = %+v", d)
	}
	if _, err := Discover(ctx, srv.Client(), srv.URL+"/other"); err == nil {
		t.Error("Discover accepted a document of another issuer")
	}
}
