// Package authtest is a fake OIDC provider for tests: discovery, JWKS,
// authorization code (with PKCE), device flow and refresh grants, issuing
// RS256 ID tokens with configurable claims.
package authtest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// Provider is a running fake issuer.
type Provider struct {
	*httptest.Server
	key *rsa.PrivateKey

	mu sync.Mutex
	// Claims are added to every ID token (email, groups, ...).
	Claims map[string]any
	// TTL of issued ID tokens (default 1h).
	TTL time.Duration
	// Now is the issuing clock.
	Now func() time.Time
	// DeviceApproved controls whether the device grant succeeds yet;
	// DevicePolls counts token polls.
	DeviceApproved bool
	DevicePolls    int
	// Refreshes counts refresh_token grants.
	Refreshes int
	codes     map[string]codeGrant
}

type codeGrant struct {
	clientID, nonce, challenge string
}

// New starts a provider; it is closed with the test.
func New(t testing.TB) *Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{key: key, Claims: map[string]any{}, TTL: time.Hour, Now: time.Now, codes: map[string]codeGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("/keys", p.jwks)
	mux.HandleFunc("/auth", p.authorize)
	mux.HandleFunc("/token", p.token)
	mux.HandleFunc("/device/code", p.deviceCode)
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// ApproveDevice lets the pending device grant succeed.
func (p *Provider) ApproveDevice() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.DeviceApproved = true
}

// Counts returns the device polls and refresh grants so far.
func (p *Provider) Counts() (devicePolls, refreshes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.DevicePolls, p.Refreshes
}

// Issuer is the issuer URL.
func (p *Provider) Issuer() string { return p.URL }

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"issuer":                                p.URL,
		"authorization_endpoint":                p.URL + "/auth",
		"token_endpoint":                        p.URL + "/token",
		"jwks_uri":                              p.URL + "/keys",
		"device_authorization_endpoint":         p.URL + "/device/code",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
}

// authorize approves at once and redirects back with a code.
func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "PKCE required", http.StatusBadRequest)
		return
	}
	code := randomString()
	p.mu.Lock()
	p.codes[code] = codeGrant{clientID: q.Get("client_id"), nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
	p.mu.Unlock()
	u, _ := url.Parse(q.Get("redirect_uri"))
	v := u.Query()
	v.Set("code", code)
	v.Set("state", q.Get("state"))
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *Provider) deviceCode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"device_code":               "dev-code",
		"user_code":                 "ABCD-EFGH",
		"verification_uri":          p.URL + "/device",
		"verification_uri_complete": p.URL + "/device?user_code=ABCD-EFGH",
		"expires_in":                60,
		"interval":                  1,
	})
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	clientID := r.Form.Get("client_id")
	if u, _, ok := r.BasicAuth(); ok {
		clientID = u
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		g, ok := p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			oauthErr(w, "invalid_grant")
			return
		}
		p.issue(w, g.clientID, g.nonce)
	case "urn:ietf:params:oauth:grant-type:device_code":
		p.DevicePolls++
		if !p.DeviceApproved {
			oauthErr(w, "authorization_pending")
			return
		}
		p.issue(w, clientID, "")
	case "refresh_token":
		if r.Form.Get("refresh_token") != "refresh-"+clientID {
			oauthErr(w, "invalid_grant")
			return
		}
		p.Refreshes++
		p.issue(w, clientID, "")
	default:
		oauthErr(w, "unsupported_grant_type")
	}
}

// IDToken signs an ID token for clientID with the provider's claims.
func (p *Provider) IDToken(clientID, nonce string) string {
	now := p.Now()
	c := map[string]any{
		"iss": p.URL, "sub": "user-1", "aud": clientID,
		"iat": now.Unix(), "exp": now.Add(p.TTL).Unix(),
	}
	if nonce != "" {
		c["nonce"] = nonce
	}
	for k, v := range p.Claims {
		c[k] = v
	}
	return p.Sign(c)
}

// Sign signs arbitrary claims with the provider key.
func (p *Provider) Sign(claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		panic(err)
	}
	data, _ := json.Marshal(claims)
	obj, err := signer.Sign(data)
	if err != nil {
		panic(err)
	}
	s, err := obj.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return s
}

func (p *Provider) issue(w http.ResponseWriter, clientID, nonce string) {
	writeJSON(w, map[string]any{
		"access_token":  "access-" + randomString(),
		"token_type":    "Bearer",
		"expires_in":    int(p.TTL / time.Second),
		"refresh_token": "refresh-" + clientID,
		"id_token":      p.IDToken(clientID, nonce),
	})
}

func oauthErr(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, code)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func randomString() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
