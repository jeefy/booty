package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

// TestPlatformConfigTakesTypedDexConnector: POST /platform/config takes a
// connector config with lists and bools and stores their types (A6).
func TestPlatformConfigTakesTypedDexConnector(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Options{Platform: pm})
	body := `{"addons":{"dex":{"enabled":true,"bootyURL":"https://booty.lab.booty.test","connector":{"type":"github","id":"github","name":"GitHub","config":{"clientID":"123","orgs":[{"name":"o","teams":["t"]}],"loadAllGroups":true}}}}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /platform/config = %d %s", rec.Code, rec.Body)
	}
	want := `{"clientID":"123","loadAllGroups":true,"orgs":[{"name":"o","teams":["t"]}]}`
	if got, _ := json.Marshal(pm.State().Addons.Dex.Connector.Config); string(got) != want {
		t.Errorf("stored connector config %s, want %s", got, want)
	}
}

// ldapBindPW is the LDAP connector's bind password in the tests below.
const ldapBindPW = "lab-bind-pw"

// fullLDAPConfig is the LDAP connector's config as an admin reads it, and
// maskedLDAPConfig as a caller below admin reads it (A11).
const (
	fullLDAPConfig   = `{"bindDN":"cn=booty,dc=lab,dc=booty,dc=test","bindPW":"lab-bind-pw","groupSearch":{"baseDN":"ou=groups,dc=lab,dc=booty,dc=test","userMatchers":[{"groupAttr":"member","userAttr":"DN"}]},"host":"ldap.lab.booty.test:636","insecureNoSSL":false,"userSearch":{"baseDN":"ou=people,dc=lab,dc=booty,dc=test","username":"uid"}}`
	maskedLDAPConfig = `{"bindDN":"••••","bindPW":"••••","groupSearch":{"baseDN":"••••","userMatchers":[{"groupAttr":"••••","userAttr":"••••"}]},"host":"••••","insecureNoSSL":"••••","userSearch":{"baseDN":"••••","username":"••••"}}`
)

// dexAdminEmail and dexAdminHash are the email and the password hash of
// Dex's static user in the tests below.
const (
	dexAdminEmail = "dex-admin@lab.booty.test"
	dexAdminHash  = "$2y$10$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz01234"
)

// staticUserFor returns the email and the password hash of Dex's static
// user as a caller reads them: both RedactedValue if masked, as for a
// caller below admin, and the real ones otherwise (A12).
func staticUserFor(masked bool) (email, hash string) {
	if masked {
		return platform.RedactedValue, platform.RedactedValue
	}
	return dexAdminEmail, dexAdminHash
}

// newLDAPDexPlatform is a solo platform whose bundled Dex has a static
// user and an LDAP connector with a bind password in its config.
func newLDAPDexPlatform(t *testing.T) *platform.Manager {
	t.Helper()
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	var cfg platform.DexConnectorConfig
	if err := json.Unmarshal([]byte(fullLDAPConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(func(st *platform.State) error {
		st.Networking.MetalLBPool = "10.77.0.200-10.77.0.220"
		st.Addons.Dex = platform.DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test",
			AdminEmail: dexAdminEmail, AdminPasswordHash: dexAdminHash,
			Connector: &platform.DexConnector{Type: "ldap", ID: "ldap", Name: "LDAP", Config: cfg}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return pm
}

// jsonAt decodes body and returns the value under keys; nil if the last
// key is missing.
func jsonAt(t *testing.T, body string, keys ...string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("no %q in %s", k, body)
		}
		v = m[k]
	}
	return v
}

// dexConnectorConfig returns the JSON of the Dex connector's config in
// body, a State found under the keys in path.
func dexConnectorConfig(t *testing.T, body string, path ...string) string {
	t.Helper()
	b, _ := json.Marshal(jsonAt(t, body, append(path, "addons", "dex", "connector", "config")...))
	return string(b)
}

// dexStaticUser returns the adminEmail and the adminPasswordHash of Dex
// in body, a State found under the keys in path; "" for a missing one.
func dexStaticUser(t *testing.T, body string, path ...string) (email, hash string) {
	t.Helper()
	email, _ = jsonAt(t, body, append(path, "addons", "dex", "adminEmail")...).(string)
	hash, _ = jsonAt(t, body, append(path, "addons", "dex", "adminPasswordHash")...).(string)
	return email, hash
}

// checkDexConnector fails unless body shows the LDAP connector with the
// config want (fullLDAPConfig or maskedLDAPConfig) under path, and Dex's
// static user masked with maskedLDAPConfig and whole with fullLDAPConfig.
func checkDexConnector(t *testing.T, what, body, want string, path ...string) {
	t.Helper()
	if !strings.Contains(body, `"connector":{"type":"ldap","id":"ldap","name":"LDAP","config":`) {
		t.Errorf("%s: no LDAP connector in %s", what, body)
	}
	if want == maskedLDAPConfig && strings.Contains(body, ldapBindPW) {
		t.Errorf("%s: the bind password is in %s", what, body)
	}
	if got := dexConnectorConfig(t, body, path...); got != want {
		t.Errorf("%s: connector config %s, want %s", what, got, want)
	}
	checkDexStaticUser(t, what, body, want == maskedLDAPConfig, path...)
}

// checkDexStaticUser fails unless body shows Dex's static user as
// staticUserFor(masked) has it under path, and, if masked, holds neither
// its email nor its password hash anywhere.
func checkDexStaticUser(t *testing.T, what, body string, masked bool, path ...string) {
	t.Helper()
	if masked && (strings.Contains(body, dexAdminEmail) || strings.Contains(body, dexAdminHash)) {
		t.Errorf("%s: the static user's email or password hash is in %s", what, body)
	}
	wantEmail, wantHash := staticUserFor(masked)
	if email, hash := dexStaticUser(t, body, path...); email != wantEmail || hash != wantHash {
		t.Errorf("%s: static user %q %q, want %q %q", what, email, hash, wantEmail, wantHash)
	}
}

// checkStoredLDAPConfig fails unless the stored connector config and the
// stored static user are whole.
func checkStoredLDAPConfig(t *testing.T, pm *platform.Manager) {
	t.Helper()
	d := pm.State().Addons.Dex
	if got, _ := json.Marshal(d.Connector.Config); string(got) != fullLDAPConfig {
		t.Errorf("stored connector config %s, want %s", got, fullLDAPConfig)
	}
	if d.AdminEmail != dexAdminEmail || d.AdminPasswordHash != dexAdminHash {
		t.Errorf("stored static user %q %q, want %q %q", d.AdminEmail, d.AdminPasswordHash, dexAdminEmail, dexAdminHash)
	}
}

// TestPlatformStatusMasksDexConnectorBelowAdmin: GET /platform/status
// shows the Dex connector's config values, such as LDAP's bindPW, and the
// email and password hash of Dex's static user only to an admin; a viewer
// or an operator reads each of them as •••• (A11, A12).
func TestPlatformStatusMasksDexConnectorBelowAdmin(t *testing.T) {
	pm := newLDAPDexPlatform(t)
	e := newAuthEnvWith(t, Options{Platform: pm})
	// A viewer reads again after the admin, and the admin after that
	// viewer: no read changes what a later caller reads.
	for _, role := range []auth.Role{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin, auth.RoleViewer, auth.RoleAdmin} {
		st, body := e.do(t, "GET", "/platform/status", e.tokens[role], nil)
		if st != http.StatusOK {
			t.Fatalf("%v GET /platform/status = %d %s", role, st, body)
		}
		want := maskedLDAPConfig
		if role == auth.RoleAdmin {
			want = fullLDAPConfig
		}
		checkDexConnector(t, role.String()+" GET /platform/status", body, want, "state")
	}
	checkStoredLDAPConfig(t, pm)
}

// TestPlatformStatusShowsDexConnectorWithoutAuth: with --auth=none every
// caller is an admin and reads the whole connector config.
func TestPlatformStatusShowsDexConnectorWithoutAuth(t *testing.T) {
	h := NewHandler(Options{Platform: newLDAPDexPlatform(t)})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/platform/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /platform/status = %d %s", rec.Code, rec.Body)
	}
	checkDexConnector(t, "GET /platform/status without auth", rec.Body.String(), fullLDAPConfig, "state")
}

// TestPlatformStatusMasksDexStaticUserWithoutConnector: with a static user
// and no connector, the setup docs/auth.md shows, GET /platform/status
// shows the static user's email and password hash only to an admin (A12).
func TestPlatformStatusMasksDexStaticUserWithoutConnector(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(func(st *platform.State) error {
		st.Networking.MetalLBPool = "10.77.0.200-10.77.0.220"
		st.Addons.Dex = platform.DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test",
			AdminEmail: dexAdminEmail, AdminPasswordHash: dexAdminHash}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e := newAuthEnvWith(t, Options{Platform: pm})
	for _, role := range []auth.Role{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin} {
		st, body := e.do(t, "GET", "/platform/status", e.tokens[role], nil)
		if st != http.StatusOK || strings.Contains(body, `"connector"`) {
			t.Fatalf("%v GET /platform/status = %d %s", role, st, body)
		}
		checkDexStaticUser(t, role.String()+" GET /platform/status", body, role < auth.RoleAdmin, "state")
	}
	if d := pm.State().Addons.Dex; d.AdminEmail != dexAdminEmail || d.AdminPasswordHash != dexAdminHash {
		t.Errorf("stored static user %q %q, want %q %q", d.AdminEmail, d.AdminPasswordHash, dexAdminEmail, dexAdminHash)
	}
}

// TestPlatformStatusWithoutDexConnector: a viewer's status works without
// Dex, and with a connector that has no config. Dex without a static user
// has no adminEmail and no adminPasswordHash in it (A12).
func TestPlatformStatusWithoutDexConnector(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	e := newAuthEnvWith(t, Options{Platform: pm})
	if st, body := e.do(t, "GET", "/platform/status", e.tokens[auth.RoleViewer], nil); st != http.StatusOK || strings.Contains(body, `"connector"`) {
		t.Fatalf("viewer GET /platform/status without Dex = %d %s", st, body)
	}
	if _, err := pm.UpdateConfig(func(st *platform.State) error {
		st.Addons.Dex = platform.DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test",
			Connector: &platform.DexConnector{Type: "ldap", ID: "ldap", Name: "LDAP"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st, body := e.do(t, "GET", "/platform/status", e.tokens[auth.RoleViewer], nil); st != http.StatusOK ||
		!strings.Contains(body, `"dex":{"enabled":true,"bootyURL":"https://booty.lab.booty.test","connector":{"type":"ldap","id":"ldap","name":"LDAP"}}`) {
		t.Fatalf("viewer GET /platform/status with a connector without config = %d %s", st, body)
	}
}

// TestPlatformConfigAnswerMasksDexConnectorBelowAdmin: POST
// /platform/config answers with the saved state, which masks the
// connector config and the static user for an operator like GET
// /platform/status (A11, A12).
func TestPlatformConfigAnswerMasksDexConnectorBelowAdmin(t *testing.T) {
	pm := newLDAPDexPlatform(t)
	e := newAuthEnvWith(t, Options{Platform: pm})
	for _, role := range []auth.Role{auth.RoleOperator, auth.RoleAdmin} {
		st, body := e.do(t, "POST", "/platform/config", e.tokens[role], map[string]any{"addons": map[string]any{"kured": map[string]any{"enabled": role == auth.RoleAdmin}}})
		if st != http.StatusOK {
			t.Fatalf("%v POST /platform/config = %d %s", role, st, body)
		}
		want := maskedLDAPConfig
		if role == auth.RoleAdmin {
			want = fullLDAPConfig
		}
		checkDexConnector(t, role.String()+" POST /platform/config", body, want)
		checkStoredLDAPConfig(t, pm)
	}
}

// TestPlatformPromoteAnswerMasksDexConnectorBelowAdmin: POST
// /platform/promote answers with the promoted state, masked below admin.
func TestPlatformPromoteAnswerMasksDexConnectorBelowAdmin(t *testing.T) {
	for _, role := range []auth.Role{auth.RoleOperator, auth.RoleAdmin} {
		pm := newLDAPDexPlatform(t)
		e := newAuthEnvWith(t, Options{Platform: pm})
		st, body := e.do(t, "POST", "/platform/promote", e.tokens[role], map[string]any{"confirm": true})
		if st != http.StatusOK || pm.Mode() != platform.ModeFleet {
			t.Fatalf("%v POST /platform/promote = %d %s", role, st, body)
		}
		want := maskedLDAPConfig
		if role == auth.RoleAdmin {
			want = fullLDAPConfig
		}
		checkDexConnector(t, role.String()+" POST /platform/promote", body, want, "state")
		checkStoredLDAPConfig(t, pm)
	}
}

// TestPlatformBootstrapAnswerMasksDexConnectorBelowAdmin: POST
// /platform/bootstrap answers 202 with the state, masked below admin.
func TestPlatformBootstrapAnswerMasksDexConnectorBelowAdmin(t *testing.T) {
	for _, role := range []auth.Role{auth.RoleOperator, auth.RoleAdmin} {
		api, client, _ := fake.New(t)
		api.Fail = http.StatusServiceUnavailable // the run waits for the cluster until ctx ends
		pm := newLDAPDexPlatform(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			// The run persists its failure when ctx ends; let it finish
			// writing before the temp dir goes.
			deadline := time.Now().Add(10 * time.Second)
			for pm.State().Bootstrap.Phase == "running" && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
		})
		e := newAuthEnvWith(t, Options{Context: ctx, Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})
		st, body := e.do(t, "POST", "/platform/bootstrap", e.tokens[role], nil)
		if st != http.StatusAccepted {
			t.Fatalf("%v POST /platform/bootstrap = %d %s", role, st, body)
		}
		want := maskedLDAPConfig
		if role == auth.RoleAdmin {
			want = fullLDAPConfig
		}
		checkDexConnector(t, role.String()+" POST /platform/bootstrap", body, want)
		checkStoredLDAPConfig(t, pm)
	}
}

// TestStateForMasksUnlessAdmin: stateFor masks the connector config and
// the static user for a request without an identity (fails closed) and
// below admin.
func TestStateForMasksUnlessAdmin(t *testing.T) {
	var cfg platform.DexConnectorConfig
	if err := json.Unmarshal([]byte(fullLDAPConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	var st platform.State
	st.Addons.Dex.AdminEmail, st.Addons.Dex.AdminPasswordHash = dexAdminEmail, dexAdminHash
	st.Addons.Dex.Connector = &platform.DexConnector{Type: "ldap", ID: "ldap", Name: "LDAP", Config: cfg}
	for _, c := range []struct {
		name string
		id   *auth.Identity
		want string
	}{
		{"no identity", nil, maskedLDAPConfig},
		{"viewer", &auth.Identity{Role: auth.RoleViewer}, maskedLDAPConfig},
		{"operator", &auth.Identity{Role: auth.RoleOperator}, maskedLDAPConfig},
		{"admin", &auth.Identity{Role: auth.RoleAdmin}, fullLDAPConfig},
		{"--auth=none", auth.Anonymous(), fullLDAPConfig},
	} {
		r := httptest.NewRequest(http.MethodGet, "/platform/status", nil)
		if c.id != nil {
			r = r.WithContext(auth.WithIdentity(r.Context(), c.id))
		}
		d := stateFor(r, st).Addons.Dex
		if got, _ := json.Marshal(d.Connector.Config); string(got) != c.want {
			t.Errorf("%s: connector config %s, want %s", c.name, got, c.want)
		}
		if email, hash := staticUserFor(c.want == maskedLDAPConfig); d.AdminEmail != email || d.AdminPasswordHash != hash {
			t.Errorf("%s: static user %q %q, want %q %q", c.name, d.AdminEmail, d.AdminPasswordHash, email, hash)
		}
	}
	if got, _ := json.Marshal(st.Addons.Dex.Connector.Config); string(got) != fullLDAPConfig {
		t.Errorf("stateFor changed the state: %s", got)
	}
	if d := st.Addons.Dex; d.AdminEmail != dexAdminEmail || d.AdminPasswordHash != dexAdminHash {
		t.Errorf("stateFor changed the static user to %q %q", d.AdminEmail, d.AdminPasswordHash)
	}
}
