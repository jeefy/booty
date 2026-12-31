package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/auth/authtest"
	"github.com/jeefy/booty/pkg/config"
)

// TestNewAuthenticatorSplitsRoleEnvOnCommasAndSpaces: BOOTY_AUTHADMINS,
// BOOTY_AUTHOPERATORS, BOOTY_AUTHVIEWERS and BOOTY_OIDCSCOPES are lists
// split on commas and whitespace (A3). Not parallel: it changes viper and
// the default logger.
func TestNewAuthenticatorSplitsRoleEnvOnCommasAndSpaces(t *testing.T) {
	config.LoadConfig()
	p := authtest.New(t)
	setFlag(t, config.DataDir, t.TempDir())
	setFlag(t, config.Auth, "oidc")
	setFlag(t, config.OIDCIssuer, p.Issuer())
	setFlag(t, config.OIDCClientID, "booty")
	t.Setenv("BOOTY_AUTHADMINS", "user:a@x,user:b@x")
	t.Setenv("BOOTY_AUTHOPERATORS", "ops,devs")
	t.Setenv("BOOTY_AUTHVIEWERS", "viewers, user:v@x")
	t.Setenv("BOOTY_OIDCSCOPES", "openid,email groups")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a, err := newAuthenticator()
	if err != nil {
		t.Fatal(err)
	}
	m := a.Mapping()
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"admins", m.Admin, []string{"user:a@x", "user:b@x"}},
		{"operators", m.Operator, []string{"ops", "devs"}},
		{"viewers", m.Viewer, []string{"viewers", "user:v@x"}},
		{"scopes", a.ClientConfig(context.Background()).Scopes, []string{"openid", "email", "groups", "offline_access"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	out := buf.String()
	if strings.Contains(out, "no --authAdmins") {
		t.Errorf("warned about missing admins: %s", out)
	}
	for _, want := range []string{`admins="[user:a@x user:b@x]"`, `operators="[ops devs]"`, `viewers="[viewers user:v@x]"`, `scopes="[openid email groups]"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the startup line lacks %s: %s", want, out)
		}
	}
}

// TestNewAuthenticatorEmptyEnvLists: with BOOTY_OIDCSCOPES unset the
// default scopes are requested, and a BOOTY_AUTHADMINS of only separators
// is no admins at all, so the no-admins warning is logged. Not parallel:
// it changes viper, the environment and the default logger.
func TestNewAuthenticatorEmptyEnvLists(t *testing.T) {
	config.LoadConfig()
	p := authtest.New(t)
	setFlag(t, config.DataDir, t.TempDir())
	setFlag(t, config.Auth, "oidc")
	setFlag(t, config.OIDCIssuer, p.Issuer())
	setFlag(t, config.OIDCClientID, "booty")
	t.Setenv("BOOTY_AUTHADMINS", ",")
	t.Setenv("BOOTY_OIDCSCOPES", "")
	if err := os.Unsetenv("BOOTY_OIDCSCOPES"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a, err := newAuthenticator()
	if err != nil {
		t.Fatal(err)
	}
	if m := a.Mapping(); len(m.Admin) != 0 {
		t.Errorf("admins = %q, want none", m.Admin)
	}
	out := buf.String()
	for _, want := range []string{"no --authAdmins", `scopes="[openid profile email groups]"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %s: %s", want, out)
		}
	}
}

// TestNewAuthenticatorTrustsOIDCCAFile: --oidcCAFile adds a private CA
// for the issuer on top of the system roots (B10). Discovery is lazy, so
// ClientConfig shows it: the device endpoint is empty when discovery fails.
func TestNewAuthenticatorTrustsOIDCCAFile(t *testing.T) {
	config.LoadConfig()
	var issuer string
	idp := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token",
			"jwks_uri": issuer + "/keys", "device_authorization_endpoint": issuer + "/device/code",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	// The handshake errors of the untrusted case must not reach the
	// captured default logger from the server's goroutine.
	idp.Config.ErrorLog = log.New(io.Discard, "", 0)
	idp.StartTLS()
	defer idp.Close()
	issuer = idp.URL
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idp.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	setFlag(t, config.DataDir, dir)
	setFlag(t, config.Auth, "oidc")
	setFlag(t, config.OIDCIssuer, issuer)
	setFlag(t, config.OIDCClientID, "booty")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	deviceEndpoint := func(file string) string {
		t.Helper()
		setFlag(t, config.OIDCCAFile, file)
		a, err := newAuthenticator()
		if err != nil {
			t.Fatalf("--oidcCAFile=%q: %v", file, err)
		}
		return a.ClientConfig(context.Background()).DeviceAuthorizationEndpoint
	}
	if got := deviceEndpoint(caFile); got != issuer+"/device/code" {
		t.Errorf("with --oidcCAFile the device endpoint is %q, want %q", got, issuer+"/device/code")
	}
	if got := deviceEndpoint(""); got != "" {
		t.Errorf("without --oidcCAFile the device endpoint is %q, want empty (the CA is not trusted)", got)
	}
	if !strings.Contains(buf.String(), "OIDC discovery failed") || !strings.Contains(buf.String(), "x509") {
		t.Errorf("a failed discovery is not logged: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "caFile="+caFile) {
		t.Errorf("the startup line does not log caFile=%s: %s", caFile, buf.String())
	}

	notPEM := filepath.Join(dir, "not-pem.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A zero-byte file is what a failed `kubectl ... > file` leaves behind.
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{notPEM, empty, filepath.Join(dir, "missing.pem")} {
		setFlag(t, config.OIDCCAFile, f)
		if _, err := newAuthenticator(); err == nil || !strings.Contains(err.Error(), "--oidcCAFile") {
			t.Errorf("--oidcCAFile=%s: error %v, want one naming --oidcCAFile", f, err)
		}
	}
}
