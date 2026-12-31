// Package auth implements Booty's login: OIDC for the web UI (session
// cookie) and the API (bearer ID tokens for bootyctl), roles mapped from
// token claims, CSRF protection for cookie-authenticated mutations and an
// audit log of mutations.
package auth

import (
	"fmt"
	"slices"
	"strings"
)

// Role is what an identity may do. Roles are ordered: each includes the
// ones below it.
type Role int

const (
	// RoleNone may only reach public (machine) endpoints.
	RoleNone Role = iota
	// RoleViewer reads what the API serves, except the admin-only routes,
	// the remote console, the role lists in GET /config and, in the
	// platform state, the values of the Dex connector's config and the
	// email and password hash of Dex's static user.
	RoleViewer
	// RoleOperator changes hosts, platform config, addons and ZFS, and
	// opens the remote console.
	RoleOperator
	// RoleAdmin also reads the cluster kubeconfig, the audit log, the auth
	// settings, the role lists in GET /config and, in the platform state,
	// the values of the Dex connector's config and the email and password
	// hash of Dex's static user. Only an admin sets Dex's static user,
	// connector and secrets (A9) and ZFS csiQuiesce hooks.
	RoleAdmin
)

// Public is the requirement of endpoints that never ask for a login
// (booting machines, agents, static UI files).
const Public = RoleNone

// Optional is the requirement of endpoints that both machines (no
// credentials) and users call: credentials are verified when present,
// FromContext is nil without them, and the handler decides. Mutations
// are audited either way.
const Optional Role = -1

func (r Role) String() string {
	switch r {
	case RoleViewer:
		return "viewer"
	case RoleOperator:
		return "operator"
	case RoleAdmin:
		return "admin"
	}
	return "none"
}

// ParseRole parses viewer/operator/admin; "" and "none" are RoleNone.
func ParseRole(s string) (Role, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none":
		return RoleNone, nil
	case "viewer":
		return RoleViewer, nil
	case "operator":
		return RoleOperator, nil
	case "admin":
		return RoleAdmin, nil
	}
	return RoleNone, fmt.Errorf("unknown role %q (want viewer, operator, admin or none)", s)
}

// MarshalText renders the role name in JSON.
func (r Role) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

// UnmarshalText parses a role name.
func (r *Role) UnmarshalText(b []byte) error {
	v, err := ParseRole(string(b))
	*r = v
	return err
}

// Mapping turns token claims into a role. Each list holds group names
// (from GroupsClaim) or "user:<name>" entries matched against the
// username claim; "*" matches every authenticated user. The highest
// matching role wins; nothing matching gives Default.
type Mapping struct {
	Admin    []string `json:"admin"`
	Operator []string `json:"operator"`
	Viewer   []string `json:"viewer"`
	Default  Role     `json:"default"`
	// GroupsClaim is the claim holding the group list (default "groups").
	GroupsClaim string `json:"groupsClaim"`
	// UsernameClaim names the user in the audit log and requested-by
	// (default "email", falling back to preferred_username, name, sub).
	UsernameClaim string `json:"usernameClaim"`
}

// RoleFor returns the role of a user with these groups.
func (m Mapping) RoleFor(username string, groups []string) Role {
	match := func(list []string) bool {
		for _, e := range list {
			e = strings.TrimSpace(e)
			switch {
			case e == "*":
				return true
			case strings.HasPrefix(e, "user:"):
				if username != "" && strings.EqualFold(strings.TrimPrefix(e, "user:"), username) {
					return true
				}
			case e != "" && slices.Contains(groups, e):
				return true
			}
		}
		return false
	}
	switch {
	case match(m.Admin):
		return RoleAdmin
	case match(m.Operator):
		return RoleOperator
	case match(m.Viewer):
		return RoleViewer
	}
	return m.Default
}

// Identity is the caller of one request.
type Identity struct {
	Subject  string   `json:"subject,omitempty"`
	Username string   `json:"username"`
	Email    string   `json:"email,omitempty"`
	Groups   []string `json:"groups,omitempty"`
	Role     Role     `json:"role"`
	// Method is how the request authenticated: session, bearer or none
	// (--auth=none, or a public endpoint without credentials).
	Method string `json:"method"`
}

// Anonymous is the identity of every request with --auth=none: it may do
// everything, as before login existed.
func Anonymous() *Identity {
	return &Identity{Username: "anonymous", Role: RoleAdmin, Method: "none"}
}
