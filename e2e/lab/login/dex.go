package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
)

var formActionRe = regexp.MustCompile(`<form[^>]*\saction="([^"]*)"`)

// Discovery is the part of Dex's discovery document the lab checks.
type Discovery struct {
	Issuer                      string `json:"issuer"`
	TokenEndpoint               string `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
}

// Discover fetches issuer's discovery document and checks that it names
// issuer and serves its token and device endpoints under it.
func Discover(ctx context.Context, hc *http.Client, issuer string) (Discovery, error) {
	body, status, err := get(ctx, hc, issuer+"/.well-known/openid-configuration")
	if err != nil {
		return Discovery{}, err
	}
	if status != http.StatusOK {
		return Discovery{}, fmt.Errorf("discovery of %s: HTTP %d", issuer, status)
	}
	var d Discovery
	if err := json.Unmarshal(body, &d); err != nil {
		return Discovery{}, fmt.Errorf("discovery of %s: %w", issuer, err)
	}
	if d.Issuer != issuer {
		return Discovery{}, fmt.Errorf("discovery of %s names issuer %q", issuer, d.Issuer)
	}
	for _, ep := range []string{d.TokenEndpoint, d.DeviceAuthorizationEndpoint} {
		if !strings.HasPrefix(ep, issuer+"/") {
			return Discovery{}, fmt.Errorf("discovery of %s: endpoint %q is not under the issuer", issuer, ep)
		}
	}
	return d, nil
}

func get(ctx context.Context, hc *http.Client, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	return body, res.StatusCode, err
}

// DexAccepts signs in to Dex's password connector the way a browser
// does, for client clientID with redirectURI. It returns true when Dex
// redirects back with a code and false when Dex shows its login error.
// Its errors never contain the password or the code.
func DexAccepts(ctx context.Context, hc *http.Client, issuer, clientID, redirectURI, email, password string) (bool, error) {
	iss, err := url.Parse(issuer)
	if err != nil {
		return false, err
	}
	redirect, err := url.Parse(redirectURI)
	if err != nil {
		return false, err
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return false, err
	}
	client := *hc
	client.Jar = jar
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Host != iss.Host {
			return http.ErrUseLastResponse
		}
		if len(via) >= 10 {
			return errors.New("dex redirected 10 times")
		}
		return nil
	}

	q := url.Values{
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {"openid email"},
		"state":         {"labprobe"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/auth?"+q.Encode(), nil)
	if err != nil {
		return false, err
	}
	res, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("dex login page: %w", err)
	}
	page, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	_ = res.Body.Close()
	if err != nil {
		return false, fmt.Errorf("dex login page: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("dex login page: HTTP %d", res.StatusCode)
	}
	m := formActionRe.FindSubmatch(page)
	if m == nil || !strings.Contains(string(page), `id="login"`) || !strings.Contains(string(page), `id="password"`) {
		return false, errors.New("dex login page has no password form")
	}
	action, err := res.Request.URL.Parse(html.UnescapeString(string(m[1])))
	if err != nil {
		return false, fmt.Errorf("dex login form action: %w", err)
	}
	if action.Host != iss.Host {
		return false, fmt.Errorf("dex login form posts to %s, not %s", action.Host, iss.Host)
	}

	form := url.Values{"login": {email}, "password": {password}}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, action.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err = client.Do(req)
	if err != nil {
		return false, fmt.Errorf("dex login post: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	_ = res.Body.Close()
	if err != nil {
		return false, fmt.Errorf("dex login post: %w", err)
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		loc, err := res.Request.URL.Parse(res.Header.Get("Location"))
		if err != nil || loc.Scheme != redirect.Scheme || loc.Host != redirect.Host || loc.Path != redirect.Path {
			return false, fmt.Errorf("dex login redirected away from the client (HTTP %d)", res.StatusCode)
		}
		if e := loc.Query().Get("error"); e != "" {
			return false, fmt.Errorf("dex login returned error %q", e)
		}
		if loc.Query().Get("code") == "" {
			return false, errors.New("dex login returned no code")
		}
		return true, nil
	}
	if strings.Contains(string(body), `id="login-error"`) {
		return false, nil
	}
	return false, fmt.Errorf("dex login post: HTTP %d without a redirect or a login error", res.StatusCode)
}
