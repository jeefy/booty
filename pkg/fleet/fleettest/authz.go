package fleettest

import (
	"net/http"
	"slices"
	"strings"
)

// staticRoles is Flight Control 1.4.1's static role table
// (internal/auth/authz/static.go). A resource's own entry overrides "*",
// and an empty verb list denies.
var staticRoles = map[string]map[string][]string{
	"org-admin": {"*": {"*"}},
	"admin":     {"*": {"*"}},
	"operator": {
		"devices":                          {"get", "list", "create", "update", "patch", "delete"},
		"fleets":                           {"get", "list", "create", "update", "patch", "delete"},
		"resourcesyncs":                    {"get", "list", "create", "update", "patch", "delete"},
		"repositories":                     {"get", "list", "create", "update", "patch", "delete"},
		"enrollmenthookpolicies":           {"get", "list", "create", "update", "patch", "delete"},
		"catalogs":                         {"get", "list"},
		"catalogitems":                     {"get", "list"},
		"imagebuilds":                      {"get", "list", "create", "update", "patch", "delete"},
		"imagebuilds/cancel":               {"create"},
		"imagebuilds/newversion":           {"create"},
		"imageexports":                     {"get", "list", "create", "update", "patch", "delete"},
		"imageexports/cancel":              {"create"},
		"imageexports/download":            {"get"},
		"imagepromotions":                  {"get", "list", "create", "update", "patch", "delete"},
		"labelsyncmappings":                {"get", "list", "create", "update", "patch", "delete"},
		"repositories/check-oci-tag":       {"create"},
		"repositories/check-oci-image":     {"create"},
		"devices/applications/lifecycle":   {"update"},
		"fleets/applications/lifecycle":    {"update"},
		"devices/enrollmenthooks/override": {"update"},
		"*":                                {"get", "list"},
	},
	"viewer": {
		"*":                                {"get", "list"},
		"devices/console":                  {},
		"devices/applications/console":     {},
		"imageexports/download":            {},
		"devices/enrollmenthooks/override": {},
	},
	"installer": {
		"enrollmentrequests":          {"get", "list"},
		"enrollmentrequests/approval": {"update"},
		"organizations":               {"get", "list"},
		"certificatesigningrequests":  {"get", "list", "create", "update"},
		"imagebuilds":                 {"get", "list"},
		"imageexports":                {"get", "list"},
		"imageexports/download":       {"get"},
	},
}

// allowed reports whether a token with groups may do verb on resource.
// Flight Control 1.4.1 maps the groups flightctl-<role> to roles.
func allowed(groups []string, resource, verb string) bool {
	for _, g := range groups {
		role, ok := strings.CutPrefix(g, "flightctl-")
		if !ok {
			continue
		}
		perms := staticRoles[role]
		ops, ok := perms[resource]
		if !ok {
			ops = perms["*"]
		}
		if slices.Contains(ops, "*") || slices.Contains(ops, verb) {
			return true
		}
	}
	return false
}

// permission is the resource and verb Flight Control 1.4.1 checks for r
// (the openapi's x-resource and x-rbac). resource is "" for routes that
// need no role.
func permission(r *http.Request) (resource, verb string) {
	p := r.URL.Path
	if strings.HasPrefix(p, "/ws/v1/devices/") && strings.HasSuffix(p, "/console") {
		return "devices/console", "get"
	}
	rest, ok := strings.CutPrefix(p, "/api/v1/")
	if !ok {
		return "", ""
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	resource = parts[0]
	if len(parts) >= 3 {
		resource = parts[0] + "/" + parts[2]
	}
	if parts[0] == "deviceactions" && len(parts) == 2 {
		// POST /deviceactions/resume: x-rbac devices/resume update.
		return "devices/" + parts[1], "update"
	}
	switch r.Method {
	case http.MethodGet:
		if len(parts) == 1 || (len(parts) == 3 && parts[2] == "templateversions") {
			return resource, "list"
		}
		return resource, "get"
	case http.MethodPost:
		return resource, "create"
	case http.MethodPut:
		return resource, "update"
	case http.MethodPatch:
		return resource, "patch"
	case http.MethodDelete:
		return resource, "delete"
	}
	return resource, strings.ToLower(r.Method)
}
