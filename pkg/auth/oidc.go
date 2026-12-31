package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Auth modes (--auth).
const (
	ModeNone = "none"
	ModeOIDC = "oidc"
)

// Cookie and header names.
const (
	SessionCookie = "booty_session"
	CSRFCookie    = "booty_csrf"
	StateCookie   = "booty_oidc"
	CSRFHeader    = "X-CSRF-Token"
)

// Config configures an Authenticator.
type Config struct {
	// Mode is ModeNone or ModeOIDC.
	Mode string
	// Issuer is the OIDC issuer URL (Dex or any external provider).
	Issuer string
	// ClientID/ClientSecret are the web UI's confidential client.
	ClientID     string
	ClientSecret string
	// CLIClientID is the client bootyctl uses for the device flow
	// (default ClientID). Bearer ID tokens must be issued to one of the two.
	CLIClientID string
	// Scopes requested at login (default openid, profile, email, groups,
	// offline_access for the CLI).
	Scopes []string
	// PublicURL is Booty's external base URL (for the redirect URI and
	// the Secure cookie flag); empty derives it from each request.
	PublicURL string
	// SessionTTL bounds a UI session (default 12h).
	SessionTTL time.Duration
	// SessionKey signs the cookies (LoadOrCreateKey).
	SessionKey []byte
	Mapping    Mapping
	// HTTPClient talks to the issuer (tests, custom CAs).
	HTTPClient *http.Client
}

// DefaultScopes are requested when Config.Scopes is empty.
var DefaultScopes = []string{oidc.ScopeOpenID, "profile", "email", "groups"}

// Authenticator authenticates requests and serves /auth/*.
type Authenticator struct {
	cfg   Config
	codec codec
	Audit *AuditLog
	now   func() time.Time

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	device   string
	// discoveryErr is the discovery failure ClientConfig logged last.
	discoveryErr string
}

// New validates cfg. The issuer is discovered on first use, so Booty
// starts while a bundled Dex is still coming up.
func New(cfg Config, audit *AuditLog) (*Authenticator, error) {
	if audit == nil {
		audit = NewAuditLog("", 0)
	}
	a := &Authenticator{cfg: cfg, Audit: audit, now: time.Now}
	switch cfg.Mode {
	case ModeNone:
		return a, nil
	case ModeOIDC:
	default:
		return nil, fmt.Errorf("unknown auth mode %q (want none or oidc)", cfg.Mode)
	}
	if cfg.Issuer == "" || cfg.ClientID == "" {
		return nil, errors.New("--auth=oidc needs --oidcIssuer and --oidcClientID")
	}
	if u, err := url.Parse(cfg.Issuer); err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("--oidcIssuer %q is not an absolute URL", cfg.Issuer)
	}
	if cfg.PublicURL != "" {
		if u, err := url.Parse(cfg.PublicURL); err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("--authPublicURL %q is not an absolute URL", cfg.PublicURL)
		}
	}
	if len(cfg.SessionKey) < 32 {
		return nil, errors.New("session key must be at least 32 bytes")
	}
	if a.cfg.CLIClientID == "" {
		a.cfg.CLIClientID = cfg.ClientID
	}
	if len(a.cfg.Scopes) == 0 {
		a.cfg.Scopes = DefaultScopes
	}
	if a.cfg.SessionTTL <= 0 {
		a.cfg.SessionTTL = 12 * time.Hour
	}
	if a.cfg.Mapping.GroupsClaim == "" {
		a.cfg.Mapping.GroupsClaim = "groups"
	}
	a.codec = codec{key: cfg.SessionKey}
	return a, nil
}

// Enabled reports whether requests must authenticate.
func (a *Authenticator) Enabled() bool { return a != nil && a.cfg.Mode == ModeOIDC }

// Mode is the configured mode.
func (a *Authenticator) Mode() string {
	if a == nil {
		return ModeNone
	}
	return a.cfg.Mode
}

// Mapping is the effective role mapping.
func (a *Authenticator) Mapping() Mapping { return a.cfg.Mapping }

func (a *Authenticator) ctx(ctx context.Context) context.Context {
	if a.cfg.HTTPClient != nil {
		return oidc.ClientContext(ctx, a.cfg.HTTPClient)
	}
	return ctx
}

// discover returns the provider and verifier, discovering on first
// success.
func (a *Authenticator) discover(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider != nil {
		return a.provider, a.verifier, nil
	}
	dctx, cancel := context.WithTimeout(a.ctx(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(dctx, a.cfg.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("OIDC discovery of %s: %w", a.cfg.Issuer, err)
	}
	var meta struct {
		Device string `json:"device_authorization_endpoint"`
	}
	_ = p.Claims(&meta)
	a.provider, a.device = p, meta.Device
	// The audience is checked in verify (web or CLI client).
	a.verifier = p.Verifier(&oidc.Config{SkipClientIDCheck: true, Now: a.now})
	return a.provider, a.verifier, nil
}

func (a *Authenticator) oauth(p *oidc.Provider, r *http.Request) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     a.cfg.ClientID,
		ClientSecret: a.cfg.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  a.baseURL(r) + "/auth/callback",
		Scopes:       a.cfg.Scopes,
	}
}

func (a *Authenticator) baseURL(r *http.Request) string {
	if a.cfg.PublicURL != "" {
		return strings.TrimRight(a.cfg.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (a *Authenticator) secure(r *http.Request) bool {
	if a.cfg.PublicURL != "" {
		return strings.HasPrefix(a.cfg.PublicURL, "https://")
	}
	return r.TLS != nil
}

type claims struct {
	raw      map[string]any
	Subject  string
	Username string
	Email    string
	Groups   []string
}

func (a *Authenticator) parseClaims(tok *oidc.IDToken) (claims, error) {
	var raw map[string]any
	if err := tok.Claims(&raw); err != nil {
		return claims{}, err
	}
	c := claims{raw: raw, Subject: tok.Subject}
	str := func(k string) string { s, _ := raw[k].(string); return s }
	c.Email = str("email")
	// user:<name> mappings match the first of these claims as the IdP
	// issues it; Booty does not check email_verified. Whoever configures
	// the IdP's users and connectors decides who holds a name, so for the
	// bundled Dex that is admin-only (A9).
	for _, k := range []string{a.cfg.Mapping.UsernameClaim, "email", "preferred_username", "name"} {
		if k != "" && str(k) != "" {
			c.Username = str(k)
			break
		}
	}
	if c.Username == "" {
		c.Username = tok.Subject
	}
	switch g := raw[a.cfg.Mapping.GroupsClaim].(type) {
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok {
				c.Groups = append(c.Groups, s)
			}
		}
	case string:
		c.Groups = []string{g}
	}
	return c, nil
}

// verify checks a raw ID token: signature, issuer, expiry and an audience
// of the web or CLI client.
func (a *Authenticator) verify(ctx context.Context, raw string) (*oidc.IDToken, error) {
	_, v, err := a.discover(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := v.Verify(a.ctx(ctx), raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(tok.Audience, a.cfg.ClientID) && !slices.Contains(tok.Audience, a.cfg.CLIClientID) {
		return nil, fmt.Errorf("token audience %v is not a Booty client", tok.Audience)
	}
	return tok, nil
}

// ErrUnauthenticated means the request carries no valid credentials.
var ErrUnauthenticated = errors.New("authentication required")

// Identify returns the caller of r. With --auth=none every request is
// Anonymous. Without credentials it returns ErrUnauthenticated; a
// malformed or invalid credential returns another error.
func (a *Authenticator) Identify(r *http.Request) (*Identity, error) {
	if !a.Enabled() {
		return Anonymous(), nil
	}
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, raw, ok := strings.Cut(h, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(raw) == "" {
			return nil, errors.New("malformed Authorization header")
		}
		tok, err := a.verify(r.Context(), strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid bearer token: %w", err)
		}
		c, err := a.parseClaims(tok)
		if err != nil {
			return nil, err
		}
		return &Identity{Subject: c.Subject, Username: c.Username, Email: c.Email, Groups: c.Groups, Role: a.cfg.Mapping.RoleFor(c.Username, c.Groups), Method: "bearer"}, nil
	}
	s, err := a.session(r)
	if err != nil {
		return nil, err
	}
	return &Identity{Subject: s.Subject, Username: s.Username, Email: s.Email, Groups: s.Groups, Role: a.cfg.Mapping.RoleFor(s.Username, s.Groups), Method: "session"}, nil
}

func (a *Authenticator) session(r *http.Request) (*session, error) {
	ck, err := r.Cookie(SessionCookie)
	if err != nil {
		return nil, ErrUnauthenticated
	}
	var s session
	if err := a.codec.decode(SessionCookie, ck.Value, &s); err != nil || expired(s.Expires, a.now()) {
		return nil, ErrUnauthenticated
	}
	return &s, nil
}

// CheckCSRF verifies the X-CSRF-Token header (on a WebSocket upgrade: the
// booty.csrf.<token> subprotocol) of a cookie-authenticated request
// against the session's token. Bearer and --auth=none requests
// pass: browsers never attach either cross-site.
func (a *Authenticator) CheckCSRF(r *http.Request, id *Identity) bool {
	if id == nil || id.Method != "session" {
		return true
	}
	s, err := a.session(r)
	if err != nil {
		return false
	}
	got := r.Header.Get(CSRFHeader)
	if got == "" && IsWebSocketUpgrade(r) {
		got = csrfFromSubprotocol(r)
	}
	return constantEq(got, s.CSRF)
}

func (a *Authenticator) setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int, httpOnly bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: httpOnly,
		Secure:   a.secure(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// safeReturn keeps post-login redirects on this server.
func safeReturn(s string) string {
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") || strings.ContainsAny(s, "\r\n") {
		return "/ui/"
	}
	return s
}

// HandleLogin starts the authorization code flow (PKCE, state, nonce).
func (a *Authenticator) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled() {
		http.Redirect(w, r, safeReturn(r.URL.Query().Get("return")), http.StatusFound)
		return
	}
	p, _, err := a.discover(r.Context())
	if err != nil {
		slog.Error("OIDC login", "error", err)
		http.Error(w, "identity provider unavailable", http.StatusBadGateway)
		return
	}
	st := loginState{State: randomToken(24), Nonce: randomToken(24), Verifier: oauth2.GenerateVerifier(), Return: safeReturn(r.URL.Query().Get("return")), Expires: a.now().Add(10 * time.Minute).Unix()}
	v, err := a.codec.encode(StateCookie, st)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	a.setCookie(w, r, StateCookie, v, 600, true)
	u := a.oauth(p, r).AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier))
	http.Redirect(w, r, u, http.StatusFound)
}

// HandleCallback completes the login and sets the session cookie.
func (a *Authenticator) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled() {
		http.Redirect(w, r, "/ui/", http.StatusFound)
		return
	}
	ck, err := r.Cookie(StateCookie)
	var st loginState
	if err != nil || a.codec.decode(StateCookie, ck.Value, &st) != nil || expired(st.Expires, a.now()) {
		http.Error(w, "login expired; start again at /auth/login", http.StatusBadRequest)
		return
	}
	a.setCookie(w, r, StateCookie, "", -1, true)
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(w, "login failed: "+e, http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 {
		http.Error(w, "login state mismatch", http.StatusBadRequest)
		return
	}
	p, _, err := a.discover(r.Context())
	if err != nil {
		http.Error(w, "identity provider unavailable", http.StatusBadGateway)
		return
	}
	tok, err := a.oauth(p, r).Exchange(a.ctx(r.Context()), q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		slog.Warn("OIDC code exchange failed", "error", err)
		http.Error(w, "login failed", http.StatusUnauthorized)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := a.verify(r.Context(), raw)
	if err != nil || idt.Nonce != st.Nonce {
		slog.Warn("OIDC ID token rejected", "error", err)
		http.Error(w, "login failed", http.StatusUnauthorized)
		return
	}
	c, err := a.parseClaims(idt)
	if err != nil {
		http.Error(w, "login failed", http.StatusUnauthorized)
		return
	}
	exp := a.now().Add(a.cfg.SessionTTL)
	s := session{Subject: c.Subject, Username: c.Username, Email: c.Email, Groups: c.Groups, CSRF: randomToken(24), Expires: exp.Unix()}
	v, err := a.codec.encode(SessionCookie, s)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(v) > 3800 {
		slog.Warn("Session cookie is large; the identity provider returns many groups", "bytes", len(v))
	}
	maxAge := int(a.cfg.SessionTTL / time.Second)
	a.setCookie(w, r, SessionCookie, v, maxAge, true)
	a.setCookie(w, r, CSRFCookie, s.CSRF, maxAge, false)
	role := a.cfg.Mapping.RoleFor(c.Username, c.Groups)
	slog.Info("Login", "user", c.Username, "role", role.String(), "groups", c.Groups)
	http.Redirect(w, r, st.Return, http.StatusFound)
}

// HandleLogout clears the session cookies (POST). The route is public, so
// the middleware checks no CSRF token: a stale session must still be able
// to log out. A cross-site form POST carries no session (SameSite=Lax) but
// would still clear the cookies, so a foreign Origin gets 403. Logging out
// of Booty does not end the IdP's own session.
func (a *Authenticator) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if !a.SameOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-origin logout refused")
		return
	}
	a.setCookie(w, r, SessionCookie, "", -1, true)
	a.setCookie(w, r, CSRFCookie, "", -1, false)
	w.WriteHeader(http.StatusNoContent)
}

// Me describes the caller for the UI and `bootyctl whoami`.
type Me struct {
	Mode          string    `json:"mode"`
	Authenticated bool      `json:"authenticated"`
	Identity      *Identity `json:"identity,omitempty"`
	CSRFToken     string    `json:"csrfToken,omitempty"`
}

// Describe answers GET /auth/me.
func (a *Authenticator) Describe(r *http.Request) Me {
	me := Me{Mode: a.Mode()}
	id, err := a.Identify(r)
	if err != nil {
		return me
	}
	me.Authenticated, me.Identity = true, id
	if id.Method == "session" {
		if s, err := a.session(r); err == nil {
			me.CSRFToken = s.CSRF
		}
	}
	return me
}

// ClientConfig is what bootyctl needs for the device flow (GET
// /auth/config, public).
type ClientConfig struct {
	Mode     string   `json:"mode"`
	Issuer   string   `json:"issuer,omitempty"`
	ClientID string   `json:"clientID,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	// DeviceAuthorizationEndpoint is from discovery; empty when the
	// issuer does not support the device flow or is unreachable.
	DeviceAuthorizationEndpoint string `json:"deviceAuthorizationEndpoint,omitempty"`
}

// ClientConfig answers GET /auth/config.
func (a *Authenticator) ClientConfig(ctx context.Context) ClientConfig {
	cc := ClientConfig{Mode: a.Mode()}
	if !a.Enabled() {
		return cc
	}
	cc.Issuer, cc.ClientID = a.cfg.Issuer, a.cfg.CLIClientID
	cc.Scopes = append(slices.Clone(a.cfg.Scopes), oidc.ScopeOfflineAccess)
	_, _, err := a.discover(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		cc.DeviceAuthorizationEndpoint = a.device
		return cc
	}
	// Without this line a wrong CA (see --oidcCAFile) only shows as a
	// missing device endpoint. The route is public and clients poll it,
	// so a failure is logged again only when it differs from the last one
	// logged.
	if msg := err.Error(); msg != a.discoveryErr {
		a.discoveryErr = msg
		slog.Warn("OIDC discovery failed; /auth/config has no device endpoint", "error", err)
	}
	return cc
}
