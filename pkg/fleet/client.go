// Package fleet is Booty's client for Flight Control (flightctl). Booty
// authenticates as a service identity with the OAuth2 client_credentials
// grant and verifies the API with the chart's CA bundle.
package fleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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
	if id, ok := tok.Extra("id_token").(string); ok && id != "" {
		return id, nil
	}
	return tok.AccessToken, nil
}

// Get decodes GET <APIURL><path> into dst.
func (c *Client) Get(ctx context.Context, path string, dst any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.cfg.APIURL, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	resp, err := c.api.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, dst)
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
