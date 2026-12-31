package auth_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jeefy/booty/pkg/auth"
)

// TestClientConfigLogsEachDiscoveryFailureOnce: GET /auth/config is
// public, so a client that polls it must not repeat the discovery warning
// on every request. A new reason is logged again (B10).
func TestClientConfigLogsEachDiscoveryFailureOnce(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	var issuer string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "down", code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token",
			"jwks_uri": issuer + "/keys", "device_authorization_endpoint": issuer + "/device/code",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	defer idp.Close()
	issuer = idp.URL
	a, err := auth.New(auth.Config{Mode: auth.ModeOIDC, Issuer: issuer, ClientID: "booty", SessionKey: bytes.Repeat([]byte("k"), 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	warnings := func() int { return strings.Count(buf.String(), "OIDC discovery failed") }

	for range 3 {
		if cc := a.ClientConfig(t.Context()); cc.DeviceAuthorizationEndpoint != "" {
			t.Fatalf("device endpoint %q while discovery fails", cc.DeviceAuthorizationEndpoint)
		}
	}
	if n := warnings(); n != 1 {
		t.Fatalf("3 polls of a failing issuer logged %d warnings, want 1:\n%s", n, buf.String())
	}
	status.Store(http.StatusServiceUnavailable)
	a.ClientConfig(t.Context())
	a.ClientConfig(t.Context())
	if n := warnings(); n != 2 {
		t.Fatalf("a new failure reason brought the warnings to %d, want 2:\n%s", n, buf.String())
	}
	status.Store(http.StatusOK)
	if cc := a.ClientConfig(t.Context()); cc.DeviceAuthorizationEndpoint != issuer+"/device/code" {
		t.Fatalf("device endpoint %q after the issuer recovered", cc.DeviceAuthorizationEndpoint)
	}
	if n := warnings(); n != 2 {
		t.Fatalf("a successful discovery logged a warning:\n%s", buf.String())
	}
}
