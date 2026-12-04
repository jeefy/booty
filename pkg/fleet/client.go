// Package fleet is Booty's client for Flight Control (flightctl). Booty
// authenticates as a service identity with the OAuth2 client_credentials
// grant and verifies the API with the chart's CA bundle.
package fleet

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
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

func pool(pem []byte) (*x509.CertPool, error) {
	if len(pem) == 0 {
		return nil, nil
	}
	p, _ := x509.SystemCertPool()
	if p == nil {
		p = x509.NewCertPool()
	}
	if !p.AppendCertsFromPEM(pem) {
		return nil, errors.New("no certificates in CA PEM")
	}
	return p, nil
}

func httpClient(caPEM []byte, timeout time.Duration) (*http.Client, error) {
	p, err := pool(caPEM)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: p, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	if cfg.APIURL == "" || cfg.Issuer == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("fleet client needs the API URL, issuer and client credentials")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	api, err := httpClient(cfg.CAPEM, cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("flightctl CA: %w", err)
	}
	idp, err := httpClient(cfg.IssuerCAPEM, cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("issuer CA: %w", err)
	}
	return &Client{cfg: cfg, api: api, idp: idp}, nil
}

func (c *Client) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok != "" && time.Now().Before(c.tokExp) {
		return c.tok, nil
	}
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
	// the SSE stream poll every few seconds).
	if !tok.Expiry.IsZero() {
		c.tok, c.tokExp = out, tok.Expiry.Add(-time.Minute)
	}
	return out, nil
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
// defaults to application/json) and decodes a 2xx answer into dst.
func (c *Client) Do(ctx context.Context, method, path, contentType string, body, dst any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.APIURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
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
