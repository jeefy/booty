package platform

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const testHash = "$2y$10$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz01234"

func TestDexRenderAndValidate(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Networking.Exposure, st.Networking.Domain = ExposureCustom, "home.lan"
	st.Addons = DefaultAddonsConfig(ModeSolo)
	st.Addons.Initialized = true
	if _, ok := RenderAddonFiles("http://git/r.git", st)["argocd-apps/dex.yaml"]; ok {
		t.Fatal("dex rendered while disabled")
	}
	found := false
	for _, p := range DisabledAddonDeletePaths(st, nil) {
		found = found || p == "dex/values.yaml"
	}
	if !found {
		t.Fatal("dex files not pruned when disabled")
	}
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.home.lan"}
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("dex without users accepted")
	}
	st.Addons.Dex.AdminEmail, st.Addons.Dex.AdminPasswordHash = "a@b.c", "hunter2"
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("plain password accepted")
	}
	st.Addons.Dex.AdminPasswordHash = testHash
	st.Addons.Dex.Connector = &DexConnector{Type: "github", ID: "github", Name: "GitHub", Config: DexConnectorConfig{"clientID": "x", "orgs": []any{map[string]any{"name": "o"}}}}
	if err := validateDex(st.Addons.Dex); err != nil {
		t.Fatal(err)
	}
	files := RenderAddonFiles("http://git/r.git", st)
	app, vals := string(files["argocd-apps/dex.yaml"]), string(files["dex/values.yaml"])
	for _, want := range []string{"chart: dex", "targetRevision: " + DexChartVersion, "charts.dexidp.io"} {
		if !strings.Contains(app, want) {
			t.Errorf("app missing %q:\n%s", want, app)
		}
	}
	for _, want := range []string{`issuer: "https://dex.home.lan"`, `"https://booty.home.lan/auth/callback"`, "id: bootyctl", "public: true", "device_code", testHash, "$DEX_CONNECTOR_CLIENT_SECRET", "clientID: x"} {
		if !strings.Contains(vals, want) {
			t.Errorf("values missing %q:\n%s", want, vals)
		}
	}
	if _, ok := files["envoy-gateway/routes/dex.yaml"]; !ok {
		t.Error("no dex route")
	}
	st.Addons.Dex.Connector.Config["clientSecret"] = "s"
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("connector secret in config accepted")
	}
}

// TestDexHelmTemplate renders the pinned upstream chart with Booty's values
// and checks the keys Booty relies on: the env vars reach the Deployment and
// the Service the HTTPRoute targets exists on that port.
func TestDexHelmTemplate(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Networking.Exposure, st.Networking.Domain = ExposureCustom, "home.lan"
	st.Addons = DefaultAddonsConfig(ModeSolo)
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.home.lan", AdminEmail: "a@b.c", AdminPasswordHash: testHash, Connector: typedDexConnector(t)}
	files := RenderAddonFiles("http://git/r.git", st)
	// Argo CD uses the Application name as the release name.
	docs := helmTemplate(t, "dex", "dex", "dex", "https://charts.dexidp.io", DexChartVersion, string(files["dex/values.yaml"]))
	name, port := routeBackend(t, files["envoy-gateway/routes/dex.yaml"])
	svc := findObject(docs, "Service", name)
	if svc == nil {
		t.Fatalf("chart renders no Service %q for the HTTPRoute", name)
	}
	if ports := servicePorts(svc); !slices.Contains(ports, port) {
		t.Fatalf("Service %s ports %v lack route port %d", name, ports, port)
	}
	dep := findObject(docs, "Deployment", "dex")
	if dep == nil {
		t.Fatal("no dex Deployment")
	}
	out, _ := yaml.Marshal(dep)
	for _, want := range []string{"BOOTY_OIDC_CLIENT_SECRET", DexClientSecretName, "DEX_CONNECTOR_CLIENT_SECRET"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("Deployment lacks %q (envVars key ignored?)", want)
		}
	}
	sec := findObject(docs, "Secret", "dex")
	if sec == nil {
		t.Fatal("no dex config Secret (config key ignored?)")
	}
	// Helm re-encodes the values: the connector config must keep its types.
	data, _ := sec["data"].(map[string]any)
	enc, _ := data["config.yaml"].(string)
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("Secret dex config.yaml: %v", err)
	}
	var cfg dexConnectorsYAML
	if err := yaml.Unmarshal(raw, &cfg); err != nil || len(cfg.Connectors) != 1 {
		t.Fatalf("Secret dex config.yaml (%v):\n%s", err, raw)
	}
	if got := cfg.Connectors[0].Config; !reflect.DeepEqual(got, typedConnectorYAML) {
		t.Errorf("Dex's connector config = %#v, want %#v", got, typedConnectorYAML)
	}
}

// typedConnector is a GitHub connector whose config holds a list of
// objects, a bool, a string that looks like a number, and two numbers
// (limit and ratio stand for any numeric setting).
const typedConnector = `{"type":"github","id":"github","name":"GitHub","config":{"clientID":"123","orgs":[{"name":"o","teams":["t"]}],"loadAllGroups":true,"redirectURI":"https://dex.home.lan/callback","limit":1000000,"ratio":1.5}}`

// typedConnectorYAML is typedConnector's config as Dex must read it.
var typedConnectorYAML = map[string]any{
	"clientID":      "123",
	"clientSecret":  "$DEX_CONNECTOR_CLIENT_SECRET",
	"orgs":          []any{map[string]any{"name": "o", "teams": []any{"t"}}},
	"loadAllGroups": true,
	"redirectURI":   "https://dex.home.lan/callback",
	"limit":         1000000,
	"ratio":         1.5,
}

// dexConnectorsYAML decodes the connectors of a Dex config.
type dexConnectorsYAML struct {
	Connectors []struct {
		Config map[string]any `yaml:"config"`
	} `yaml:"connectors"`
}

func typedDexConnector(t *testing.T) *DexConnector {
	t.Helper()
	var c DexConnector
	if err := json.Unmarshal([]byte(typedConnector), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

// TestDexConnectorConfigKeepsYAMLTypes: connector settings reach Dex's
// config with their JSON types. Dex exits when a connector setting has the
// wrong type, such as a quoted bool or list, so every login breaks (A6).
func TestDexConnectorConfigKeepsYAMLTypes(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Networking.Exposure, st.Networking.Domain = ExposureCustom, "home.lan"
	st.Addons = DefaultAddonsConfig(ModeSolo)
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.home.lan", Connector: typedDexConnector(t)}
	if err := validateDex(st.Addons.Dex); err != nil {
		t.Fatal(err)
	}
	var vals struct {
		Config dexConnectorsYAML `yaml:"config"`
	}
	raw := RenderAddonFiles("http://git/r.git", st)["dex/values.yaml"]
	if err := yaml.Unmarshal(raw, &vals); err != nil {
		t.Fatalf("dex/values.yaml: %v\n%s", err, raw)
	}
	if n := len(vals.Config.Connectors); n != 1 {
		t.Fatalf("dex/values.yaml has %d connectors, want 1:\n%s", n, raw)
	}
	if got := vals.Config.Connectors[0].Config; !reflect.DeepEqual(got, typedConnectorYAML) {
		t.Errorf("connector config = %#v, want %#v\n%s", got, typedConnectorYAML, raw)
	}
	for _, bad := range []string{
		`{"orgs":[{"name":"o\nx"}]}`,
		`{"orgs":[{"n\u0001":"x"}]}`,
		`{"orgs":` + strings.Repeat("[", 12) + strings.Repeat("]", 12) + `}`,
	} {
		var c DexConnector
		if err := json.Unmarshal([]byte(`{"type":"github","id":"github","name":"GitHub","config":`+bad+`}`), &c); err != nil {
			t.Fatal(err)
		}
		st.Addons.Dex.Connector = &c
		if err := validateDex(st.Addons.Dex); err == nil {
			t.Errorf("connector config %s accepted", bad)
		}
	}

	// A config built in Go can hold a value no JSON decodes to, such as an
	// int. DexConnectorConfig's doc does not list it, so validateDex
	// rejects it.
	st.Addons.Dex.Connector = &DexConnector{Type: "github", ID: "github", Name: "GitHub", Config: DexConnectorConfig{"limit": int(1)}}
	if err := validateDex(st.Addons.Dex); err == nil || !strings.Contains(err.Error(), "not a JSON value") {
		t.Errorf("connector config with a Go int: err = %v, want not a JSON value", err)
	}

	// Each list, object and scalar is one level, so a string inside
	// dexConfigMaxDepth-1 lists is the deepest config validateDex accepts.
	nested := func(lists int) DexConnectorConfig {
		var v any = "x"
		for range lists {
			v = []any{v}
		}
		return DexConnectorConfig{"orgs": v}
	}
	st.Addons.Dex.Connector.Config = nested(dexConfigMaxDepth - 1)
	if err := validateDex(st.Addons.Dex); err != nil {
		t.Errorf("connector config %d levels deep: %v", dexConfigMaxDepth, err)
	}
	st.Addons.Dex.Connector.Config = nested(dexConfigMaxDepth)
	if err := validateDex(st.Addons.Dex); err == nil || !strings.Contains(err.Error(), "nests deeper than 10 levels") {
		t.Errorf("connector config %d levels deep: err = %v, want nests deeper than 10 levels", dexConfigMaxDepth+1, err)
	}
}

// TestStateCopiesDexConnectorConfig: State() hands out a copy of the
// connector config, lists and objects included, and state.json keeps the
// config's types.
func TestStateCopiesDexConnectorConfig(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	c := typedDexConnector(t)
	if _, err := m.UpdateConfig(func(st *State) error { st.Addons.Dex.Connector = c; return nil }); err != nil {
		t.Fatal(err)
	}
	cp := m.State()
	orgs, _ := cp.Addons.Dex.Connector.Config["orgs"].([]any)
	if len(orgs) != 1 {
		t.Fatalf("orgs = %#v", cp.Addons.Dex.Connector.Config["orgs"])
	}
	orgs[0].(map[string]any)["name"] = "changed"
	wantJSON := `{"clientID":"123","limit":1000000,"loadAllGroups":true,"orgs":[{"name":"o","teams":["t"]}],"ratio":1.5,"redirectURI":"https://dex.home.lan/callback"}`
	if got, _ := json.Marshal(m.State().Addons.Dex.Connector.Config); string(got) != wantJSON {
		t.Errorf("after changing a copy the config is %s, want %s", got, wantJSON)
	}
	again, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(again.State().Addons.Dex.Connector.Config); string(got) != wantJSON {
		t.Errorf("reloaded config is %s, want %s", got, wantJSON)
	}
}

// TestStateRedactedMasksDexConnectorConfig: Redacted masks every value of
// the connector config at any depth, keeps its keys, lists and objects,
// and leaves the state it was called on alone (A11).
func TestStateRedactedMasksDexConnectorConfig(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test", Connector: typedDexConnector(t)}
	st.Addons.Dex.Connector.Config["bindPW"] = "lab-bind-pw"
	st.Addons.Dex.Connector.Config["unset"] = nil
	st.Addons.Dex.Connector.Config["scopes"] = []any{}
	st.Addons.Dex.Connector.Config["claimMapping"] = map[string]any{}
	before, _ := json.Marshal(st)

	got := st.Redacted()
	want := `{"bindPW":"••••","claimMapping":{},"clientID":"••••","limit":"••••","loadAllGroups":"••••","orgs":[{"name":"••••","teams":["••••"]}],"ratio":"••••","redirectURI":"••••","scopes":[],"unset":"••••"}`
	if b, _ := json.Marshal(got.Addons.Dex.Connector.Config); string(b) != want {
		t.Errorf("redacted connector config %s, want %s", b, want)
	}
	if c := got.Addons.Dex.Connector; c.Type != "github" || c.ID != "github" || c.Name != "GitHub" {
		t.Errorf("redacted connector %+v, want github/github/GitHub", c)
	}
	if got.Addons.Dex.BootyURL != st.Addons.Dex.BootyURL || got.Mode != st.Mode {
		t.Errorf("Redacted changed more than the connector config: %+v", got)
	}
	got.Addons.Dex.Connector.Config["orgs"].([]any)[0].(map[string]any)["name"] = "changed"
	got.Addons.Dex.Connector.Name = "changed"
	if after, _ := json.Marshal(st); string(after) != string(before) {
		t.Errorf("Redacted or a change to its result changed the state:\n%s\nwas\n%s", after, before)
	}
}

// TestStateRedactedMasksDexStaticUser: Redacted masks the email and the
// password hash of Dex's static user, with or without a connector and
// with Dex on or off, and keeps them empty when Dex has no static user, so
// a caller below admin still sees whether it has one. It leaves the state
// alone (A12).
func TestStateRedactedMasksDexStaticUser(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test", AdminEmail: "admin@lab.booty.test", AdminPasswordHash: testHash}
	got := st.Redacted()
	if d := got.Addons.Dex; d.AdminEmail != RedactedValue || d.AdminPasswordHash != RedactedValue {
		t.Errorf("redacted static user %q %q, want %q for both", d.AdminEmail, d.AdminPasswordHash, RedactedValue)
	}
	if d := st.Addons.Dex; d.AdminEmail != "admin@lab.booty.test" || d.AdminPasswordHash != testHash {
		t.Errorf("Redacted changed the state's static user to %q %q", d.AdminEmail, d.AdminPasswordHash)
	}
	got.Addons.Dex.AdminEmail, got.Addons.Dex.AdminPasswordHash = st.Addons.Dex.AdminEmail, st.Addons.Dex.AdminPasswordHash
	if !reflect.DeepEqual(got, st) {
		t.Errorf("Redacted changed more than the static user: %+v", got.Addons.Dex)
	}

	st.Addons.Dex.Connector = typedDexConnector(t)
	if d := st.Redacted().Addons.Dex; d.AdminEmail != RedactedValue || d.AdminPasswordHash != RedactedValue || d.Connector.Config["clientID"] != RedactedValue {
		t.Errorf("redacted static user %q %q and clientID %v with a connector, want %q for all", d.AdminEmail, d.AdminPasswordHash, d.Connector.Config["clientID"], RedactedValue)
	}

	// Turning Dex off keeps the static user in the state.
	st.Addons.Dex.Enabled = false
	if d := st.Redacted().Addons.Dex; d.AdminEmail != RedactedValue || d.AdminPasswordHash != RedactedValue {
		t.Errorf("redacted static user %q %q with Dex off, want %q for both", d.AdminEmail, d.AdminPasswordHash, RedactedValue)
	}

	st.Addons.Dex.AdminEmail, st.Addons.Dex.AdminPasswordHash = "", ""
	if d := st.Redacted().Addons.Dex; d.AdminEmail != "" || d.AdminPasswordHash != "" {
		t.Errorf("redacted Dex without a static user has %q %q, want both empty", d.AdminEmail, d.AdminPasswordHash)
	}
}

// TestStateRedactedWithoutConnectorConfig: a state without a static user
// and without a connector, or with a connector without config, comes back
// as it is.
func TestStateRedactedWithoutConnectorConfig(t *testing.T) {
	st := State{Mode: ModeSolo}
	if got := st.Redacted(); !reflect.DeepEqual(got, st) {
		t.Errorf("Redacted without Dex = %+v", got)
	}
	st.Addons.Dex = DexConfig{Enabled: true, Connector: &DexConnector{Type: "ldap", ID: "ldap", Name: "LDAP"}}
	if got := st.Redacted(); !reflect.DeepEqual(got, st) {
		t.Errorf("Redacted with a connector without config = %+v", got.Addons.Dex.Connector)
	}
}
