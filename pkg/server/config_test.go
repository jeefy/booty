package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/spf13/viper"
)

const warningButane = `variant: fcos
version: 1.5.0
systemd:
  units:
    - name: example.service
      enabled: true
      contents: |
        [Service]
        ExecStart=/bin/true
`

var fatalButane = strings.Replace(minimalButane, "/etc/hostname", "etc/hostname", 1)

func decodeConfig(t *testing.T, r response) configResponse {
	t.Helper()
	if r.status != 200 || !strings.HasPrefix(r.contentType, "application/json") {
		t.Fatalf("GET /config: %+v", r)
	}
	var cfg configResponse
	if err := json.Unmarshal([]byte(r.body), &cfg); err != nil {
		t.Fatalf("decode /config: %v\n%s", err, r.body)
	}
	return cfg
}

func settingByKey(t *testing.T, cfg configResponse, key string) settingEntry {
	t.Helper()
	for _, s := range cfg.Settings {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("setting %q missing from %+v", key, cfg.Settings)
	return settingEntry{}
}

func decodeTemplate(t *testing.T, r response) templateResponse {
	t.Helper()
	if r.status != 200 || !strings.HasPrefix(r.contentType, "application/json") {
		t.Fatalf("template response: %+v", r)
	}
	var resp templateResponse
	if err := json.Unmarshal([]byte(r.body), &resp); err != nil {
		t.Fatalf("decode template: %v\n%s", err, r.body)
	}
	return resp
}

func decodeValidate(t *testing.T, r response) validateResponse {
	t.Helper()
	if r.status != 200 || !strings.HasPrefix(r.contentType, "application/json") {
		t.Fatalf("validate response: %+v", r)
	}
	var resp validateResponse
	if err := json.Unmarshal([]byte(r.body), &resp); err != nil {
		t.Fatalf("decode validate: %v\n%s", err, r.body)
	}
	return resp
}

func TestConfigView(t *testing.T) {
	srv, _ := newTestServer(t)
	viper.Set(config.JoinString, "kubeadm join 10.0.0.1:6443 --token secret")
	viper.Set(config.JoinStringFile, "/run/secrets/join")
	viper.Set(config.GithubToken, "")
	viper.Set(config.FlatcarChannel, "beta")
	viper.Set(config.SSHAuthorizedKeys, []string{"ssh-ed25519 AAA", "ssh-ed25519 BBB"})
	t.Setenv("BOOTY_COREOSCHANNEL", "testing")
	t.Setenv("IGNITION_FILE", "config/ignition.yaml")
	config.FlagChanged = func(key string) bool { return key == config.FlatcarChannel }
	t.Cleanup(func() { config.FlagChanged = nil })

	assertJSONError(t, do(t, http.MethodPost, srv.URL+"/config", "{}"), http.StatusMethodNotAllowed)

	if r := do(t, http.MethodPost, srv.URL+"/register", `{"mac":"aa:bb:cc:dd:ee:01","hostname":"n1","ignitionFile":"config/n1.yaml"}`); r.status != 200 {
		t.Fatalf("register: %+v", r)
	}
	if r := do(t, http.MethodPost, srv.URL+"/register", `{"mac":"aa:bb:cc:dd:ee:02","hostname":"n2"}`); r.status != 200 {
		t.Fatalf("register: %+v", r)
	}

	cfg := decodeConfig(t, do(t, http.MethodGet, srv.URL+"/config", ""))

	if len(cfg.Settings) != len(config.Keys) {
		t.Fatalf("expected %d settings, got %d", len(config.Keys), len(cfg.Settings))
	}
	for i := 1; i < len(cfg.Settings); i++ {
		if cfg.Settings[i-1].Key >= cfg.Settings[i].Key {
			t.Fatalf("settings must be sorted by key: %q before %q", cfg.Settings[i-1].Key, cfg.Settings[i].Key)
		}
	}
	if s := settingByKey(t, cfg, config.JoinString); !s.Redacted || s.Value != redactedValue {
		t.Fatalf("joinString must be redacted: %+v", s)
	}
	if s := settingByKey(t, cfg, config.GithubToken); !s.Redacted || s.Value != "" {
		t.Fatalf("empty githubToken must stay empty but redacted: %+v", s)
	}
	if s := settingByKey(t, cfg, config.JoinStringFile); s.Redacted || s.Value != "/run/secrets/join" {
		t.Fatalf("joinStringFile is a path and must be visible: %+v", s)
	}
	if s := settingByKey(t, cfg, config.FlatcarChannel); s.Source != config.SourceFlag || s.Value != "beta" {
		t.Fatalf("flatcarChannel should come from a flag: %+v", s)
	}
	if s := settingByKey(t, cfg, config.CoreOSChannel); s.Source != config.SourceEnv {
		t.Fatalf("coreOSChannel should come from BOOTY_COREOSCHANNEL: %+v", s)
	}
	if s := settingByKey(t, cfg, config.IgnitionFile); s.Source != config.SourceEnv {
		t.Fatalf("legacy IGNITION_FILE must count as env: %+v", s)
	}
	if s := settingByKey(t, cfg, config.ServerIP); s.Source != config.SourceDefault || s.Value != "192.168.1.10" {
		t.Fatalf("serverIP set programmatically counts as default: %+v", s)
	}
	if s := settingByKey(t, cfg, config.HttpPort); s.Value != "18099" {
		t.Fatalf("ints render as strings: %+v", s)
	}
	if s := settingByKey(t, cfg, config.JoinTokenTTL); s.Value != "1h0m0s" {
		t.Fatalf("durations render in Go notation: %+v", s)
	}
	if s := settingByKey(t, cfg, config.SSHAuthorizedKeys); s.Value != "ssh-ed25519 AAA, ssh-ed25519 BBB" {
		t.Fatalf("slices are comma-joined: %+v", s)
	}

	if d := cfg.Templates.Default; d.Name != "config/ignition.yaml" || d.Source != templateSourceFile || !d.Writable || d.ReadOnlyReason != "" {
		t.Fatalf("unexpected default template %+v", d)
	}
	if cfg.ReadOnlyReason != "" {
		t.Fatalf("readOnlyReason must be omitted when writable: %q", cfg.ReadOnlyReason)
	}
	if len(cfg.Templates.Hosts) != 1 || cfg.Templates.Hosts[0] != (hostTemplate{MAC: "aa:bb:cc:dd:ee:01", Hostname: "n1", Name: "config/n1.yaml"}) {
		t.Fatalf("only hosts with an ignitionFile are listed: %+v", cfg.Templates.Hosts)
	}
}

func TestConfigViewEmbeddedTemplate(t *testing.T) {
	srv, dir := newTestServer(t)
	if err := os.Remove(filepath.Join(dir, "config", "ignition.yaml")); err != nil {
		t.Fatal(err)
	}
	cfg := decodeConfig(t, do(t, http.MethodGet, srv.URL+"/config", ""))
	if d := cfg.Templates.Default; d.Source != templateSourceEmbedded || !d.Writable {
		t.Fatalf("missing default template is embedded but savable: %+v", d)
	}

	tpl := decodeTemplate(t, do(t, http.MethodGet, srv.URL+"/config/template", ""))
	if tpl.Source != templateSourceEmbedded || tpl.Content != defaultButane || tpl.Name != "config/ignition.yaml" || !tpl.Writable {
		t.Fatalf("default template must fall back to the embedded butane: %+v", tpl)
	}
}

func TestConfigTemplateGet(t *testing.T) {
	srv, dir := newTestServer(t)

	tpl := decodeTemplate(t, do(t, http.MethodGet, srv.URL+"/config/template", ""))
	if tpl.Name != "config/ignition.yaml" || tpl.Source != templateSourceFile || tpl.Content != minimalButane || !tpl.Writable {
		t.Fatalf("default template: %+v", tpl)
	}

	if err := os.WriteFile(filepath.Join(dir, "config", "n1.bu"), []byte(warningButane), 0o644); err != nil {
		t.Fatal(err)
	}
	tpl = decodeTemplate(t, do(t, http.MethodGet, srv.URL+"/config/template?name=./config/n1.bu", ""))
	if tpl.Name != "config/n1.bu" || tpl.Content != warningButane {
		t.Fatalf("named template: %+v", tpl)
	}

	assertJSONError(t, do(t, http.MethodGet, srv.URL+"/config/template?name=config/missing.yaml", ""), http.StatusNotFound)
	assertJSONError(t, do(t, http.MethodPost, srv.URL+"/config/template", "{}"), http.StatusMethodNotAllowed)

	for _, name := range []string{
		"../ignition.yaml",
		"config/../../etc/passwd.yaml",
		"/etc/ignition.yaml",
		"hardware.json",
		"flatcar_pin.txt",
		"config/ignition.txt",
		"config/ignition.yaml.tmp",
		"registry/blobs/x.yaml",
		"config",
		".",
	} {
		r := do(t, http.MethodGet, srv.URL+"/config/template?name="+name, "")
		if r.status != http.StatusBadRequest {
			t.Errorf("%q: status %d want 400 (body=%s)", name, r.status, r.body)
		}
	}
}

func TestConfigTemplateValidate(t *testing.T) {
	srv, _ := newTestServer(t)
	viper.Set(config.JoinString, "kubeadm join 10.0.0.1:6443 --token t")
	if r := do(t, http.MethodPost, srv.URL+"/register", `{"mac":"aa:bb:cc:dd:ee:01","hostname":"node1"}`); r.status != 200 {
		t.Fatalf("register: %+v", r)
	}
	body := func(name, content, mac string) string {
		b, err := json.Marshal(map[string]string{"name": name, "content": content, "mac": mac})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	validate := srv.URL + "/config/template/validate"

	assertJSONError(t, do(t, http.MethodGet, validate, ""), http.StatusMethodNotAllowed)
	assertJSONError(t, do(t, http.MethodPost, validate, `{"name":`), http.StatusBadRequest)
	assertJSONError(t, do(t, http.MethodPost, validate, body("../x.yaml", minimalButane, "")), http.StatusBadRequest)
	assertJSONError(t, do(t, http.MethodPost, validate, body("", minimalButane, "nope")), http.StatusBadRequest)
	assertJSONError(t, do(t, http.MethodPost, validate, body("", minimalButane, "aa:bb:cc:dd:ee:99")), http.StatusNotFound)

	res := decodeValidate(t, do(t, http.MethodPost, validate, body("", minimalButane, "")))
	if !res.OK || len(res.Entries) != 0 || !strings.Contains(res.Ignition, `"version": "3.4.0"`) {
		t.Fatalf("minimal butane must validate cleanly: %+v", res)
	}
	if !strings.Contains(res.Ignition, "data:,example") {
		t.Fatalf("dummy host renders as 'example':\n%s", res.Ignition)
	}

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", minimalButane, "AA:BB:CC:DD:EE:01")))
	if !res.OK || !strings.Contains(res.Ignition, "data:,node1") {
		t.Fatalf("registered host renders with its hostname: %+v", res)
	}

	joinTemplate := strings.Replace(minimalButane, "{{ .Hostname }}", "{{ .JoinString }}", 1)
	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", joinTemplate, "")))
	if !res.OK || !strings.Contains(res.Ignition, "--token%20t") {
		t.Fatalf("static join string is rendered: %+v", res)
	}
	viper.Set(config.KubeadmJoin, config.KubeadmJoinAuto)
	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", joinTemplate, "")))
	if !res.OK || !strings.Contains(res.Ignition, "kubeadm%20join%20%3Cauto%3E") {
		t.Fatalf("auto mode renders a placeholder, never mints: %+v", res)
	}
	viper.Set(config.KubeadmJoin, config.KubeadmJoinStatic)

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", warningButane, "")))
	if !res.OK || len(res.Entries) != 1 || res.Entries[0].Kind != "warning" || !strings.Contains(res.Entries[0].Message, "example.service") {
		t.Fatalf("non-fatal warnings keep ok=true: %+v", res)
	}
	if res.Ignition == "" {
		t.Fatal("warnings must still return the rendered ignition")
	}

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", minimalButane+"bogus: true\n", "")))
	if !res.OK || len(res.Entries) != 1 || res.Entries[0].Kind != "warning" || !strings.Contains(res.Entries[0].Message, "unused key bogus") {
		t.Fatalf("unused keys are warnings in butane: %+v", res)
	}

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", fatalButane, "")))
	if res.OK || res.Ignition != "" || len(res.Entries) == 0 || res.Entries[0].Kind != "error" || !strings.Contains(res.Entries[0].Message, "absolute") {
		t.Fatalf("fatal butane reports set ok=false: %+v", res)
	}

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", "hostname: {{ .Hostname", "")))
	if res.OK || len(res.Entries) != 1 || res.Entries[0].Kind != "error" || !strings.Contains(res.Entries[0].Message, "parsing template") {
		t.Fatalf("template parse errors are reported as entries: %+v", res)
	}

	res = decodeValidate(t, do(t, http.MethodPost, validate, body("", "hostname: {{ .Nope }}", "")))
	if res.OK || len(res.Entries) != 1 || !strings.Contains(res.Entries[0].Message, "executing template") {
		t.Fatalf("template execution errors are reported as entries: %+v", res)
	}
}

func TestConfigTemplateSave(t *testing.T) {
	srv, dir := newTestServer(t)
	if r := do(t, http.MethodPost, srv.URL+"/register", `{"mac":"aa:bb:cc:dd:ee:01","hostname":"node1"}`); r.status != 200 {
		t.Fatalf("register: %+v", r)
	}
	hwBefore, err := os.ReadFile(filepath.Join(dir, "hardware.json"))
	if err != nil {
		t.Fatal(err)
	}
	body := func(name, content string) string {
		b, err := json.Marshal(map[string]string{"name": name, "content": content})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	put := func(name, content string) response {
		return do(t, http.MethodPut, srv.URL+"/config/template", body(name, content))
	}

	updated := strings.Replace(minimalButane, "/etc/hostname", "/etc/booty-hostname", 1)
	tpl := decodeTemplate(t, put("", updated))
	if tpl.Name != "config/ignition.yaml" || tpl.Source != templateSourceFile || tpl.Content != updated || !tpl.Writable {
		t.Fatalf("PUT must answer like GET: %+v", tpl)
	}
	onDisk, err := os.ReadFile(filepath.Join(dir, "config", "ignition.yaml"))
	if err != nil || string(onDisk) != updated {
		t.Fatalf("saved content mismatch: %q %v", onDisk, err)
	}
	r := do(t, http.MethodGet, srv.URL+"/ignition/user.json?mac=aa:bb:cc:dd:ee:01", "")
	if r.status != 200 || !strings.Contains(r.body, "/etc/booty-hostname") {
		t.Fatalf("boot path must serve the saved template: %+v", r)
	}

	tpl = decodeTemplate(t, put("config/new-host.yml", minimalButane))
	if tpl.Name != "config/new-host.yml" || tpl.Content != minimalButane {
		t.Fatalf("PUT creates new templates: %+v", tpl)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "new-host.yml")); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "config")); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tmp") {
				t.Fatalf("probe/temp file left behind: %s", e.Name())
			}
		}
	}

	r = put("", fatalButane)
	if r.status != http.StatusBadRequest {
		t.Fatalf("invalid template must be rejected: %+v", r)
	}
	var rejected struct {
		Error   string        `json:"error"`
		Entries []reportEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(r.body), &rejected); err != nil || rejected.Error != "template does not validate" || len(rejected.Entries) == 0 {
		t.Fatalf("400 body must carry the entries: %s (%v)", r.body, err)
	}
	if onDisk, _ := os.ReadFile(filepath.Join(dir, "config", "ignition.yaml")); string(onDisk) != updated {
		t.Fatal("rejected PUT must not touch the file")
	}

	assertJSONError(t, put("../escape.yaml", minimalButane), http.StatusBadRequest)
	assertJSONError(t, put("hardware.json", minimalButane), http.StatusBadRequest)
	assertJSONError(t, do(t, http.MethodPut, srv.URL+"/config/template", `{"name":`), http.StatusBadRequest)
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.yaml")); err == nil {
		t.Fatal("PUT must never write outside dataDir")
	}

	hwAfter, err := os.ReadFile(filepath.Join(dir, "hardware.json"))
	if err != nil || string(hwAfter) != string(hwBefore) {
		t.Fatalf("hardware.json must be untouched: %v", err)
	}
}

func TestConfigTemplateReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	srv, dir := newTestServer(t)
	configDir := filepath.Join(dir, "config")
	file := filepath.Join(configDir, "ignition.yaml")
	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(configDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(configDir, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.Chmod(file, 0o644); err != nil {
			t.Error(err)
		}
	})

	cfg := decodeConfig(t, do(t, http.MethodGet, srv.URL+"/config", ""))
	if cfg.Templates.Default.Writable || cfg.ReadOnlyReason == "" || !strings.Contains(cfg.ReadOnlyReason, "permission denied") {
		t.Fatalf("read-only template must be reported: %+v", cfg)
	}
	tpl := decodeTemplate(t, do(t, http.MethodGet, srv.URL+"/config/template", ""))
	if tpl.Writable || tpl.ReadOnlyReason == "" || tpl.Content != minimalButane {
		t.Fatalf("read-only template still readable: %+v", tpl)
	}

	r := do(t, http.MethodPut, srv.URL+"/config/template", `{"name":"config/ignition.yaml","content":"variant: fcos\nversion: 1.5.0\n"}`)
	if r.status != http.StatusConflict {
		t.Fatalf("PUT on a read-only template: %+v", r)
	}
	var conflict struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(r.body), &conflict); err != nil || conflict.Error != "template is read-only" || !strings.Contains(conflict.Reason, "permission denied") {
		t.Fatalf("409 body: %s (%v)", r.body, err)
	}
	if onDisk, _ := os.ReadFile(file); string(onDisk) != minimalButane {
		t.Fatal("read-only file must be untouched")
	}

	r = do(t, http.MethodPut, srv.URL+"/config/template", `{"name":"config/other.yaml","content":"variant: fcos\nversion: 1.5.0\n"}`)
	if r.status != http.StatusConflict {
		t.Fatalf("PUT of a new file into a read-only directory: %+v", r)
	}
}

// TestConfigTemplateSaveRefusesLargeDecodedContent: invalid UTF-8 decodes
// to U+FFFD (3 bytes), so a body under the 1 MiB limit can carry a template
// over it. Such a template would fail every load.
func TestConfigTemplateSaveRefusesLargeDecodedContent(t *testing.T) {
	srv, dir := newTestServer(t)
	head, err := json.Marshal(minimalButane + "# ")
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"name":"config/big.yaml","content":` + string(head[:len(head)-1]) + strings.Repeat("\xff", 400<<10) + `\n"}`
	if len(raw) > maxBodyBytes {
		t.Fatalf("body %d bytes", len(raw))
	}
	r := do(t, http.MethodPut, srv.URL+"/config/template", raw)
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "larger than 1 MiB") {
		t.Fatalf("PUT = %d %s, want 400 larger than 1 MiB", r.status, r.body)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "big.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the template was written: %v", err)
	}
}

// setRoleAndSecretSettings sets --authAdmins to an admin group and the
// Dex static user's login, --authOperators to a group (a string, as from
// BOOTY_AUTHOPERATORS) and --authViewers to nothing, and gives joinString
// and oidcClientSecret a secret and githubToken none. GET /config shows
// these settings, not the role mapping of the test's authenticator.
func setRoleAndSecretSettings(t *testing.T) {
	t.Helper()
	keys := []string{config.AuthAdmins, config.AuthOperators, config.AuthViewers, config.JoinString, config.GithubToken, config.OIDCClientSecret}
	t.Cleanup(func() {
		for _, key := range keys {
			viper.Set(key, "")
		}
	})
	viper.Set(config.AuthAdmins, []string{"admins", "user:" + dexAdminEmail})
	viper.Set(config.AuthOperators, "ops")
	viper.Set(config.AuthViewers, "")
	viper.Set(config.JoinString, "kubeadm join 10.77.0.10:6443 --token lab-join-secret")
	viper.Set(config.GithubToken, "")
	viper.Set(config.OIDCClientSecret, "lab-oidc-secret")
}

// checkConfigSettings fails unless the GET /config reply (status, body)
// shows the settings setRoleAndSecretSettings sets as its caller reads
// them: if masked, as below admin, each set role list as •••• and the
// unset one as "" (A13), else all three whole; and the secret settings
// redacted for every caller. It returns the reply's settings.
func checkConfigSettings(t *testing.T, what string, status int, body string, masked bool) []settingEntry {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("%s: GET /config = %d %s", what, status, body)
	}
	var cfg configResponse
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("%s: decode /config: %v\n%s", what, err, body)
	}
	if masked && strings.Contains(body, dexAdminEmail) {
		t.Errorf("%s: the reply holds the static user's email", what)
	}
	list := func(key, value string) settingEntry {
		if masked {
			return settingEntry{Key: key, Value: redactedValue, Redacted: true}
		}
		return settingEntry{Key: key, Value: value}
	}
	for _, want := range []settingEntry{
		list(config.AuthAdmins, "admins, user:"+dexAdminEmail),
		list(config.AuthOperators, "ops"),
		{Key: config.AuthViewers},
		{Key: config.JoinString, Value: redactedValue, Redacted: true},
		{Key: config.GithubToken, Redacted: true},
		{Key: config.OIDCClientSecret, Value: redactedValue, Redacted: true},
	} {
		if s := settingByKey(t, cfg, want.Key); s.Value != want.Value || s.Redacted != want.Redacted {
			t.Errorf("%s: %s = %q redacted %v, want %q redacted %v", what, want.Key, s.Value, s.Redacted, want.Value, want.Redacted)
		}
	}
	if strings.Contains(body, "lab-join-secret") || strings.Contains(body, "lab-oidc-secret") {
		t.Errorf("%s: the reply holds a secret setting's value", what)
	}
	return cfg.Settings
}

// TestConfigMasksRoleListsBelowAdmin: GET /config shows --authAdmins,
// --authOperators and --authViewers, which may name the Dex static user's
// email and so the admin login, only to an admin, as /auth/settings does.
// A viewer or an operator reads a set list as •••• and an unset one as ""
// (A13), and every other setting as an admin does. The secret settings
// stay redacted for every role.
func TestConfigMasksRoleListsBelowAdmin(t *testing.T) {
	e := newAuthEnv(t)
	setRoleAndSecretSettings(t)
	read := map[auth.Role][]settingEntry{}
	// A viewer reads again after the admin, and the admin after that
	// viewer: no read changes what a later caller reads.
	for _, role := range []auth.Role{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin, auth.RoleViewer, auth.RoleAdmin} {
		st, body := e.do(t, "GET", "/config", e.tokens[role], nil)
		read[role] = checkConfigSettings(t, role.String()+" GET /config", st, body, role < auth.RoleAdmin)
	}
	admin := read[auth.RoleAdmin]
	for _, role := range []auth.Role{auth.RoleViewer, auth.RoleOperator} {
		if len(read[role]) != len(admin) {
			t.Fatalf("%v GET /config lists %d settings, an admin's %d", role, len(read[role]), len(admin))
		}
		for i, s := range read[role] {
			if s != admin[i] && s.Key != config.AuthAdmins && s.Key != config.AuthOperators {
				t.Errorf("%v GET /config: %+v, an admin reads %+v", role, s, admin[i])
			}
		}
	}
}

// TestConfigShowsRoleListsWithoutAuth: with --auth=none every caller is an
// admin and reads the role lists whole.
func TestConfigShowsRoleListsWithoutAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	setRoleAndSecretSettings(t)
	r := do(t, http.MethodGet, srv.URL+"/config", "")
	checkConfigSettings(t, "GET /config without auth", r.status, r.body, false)
}

// TestConfigRequestMasksRoleListsUnlessAdmin: handleConfigRequest masks
// the role lists for a request without an identity (fails closed, as
// stateFor does) and below admin.
func TestConfigRequestMasksRoleListsUnlessAdmin(t *testing.T) {
	newTestServer(t)
	setRoleAndSecretSettings(t)
	for _, c := range []struct {
		name   string
		id     *auth.Identity
		masked bool
	}{
		{"no identity", nil, true},
		{"viewer", &auth.Identity{Role: auth.RoleViewer}, true},
		{"operator", &auth.Identity{Role: auth.RoleOperator}, true},
		{"admin", &auth.Identity{Role: auth.RoleAdmin}, false},
		{"--auth=none", auth.Anonymous(), false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/config", nil)
		if c.id != nil {
			r = r.WithContext(auth.WithIdentity(r.Context(), c.id))
		}
		rec := httptest.NewRecorder()
		handleConfigRequest(rec, r)
		checkConfigSettings(t, c.name, rec.Code, rec.Body.String(), c.masked)
	}
}
