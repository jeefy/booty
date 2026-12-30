// Package fleet is Booty's client for Flight Control (flightctl). Booty
// authenticates as a service identity with the OAuth2 client_credentials
// grant and verifies the API with the chart's CA bundle.
package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jeefy/booty/pkg/tlsutil"
	"golang.org/x/oauth2/clientcredentials"
)

// Config locates the API and the credentials.
type Config struct {
	APIURL       string
	CAPEM        []byte
	Issuer       string
	ClientID     string
	ClientSecret string
	// IssuerCAPEM verifies the issuer (empty: system roots).
	IssuerCAPEM []byte
	Timeout     time.Duration
}

// Client talks to the flightctl user API.
type Client struct {
	cfg Config
	api *http.Client
	idp *http.Client

	mu     sync.Mutex
	tok    string
	tokExp time.Time
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	if cfg.APIURL == "" || cfg.Issuer == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("fleet client needs the API URL, issuer and client credentials")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	api, err := tlsutil.HTTPClient(cfg.CAPEM, cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("flightctl CA: %w", err)
	}
	idp, err := tlsutil.HTTPClient(cfg.IssuerCAPEM, cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("issuer CA: %w", err)
	}
	return &Client{cfg: cfg, api: api, idp: idp}, nil
}

// token returns a service token, and whether it came from the cache.
func (c *Client) token(ctx context.Context) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok != "" && time.Now().Before(c.tokExp) {
		return c.tok, true, nil
	}
	tok, err := c.mintLocked(ctx)
	return tok, false, err
}

// renew replaces old, which flightctl refused, with a new token. Another
// caller may have renewed it already; then that token is used. When the
// issuer fails, old stays cached.
func (c *Client) renew(ctx context.Context, old string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok != "" && c.tok != old && time.Now().Before(c.tokExp) {
		return c.tok, nil
	}
	return c.mintLocked(ctx)
}

// mintLocked fetches a new token and caches it; c.mu is held.
func (c *Client) mintLocked(ctx context.Context) (string, error) {
	ctx = oidc.ClientContext(ctx, c.idp)
	p, err := oidc.NewProvider(ctx, c.cfg.Issuer)
	if err != nil {
		return "", fmt.Errorf("discovering %s: %w", c.cfg.Issuer, err)
	}
	cc := clientcredentials.Config{
		ClientID: c.cfg.ClientID, ClientSecret: c.cfg.ClientSecret,
		TokenURL: p.Endpoint().TokenURL, Scopes: []string{oidc.ScopeOpenID, "profile", "groups"},
	}
	tok, err := cc.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("client_credentials token: %w", err)
	}
	// flightctl verifies an ID token (audience = its client ID).
	out := tok.AccessToken
	if id, ok := tok.Extra("id_token").(string); ok && id != "" {
		out = id
	}
	// Reuse the token until a minute before it expires (callers such as
	// the SSE stream poll every few seconds). A token without an expiry
	// is not cached, and the token it replaces is dropped.
	c.tok, c.tokExp = "", time.Time{}
	if !tok.Expiry.IsZero() {
		c.tok, c.tokExp = out, tok.Expiry.Add(-time.Minute)
	}
	return out, nil
}

// forget drops tok from the cache after flightctl refused it (401 or
// 403). Roles come from the token's groups, so a role the issuer grants
// after the token was minted (F16) needs a new token.
func (c *Client) forget(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == tok {
		c.tok = ""
	}
}

// refused is true for the statuses after which a new token may help.
func refused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// APIError is a non-2xx answer from flightctl.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// Do sends method <APIURL><path> with an optional JSON body (contentType
// defaults to application/json) and decodes a 2xx answer into dst. A
// cached token that gets 401 or 403 is replaced and the request is sent
// once more with the new token; no other answer drops the token. If the
// issuer cannot mint a new token, the old one stays cached and Do returns
// the 401 or 403 with the issuer's error attached. A new token that gets
// 401 or 403 stays cached: it carries the issuer's current groups, so
// another token would be refused too, and it still serves the calls its
// role allows. If Flight Control refuses every token with 401 (it no
// longer trusts the issuer), each call mints a new one; the install is
// broken then anyway.
func (c *Client) Do(ctx context.Context, method, path, contentType string, body, dst any) error {
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		raw = b
	}
	tok, cached, err := c.token(ctx)
	if err != nil {
		return err
	}
	err = c.send(ctx, tok, method, path, contentType, raw, dst)
	var ae *APIError
	if !cached || !errors.As(err, &ae) || !refused(ae.Status) {
		return err
	}
	tok, mintErr := c.renew(ctx, tok)
	if mintErr != nil {
		return fmt.Errorf("%w (fetching a new token failed: %v)", ae, mintErr)
	}
	return c.send(ctx, tok, method, path, contentType, raw, dst)
}

// send makes one request of Do with tok.
func (c *Client) send(ctx context.Context, tok, method, path, contentType string, raw []byte, dst any) error {
	var rd io.Reader
	if raw != nil {
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.APIURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if raw != nil {
		if contentType == "" {
			contentType = "application/json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.api.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(b))
		var st struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &st) == nil && st.Message != "" {
			msg = st.Message
		}
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: msg}
	}
	if dst == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, dst)
}

// Get decodes GET <APIURL><path> into dst.
func (c *Client) Get(ctx context.Context, path string, dst any) error {
	return c.Do(ctx, http.MethodGet, path, "", nil, dst)
}

// Version returns the flightctl server version (GET /api/version).
func (c *Client) Version(ctx context.Context) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	if err := c.Get(ctx, "/api/version", &v); err != nil {
		return "", err
	}
	return v.Version, nil
}

// DeviceCount returns the number of enrolled devices.
func (c *Client) DeviceCount(ctx context.Context) (int, error) {
	var l struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := c.Get(ctx, "/api/v1/devices?limit=1000", &l); err != nil {
		return 0, err
	}
	return len(l.Items), nil
}
