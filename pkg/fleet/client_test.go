package fleet

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientVersionUsesClientCredentials(t *testing.T) {
	var issuer *httptest.Server
	issuer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "token_endpoint": issuer.URL + "/token",
				"authorization_endpoint": issuer.URL + "/auth", "jwks_uri": issuer.URL + "/keys"})
		case "/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "client_credentials" {
				http.Error(w, "bad grant", 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at","id_token":"idt","token_type":"bearer"}`))
		}
	}))
	defer issuer.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer idt" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"version":"v1.4.1"}`))
	}))
	defer api.Close()
	caOf := func(s *httptest.Server) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	}
	c, err := New(Config{APIURL: api.URL, CAPEM: caOf(api), Issuer: issuer.URL, IssuerCAPEM: caOf(issuer), ClientID: "flightctl", ClientSecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Version(context.Background())
	if err != nil || v != "v1.4.1" {
		t.Fatalf("version %q err %v", v, err)
	}
	if _, err := New(Config{APIURL: api.URL}); err == nil {
		t.Error("accepted missing credentials")
	}
}
