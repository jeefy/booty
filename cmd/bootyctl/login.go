package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// cachedToken is one server's login in the token cache.
type cachedToken struct {
	IDToken      string    `json:"idToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	Expiry       time.Time `json:"expiry"`
	ClientID     string    `json:"clientID"`
	TokenURL     string    `json:"tokenURL"`
}

// tokenCachePath is $BOOTY_TOKEN_CACHE or <user config dir>/booty/tokens.json.
func tokenCachePath() (string, error) {
	if p := strings.TrimSpace(os.Getenv("BOOTY_TOKEN_CACHE")); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "booty", "tokens.json"), nil
}

var tokenCacheMu sync.Mutex

func loadTokens() (map[string]cachedToken, error) {
	p, err := tokenCachePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]cachedToken{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]cachedToken{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("token cache %s: %w", p, err)
	}
	return m, nil
}

// saveTokens writes the cache 0600 (directory 0700) atomically.
func saveTokens(m map[string]cachedToken) error {
	p, err := tokenCachePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tokens-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func updateToken(server string, fn func(map[string]cachedToken)) error {
	tokenCacheMu.Lock()
	defer tokenCacheMu.Unlock()
	m, err := loadTokens()
	if err != nil {
		return err
	}
	fn(m)
	return saveTokens(m)
}

// jwtExpiry reads exp from an ID token without verifying it (the server
// verifies); it only schedules the refresh.
func jwtExpiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(data, &c) != nil || c.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0)
}

// refreshMargin refreshes tokens this long before they expire.
const refreshMargin = time.Minute

// bearerFor returns the ID token for server: $BOOTY_TOKEN, else the
// cached login, refreshed when it is about to expire. "" means not
// logged in.
func bearerFor(ctx context.Context, server string) (string, error) {
	if t := strings.TrimSpace(os.Getenv("BOOTY_TOKEN")); t != "" {
		return t, nil
	}
	tokenCacheMu.Lock()
	m, err := loadTokens()
	tokenCacheMu.Unlock()
	if err != nil {
		return "", err
	}
	ct, ok := m[server]
	if !ok {
		return "", nil
	}
	if time.Until(ct.Expiry) > refreshMargin || ct.RefreshToken == "" {
		return ct.IDToken, nil
	}
	cfg := oauth2.Config{ClientID: ct.ClientID, Endpoint: oauth2.Endpoint{TokenURL: ct.TokenURL, AuthStyle: oauth2.AuthStyleInParams}}
	tok, err := cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: ct.RefreshToken, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		return "", fmt.Errorf("refreshing login for %s (run `bootyctl login`): %w", server, err)
	}
	id, _ := tok.Extra("id_token").(string)
	if id == "" {
		return "", fmt.Errorf("refresh for %s returned no ID token; run `bootyctl login`", server)
	}
	ct.IDToken, ct.Expiry = id, jwtExpiry(id)
	if tok.RefreshToken != "" {
		ct.RefreshToken = tok.RefreshToken
	}
	return id, updateToken(server, func(m map[string]cachedToken) { m[server] = ct })
}

// bearerTransport adds the login of server to every request.
type bearerTransport struct {
	server string
	base   http.RoundTripper
}

func (t *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := bearerFor(r.Context(), t.server)
	if err != nil {
		return nil, err
	}
	if tok != "" && r.Header.Get("Authorization") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return t.base.RoundTrip(r)
}

type authClientConfig struct {
	Mode                        string   `json:"mode"`
	Issuer                      string   `json:"issuer"`
	ClientID                    string   `json:"clientID"`
	Scopes                      []string `json:"scopes"`
	DeviceAuthorizationEndpoint string   `json:"deviceAuthorizationEndpoint"`
}

type authMe struct {
	Mode          string `json:"mode"`
	Authenticated bool   `json:"authenticated"`
	Identity      *struct {
		Username string   `json:"username"`
		Email    string   `json:"email"`
		Groups   []string `json:"groups"`
		Role     string   `json:"role"`
		Method   string   `json:"method"`
	} `json:"identity"`
}

func (c *apiClient) getJSON(ctx context.Context, path string, out any) error {
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, out)
	return err
}

func discoverTokenURL(ctx context.Context, hc *http.Client, issuer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var d struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&d); err != nil || d.TokenEndpoint == "" {
		return "", fmt.Errorf("OIDC discovery of %s: no token_endpoint", issuer)
	}
	return d.TokenEndpoint, nil
}

func newLoginCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "login",
		Short: "Log in to Booty with the OIDC device flow (token cached 0600 in the user config dir)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			c := opts.client()
			var cc authClientConfig
			if err := c.getJSON(ctx, "/auth/config", &cc); err != nil {
				return err
			}
			if cc.Mode != "oidc" {
				_, _ = fmt.Fprintf(out, "%s has authentication disabled (--auth=%s); no login needed.\n", c.baseURL, cc.Mode)
				return nil
			}
			if cc.DeviceAuthorizationEndpoint == "" {
				return fmt.Errorf("the identity provider %s does not offer the device flow (or Booty cannot reach it)", cc.Issuer)
			}
			plain := &http.Client{Timeout: 30 * time.Second}
			octx := context.WithValue(ctx, oauth2.HTTPClient, plain)
			tokenURL, err := discoverTokenURL(octx, plain, cc.Issuer)
			if err != nil {
				return err
			}
			cfg := oauth2.Config{ClientID: cc.ClientID, Scopes: cc.Scopes, Endpoint: oauth2.Endpoint{DeviceAuthURL: cc.DeviceAuthorizationEndpoint, TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInParams}}
			da, err := cfg.DeviceAuth(octx)
			if err != nil {
				return fmt.Errorf("device authorization: %w", err)
			}
			if da.VerificationURIComplete != "" {
				_, _ = fmt.Fprintf(out, "Open %s\n(or %s and enter code %s)\n", da.VerificationURIComplete, da.VerificationURI, da.UserCode)
			} else {
				_, _ = fmt.Fprintf(out, "Open %s and enter code %s\n", da.VerificationURI, da.UserCode)
			}
			tok, err := cfg.DeviceAccessToken(octx, da)
			if err != nil {
				return fmt.Errorf("login: %w", err)
			}
			id, _ := tok.Extra("id_token").(string)
			if id == "" {
				return errors.New("the identity provider returned no ID token (is the openid scope allowed?)")
			}
			ct := cachedToken{IDToken: id, RefreshToken: tok.RefreshToken, Expiry: jwtExpiry(id), ClientID: cc.ClientID, TokenURL: tokenURL}
			if err := updateToken(c.baseURL, func(m map[string]cachedToken) { m[c.baseURL] = ct }); err != nil {
				return err
			}
			return printWhoami(ctx, c, out)
		},
	}
}

func newLogoutCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Forget the cached login for --server",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			if err := updateToken(c.baseURL, func(m map[string]cachedToken) { delete(m, c.baseURL) }); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Logged out of %s\n", c.baseURL)
			return nil
		},
	}
}

func newWhoamiCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show who Booty thinks you are and your role",
		RunE: func(cmd *cobra.Command, args []string) error {
			return printWhoami(cmd.Context(), opts.client(), cmd.OutOrStdout())
		},
	}
}

func printWhoami(ctx context.Context, c *apiClient, out io.Writer) error {
	var me authMe
	if err := c.getJSON(ctx, "/auth/me", &me); err != nil {
		return err
	}
	switch {
	case me.Mode != "oidc":
		_, _ = fmt.Fprintf(out, "Server:  %s\nAuth:    disabled (--auth=%s): every caller is admin\n", c.baseURL, me.Mode)
	case !me.Authenticated || me.Identity == nil:
		_, _ = fmt.Fprintf(out, "Server:  %s\nNot logged in; run `bootyctl login`\n", c.baseURL)
	default:
		_, _ = fmt.Fprintf(out, "Server:  %s\nUser:    %s\nRole:    %s\nGroups:  %s\n", c.baseURL, me.Identity.Username, me.Identity.Role, strings.Join(me.Identity.Groups, ", "))
	}
	return nil
}
