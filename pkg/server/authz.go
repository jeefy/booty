package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/auth"
)

// machinePaths are reached by booting hosts, node scripts, in-cluster
// jobs and bootyctl join, which carry no user credentials. Each entry is
// documented in docs/auth.md ("Machine endpoints"); keep the two in sync.
var machinePaths = map[string]bool{
	"/":                      true, // redirect to /ui/
	"/healthz":               true, // probes
	"/ignition.json":         true, // booting hosts
	"/ignition/user.json":    true, // booting hosts (merge child)
	"/ignition/builtin.json": true, // booting hosts (merge child)
	"/booty.ipxe":            true, // iPXE chainload
	"/update-check":          true, // node update timer
	"/version.txt":           true, // node/operator scripts
	"/version.json":          true,
	"/booted":                true, // install-complete callback
	"/health":                true, // node health report
	"/cluster/ready":         true, // control-plane ready callback
	"/fleet/enroll":          true, // bootyctl join (enrollment token)
	"/fleet/k0s":             true, // bootyctl join k0s download
	"/fleet/join.sh":         true, // curl | sh join helper
	"/alerts/notify":         true, // pr-gate/deploy-watchdog/autopilot jobs
	"/monitor/apps":          true, // deploy-watchdog (list only; history needs a viewer or the notify token)
	"/auth/login":            true,
	"/auth/callback":         true,
	"/auth/logout":           true,
	"/auth/me":               true,
	"/auth/config":           true,
}

var machinePrefixes = []string{
	"/data/",           // kernels, initrds, sysexts
	"/ui/",             // static UI assets (the API calls are protected)
	bootPathPrefix,     // iPXE/shim binaries
	bluefinPathPrefix,  // Bluefin netboot UKI, Ignition, DDI, install report
	"/alerts/webhook/", // Alertmanager bridge
	"/fleet/bundle/",   // single-use flightctl enrollment bundle (random id)
}

// optionalPaths serve both machines and users; the handler checks the
// caller (see handleRegistrationRequest).
var optionalPaths = map[string]bool{"/register": true}

// adminPaths hand out cluster credentials or auth data.
var adminPaths = map[string]bool{
	"/cluster/kubeconfig": true,
	"/auth/audit":         true,
	"/auth/settings":      true,
}

// readOnlyPosts are POSTs that change nothing (viewer).
var readOnlyPosts = map[string]bool{
	"/config/template/validate": true,
}

// routeRole is the role a request needs.
func (s *Server) routeRole(r *http.Request) auth.Role {
	p := r.URL.Path
	if machinePaths[p] {
		return auth.Public
	}
	for _, pre := range machinePrefixes {
		if strings.HasPrefix(p, pre) {
			return auth.Public
		}
	}
	if strings.HasPrefix(p, "/monitor/apps/") && strings.HasSuffix(p, "/history") {
		// The deploy watchdog sends the notify token, which is no OIDC
		// token: let it past the middleware. The handler checks again.
		if s.notifyAuthorized(r) {
			return auth.Public
		}
		return auth.Optional // a viewer session or bearer token
	}
	if optionalPaths[p] {
		return auth.Optional
	}
	if adminPaths[p] {
		return auth.RoleAdmin
	}
	if p == "/api/zfs" || strings.HasPrefix(p, "/api/zfs/") {
		rest := strings.Trim(strings.TrimPrefix(p, "/api/zfs"), "/")
		if route, ok := s.zfsRouteFor(r.Method, strings.Split(rest, "/")); ok && route.role == "read" {
			return auth.RoleViewer
		}
		if !auth.Mutating(r.Method) {
			return auth.RoleViewer
		}
		return auth.RoleOperator
	}
	if isFleetConsolePath(p) {
		return auth.RoleOperator
	}
	if !auth.Mutating(r.Method) || readOnlyPosts[strings.TrimRight(p, "/")] {
		return auth.RoleViewer
	}
	return auth.RoleOperator
}

// auditTarget names the object a mutation acts on.
func auditTarget(r *http.Request) string {
	if t := auth.QueryTarget(r); t != "" {
		return t
	}
	for _, pre := range []string{"/power/", "/apps/", "/alerts/receivers/", "/alerts/silences/", "/autopilot/", "/fleet/"} {
		if rest, ok := strings.CutPrefix(r.URL.Path, pre); ok && rest != "" {
			return strings.TrimSuffix(pre, "/") + "/" + rest
		}
	}
	return ""
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.auth.Describe(r))
}

func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.auth.ClientConfig(r.Context()))
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.auth.HandleLogout(w, r)
}

func (s *Server) handleAuthSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"mode": s.auth.Mode(), "mapping": s.auth.Mapping()})
}

// handleAuthAudit answers GET /auth/audit?user=&route=&result=&since=&limit=.
func (s *Server) handleAuthAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	aq := auth.AuditQuery{User: q.Get("user"), Route: q.Get("route"), Result: q.Get("result"), Limit: 200}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
		aq.Limit = n
	}
	if v := q.Get("since"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			aq.Since = s.nowFunc().Add(-d)
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			aq.Since = t
		} else {
			writeError(w, http.StatusBadRequest, "since must be a duration (1h) or RFC 3339 time")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": s.auth.Audit.Entries(aq)})
}
