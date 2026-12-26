package fleetlab

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
)

// BearerToken returns the ID token bootyctl cached for server
// (cmd/bootyctl/login.go cachedToken, keyed by server URL) when it is
// valid for at least margin after now. Errors never echo the cache.
func BearerToken(cache []byte, server string, now time.Time, margin time.Duration) (string, error) {
	var m map[string]struct {
		IDToken string    `json:"idToken"`
		Expiry  time.Time `json:"expiry"`
	}
	if err := json.Unmarshal(cache, &m); err != nil {
		return "", errors.New("the bootyctl token cache is not JSON")
	}
	t, ok := m[server]
	switch {
	case !ok || t.IDToken == "":
		return "", fmt.Errorf("the bootyctl token cache has no token for %s", server)
	case !t.Expiry.After(now.Add(margin)):
		return "", fmt.Errorf("the cached token for %s expires at %s", server, t.Expiry.UTC().Format(time.RFC3339))
	}
	return t.IDToken, nil
}

// CheckMe checks GET /auth/me (pkg/auth.Me) for a bearer-token caller
// under OIDC with role want, and returns the identity.
func CheckMe(raw []byte, want auth.Role) (auth.Identity, error) {
	var me auth.Me
	if err := json.Unmarshal(raw, &me); err != nil {
		return auth.Identity{}, fmt.Errorf("/auth/me: %w", err)
	}
	switch {
	case me.Mode != auth.ModeOIDC:
		return auth.Identity{}, fmt.Errorf("auth mode %q, want %s", me.Mode, auth.ModeOIDC)
	case !me.Authenticated || me.Identity == nil:
		return auth.Identity{}, errors.New("the token did not authenticate")
	case me.Identity.Method != "bearer":
		return auth.Identity{}, fmt.Errorf("authenticated by %q, want bearer", me.Identity.Method)
	case me.Identity.Role != want:
		return auth.Identity{}, fmt.Errorf("%s has role %s, want %s", me.Identity.Username, me.Identity.Role, want)
	}
	return *me.Identity, nil
}

// Status is GET /api/fleet/status (pkg/server/fleet.go fleetStatus).
type Status struct {
	Enabled  bool   `json:"enabled"`
	APIURL   string `json:"apiURL"`
	AgentURL string `json:"agentURL"`
	Domain   string `json:"domain"`
	Version  string `json:"version"`
	Devices  *int   `json:"devices"`
	Error    string `json:"error"`
}

// CheckStatus checks that Flight Control is enabled at domain and that
// Booty reached it: a version, a device count and no error.
func CheckStatus(raw []byte, domain string) (Status, error) {
	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, fmt.Errorf("/api/fleet/status: %w", err)
	}
	var errs []error
	if !s.Enabled {
		errs = append(errs, errors.New("the Flight Control addon is not enabled"))
	}
	if s.Domain != domain || s.APIURL != "https://api."+domain || s.AgentURL != "https://agent-api."+domain {
		errs = append(errs, fmt.Errorf("domain %q api %q agent %q, want %s, https://api.%s, https://agent-api.%s",
			s.Domain, s.APIURL, s.AgentURL, domain, domain, domain))
	}
	if s.Error != "" {
		errs = append(errs, fmt.Errorf("flightctl is unreachable from Booty: %s", s.Error))
	}
	if s.Version == "" || s.Devices == nil {
		errs = append(errs, errors.New("no flightctl version or device count"))
	}
	return s, errors.Join(errs...)
}

// ParseAudit decodes GET /auth/audit.
func ParseAudit(raw []byte) ([]auth.AuditEntry, error) {
	var res struct {
		Entries []auth.AuditEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	return res.Entries, nil
}

// ConsoleStart finds the audit entry of a console session user opened on
// route with reason (pkg/server/fleet_console.go: console.start, 101, ok).
func ConsoleStart(es []auth.AuditEntry, user, route, reason string) (auth.AuditEntry, bool) {
	for _, e := range es {
		if e.Event == "console.start" && e.Status == http.StatusSwitchingProtocols && e.Result == "ok" &&
			e.User == user && e.Route == route && e.Reason == reason {
			return e, true
		}
	}
	return auth.AuditEntry{}, false
}

// CrossOriginDenied finds the audit entry of a refused WebSocket upgrade
// by user on route (pkg/auth/middleware.go: GET, 403, denied).
func CrossOriginDenied(es []auth.AuditEntry, user, route string) (auth.AuditEntry, bool) {
	for _, e := range es {
		if e.Method == http.MethodGet && e.Status == http.StatusForbidden && e.Result == "denied" &&
			e.User == user && e.Route == route {
			return e, true
		}
	}
	return auth.AuditEntry{}, false
}

// ConsoleRoute is the console path of device.
func ConsoleRoute(device string) string {
	return "/api/fleet/devices/" + url.PathEscape(device) + "/console"
}

// ConsoleUpgrade builds the WebSocket upgrade `bootyctl fleet console
// --notty` sends (cmd/bootyctl/fleet_console.go), with token as bearer and
// origin as the Origin header, so a test can send it with a plain HTTP
// client and read the refusal.
func ConsoleUpgrade(ctx context.Context, base, device, reason, token, origin string) (*http.Request, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + ConsoleRoute(device))
	if err != nil {
		return nil, err
	}
	u.RawQuery = url.Values{"reason": {reason}, "tty": {"false"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key))
	req.Header.Set("Sec-WebSocket-Protocol", fleet.ConsoleProtocol)
	req.Header.Set("Origin", origin)
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}
