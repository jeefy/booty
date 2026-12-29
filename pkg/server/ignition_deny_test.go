package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
)

// deniedCanary is in every file the deny tests plant. It must reach no
// response body and no log line (#192).
const deniedCanary = "denied-tree-canary"

// deniedButane is valid Butane, so before the fix a host that named it got
// its content back from /ignition/user.json.
const deniedButane = "variant: fcos\nversion: 1.5.0\nstorage:\n  files:\n    - path: /etc/canary\n      contents:\n        inline: " + deniedCanary + "\n"

// deniedIgnitionFiles are ignitionFile values config.DeniedDataPath refuses.
// Each passes config.CleanRelPath, so before the fix /register stored them.
var deniedIgnitionFiles = []string{
	"cluster/pki/ca.yaml",
	"auth/session.key",
	"platform/state.yaml",
	"local-path/pvc-1_ns_claim/config.yaml",
	"local-path",
	"registry/x.yaml",
	"bin/x.yaml",
	"libexec/x.yaml",
	"hardware.json",
	"flatcar_pin.txt",
	"config/n1.yaml.tmp",
	"./cluster//pki/ca.yaml",
	"config/../auth/session.key",
}

// writeDeniedTemplates plants deniedButane at every deniedIgnitionFiles path
// that is a plain file Booty does not own. local-path is a directory, and
// newTestServer wrote the hardware map and the pin file.
func writeDeniedTemplates(t *testing.T, dir string) {
	t.Helper()
	for _, name := range deniedIgnitionFiles {
		rel, err := config.CleanRelPath(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rel == config.LocalPathDir || rel == "hardware.json" || rel == config.FlatcarPinFile {
			continue
		}
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(deniedButane), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRegisterRefusesDeniedIgnitionFile: /register refuses an ignitionFile
// in the part of the data dir /data/, TFTP and the template editor never
// open (#192), whatever the spelling, and stores nothing.
func TestRegisterRefusesDeniedIgnitionFile(t *testing.T) {
	srv, dir := newTestServer(t)
	writeDeniedTemplates(t, dir)
	reg := func(mac, name string) response {
		return do(t, http.MethodPost, srv.URL+"/register", `{"mac":"`+mac+`","os":"flatcar","ignitionFile":"`+name+`"}`)
	}
	for _, name := range deniedIgnitionFiles {
		if r := reg("02:00:00:00:00:01", name); r.status != http.StatusBadRequest || !strings.Contains(r.body, "invalid ignitionFile") {
			t.Errorf("ignitionFile %q: %d %s, want 400 invalid ignitionFile", name, r.status, r.body)
		}
	}
	// The hardware map is denied wherever --hardwareMap points (#166).
	viper.Set(config.HardwareMap, "/hw.json")
	t.Cleanup(func() { viper.Set(config.HardwareMap, "hardware.json") })
	if r := reg("02:00:00:00:00:01", "hw.json"); r.status != http.StatusBadRequest {
		t.Errorf("ignitionFile hw.json with --hardwareMap=/hw.json: %d %s, want 400", r.status, r.body)
	}
	viper.Set(config.HardwareMap, "hardware.json")
	if n := len(hardware.Snapshot().Hosts); n != 0 {
		t.Errorf("refused registrations stored %d hosts, want 0", n)
	}
	for _, name := range []string{"config/n1.yaml", "clusters/x.yaml", "local-paths/x.yaml", "authors.yaml", "config/auth/x.yaml"} {
		if r := reg("02:00:00:00:00:02", name); r.status != http.StatusOK {
			t.Errorf("ignitionFile %q is not denied: %d %s", name, r.status, r.body)
		}
	}
}

// TestRegisterRefusesDeniedIgnitionFileUnderOIDC: the deny check is in
// validateHost, so every caller gets the 400, an admin too, and a caller
// below operator gets it before the operator check (#191) answers 403.
func TestRegisterRefusesDeniedIgnitionFileUnderOIDC(t *testing.T) {
	e := newAuthEnv(t)
	host := func(mac, file string) map[string]any {
		return map[string]any{"mac": mac, "os": "flatcar", "ignitionFile": file}
	}
	for _, c := range []struct {
		who   string
		token string
	}{
		{"no login", ""},
		{"role none", e.tokens[auth.RoleNone]},
		{"viewer", e.tokens[auth.RoleViewer]},
		{"operator", e.tokens[auth.RoleOperator]},
		{"admin", e.tokens[auth.RoleAdmin]},
	} {
		if st, body := e.do(t, http.MethodPost, "/register", c.token, host("02:00:00:00:00:42", "auth/session.key")); st != http.StatusBadRequest || !strings.Contains(body, "invalid ignitionFile") {
			t.Errorf("%s: denied ignitionFile = %d %s, want 400 invalid ignitionFile", c.who, st, body)
		}
	}
	if _, ok := hardware.Get("02:00:00:00:00:42"); ok {
		t.Error("a host with a denied ignitionFile was registered")
	}
	// A permitted ignitionFile still needs the operator role ...
	if st, body := e.do(t, http.MethodPost, "/register", "", host("02:00:00:00:00:43", "config/n1.yaml")); st != http.StatusForbidden {
		t.Errorf("no login, permitted ignitionFile = %d %s, want 403", st, body)
	}
	if st, body := e.do(t, http.MethodPost, "/register", e.tokens[auth.RoleOperator], host("02:00:00:00:00:43", "config/n1.yaml")); st != http.StatusOK {
		t.Fatalf("operator, permitted ignitionFile = %d %s, want 200", st, body)
	}
	// ... and an operator cannot point an existing host into a denied tree.
	if st, body := e.do(t, http.MethodPost, "/register", e.tokens[auth.RoleOperator], host("02:00:00:00:00:43", "config/../auth/session.key")); st != http.StatusBadRequest {
		t.Errorf("operator update to a denied ignitionFile = %d %s, want 400", st, body)
	}
	if h, _ := hardware.Get("02:00:00:00:00:43"); h == nil || h.IgnitionFile != "config/n1.yaml" {
		t.Errorf("the refused update changed the host: %+v", h)
	}
}

// TestIgnitionRefusesDeniedTemplateFromHardwareDB covers hosts saved before
// the fix and a hand-edited hardware.json: the render path refuses the
// denied path itself, before it opens the file, so a denied file that
// exists and one that does not get the same bare 500.
func TestIgnitionRefusesDeniedTemplateFromHardwareDB(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	writeDeniedTemplates(t, dir)
	logs := captureLogs(t)
	for _, h := range []hardware.Host{
		{MAC: "02:00:00:00:00:01", OS: "flatcar", IgnitionFile: "auth/session.key"},
		{MAC: "02:00:00:00:00:02", OS: "flatcar", IgnitionFile: "cluster/missing.yaml"},
		{MAC: "02:00:00:00:00:03", OS: "flatcar", IgnitionFile: "config/../platform/state.yaml"},
		{MAC: bluefinMAC, Hostname: "srv1", OS: "bluefin", IgnitionFile: "local-path/pvc-1_ns_claim/config.yaml"},
	} {
		if _, err := hardware.Put(h); err != nil {
			t.Fatal(err)
		}
	}
	const generic = `{"error":"failed to render ignition config"}`
	for _, p := range []string{
		"/ignition/user.json?mac=02:00:00:00:00:01",
		"/ignition.json?mac=02:00:00:00:00:01",
		"/ignition.json?preview=1&part=user&mac=02:00:00:00:00:01",
		"/ignition.json?preview=1&part=merged&mac=02:00:00:00:00:01",
		"/ignition/user.json?mac=02:00:00:00:00:02",
		"/ignition/user.json?mac=02:00:00:00:00:03",
		bluefinNodePath,
		bluefinNodePath + "?preview=1",
	} {
		if r := do(t, http.MethodGet, srv.URL+p, ""); r.status != http.StatusInternalServerError || strings.TrimSpace(r.body) != generic {
			t.Errorf("GET %s = %d %.300s, want 500 %s", p, r.status, r.body, generic)
		}
	}
	out := logs.String()
	if strings.Contains(out, deniedCanary) {
		t.Errorf("a denied file's content reached the log:\n%s", out)
	}
	if !strings.Contains(out, "never serves") {
		t.Errorf("the log does not say why the template was refused:\n%s", out)
	}
	// cluster/missing.yaml does not exist, and its record must say "never
	// serves" too. A check after the open would log "no such file" for it,
	// and so tell which denied files exist.
	var missing []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "mac=02:00:00:00:00:02") {
			missing = append(missing, line)
		}
	}
	if rec := strings.Join(missing, "\n"); !strings.Contains(rec, "never serves") || strings.Contains(rec, "no such file") {
		t.Errorf("the missing denied template was not refused before the open:\n%s", rec)
	}
}

// TestIgnitionRefusesDeniedGlobalTemplate: --ignitionFile goes through the
// same check, for every host without its own ignitionFile.
func TestIgnitionRefusesDeniedGlobalTemplate(t *testing.T) {
	srv, dir := newTestServer(t)
	writeDeniedTemplates(t, dir)
	viper.Set(config.IgnitionFile, "platform/state.yaml")
	t.Cleanup(func() { viper.Set(config.IgnitionFile, config.DefaultIgnitionFile) })
	register(t, srv.URL, `{"mac":"02:00:00:00:00:01","os":"flatcar"}`)
	for _, p := range []string{"/ignition/user.json?mac=02:00:00:00:00:01", "/ignition.json?mac=02:00:00:00:00:01"} {
		if r := do(t, http.MethodGet, srv.URL+p, ""); r.status != http.StatusInternalServerError || strings.Contains(r.body, deniedCanary) {
			t.Errorf("GET %s with a denied --ignitionFile = %d %.300s, want 500", p, r.status, r.body)
		}
	}
}

// TestFailedRenderLogsNoTemplateText: a template that fails to render is
// logged with its file, the error and Butane's report, never with its
// rendered text, which carries the join string (#192).
func TestFailedRenderLogsNoTemplateText(t *testing.T) {
	srv, dir := newTestServer(t)
	const secret = "0123456789secret"
	viper.Set(config.JoinString, "kubeadm join 192.0.2.1:6443 --token abcdef."+secret)
	t.Cleanup(func() { viper.Set(config.JoinString, "") })
	const canary = "template-text-canary"
	for i, tc := range []struct{ name, src string }{
		{"butane validation", "variant: fcos\nversion: 1.5.0\nstorage:\n  files:\n    - path: relative/path\n      contents:\n        inline: \"{{ .JoinString }} " + canary + "\"\n"},
		{"bad yaml", "variant: fcos\nversion: 1.5.0\nsystemd:\n  units:\n    - name: x.service\n      contents: " + canary + "\nstorage: [\n"},
		{"wrong type", "variant: fcos\nversion: 1.5.0\nstorage: files\nsystemd:\n  units:\n    - name: x.service\n      contents: " + canary + "\n"},
		{"unknown version", "variant: fcos\nversion: 9.9.9\nstorage:\n  files:\n    - path: /etc/x\n      contents:\n        inline: " + canary + "\n"},
		{"not butane", "-----BEGIN PRIVATE KEY-----\n" + canary + "\n-----END PRIVATE KEY-----\n"},
		{"template action", "variant: fcos\nversion: 1.5.0\nstorage:\n  files:\n    - path: /etc/x\n      contents:\n        inline: " + canary + " {{ .Nope }}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("config/fail-%d.yaml", i)
			mac := fmt.Sprintf("02:00:00:00:01:%02x", i)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(tc.src), 0o644); err != nil {
				t.Fatal(err)
			}
			register(t, srv.URL, `{"mac":"`+mac+`","os":"flatcar","ignitionFile":"`+name+`"}`)
			logs := captureLogs(t)
			if r := do(t, http.MethodGet, srv.URL+"/ignition/user.json?mac="+mac, ""); r.status != http.StatusInternalServerError {
				t.Fatalf("GET user.json = %d %.300s, want 500", r.status, r.body)
			}
			out := logs.String()
			for _, s := range []string{secret, canary} {
				if strings.Contains(out, s) {
					t.Errorf("%q reached the log:\n%s", s, out)
				}
			}
			if !strings.Contains(out, "Rendering ignition failed") || !strings.Contains(out, "file="+name) {
				t.Errorf("the failure is not logged with its file:\n%s", out)
			}
			if tc.name == "butane validation" && !strings.Contains(out, `msg="Butane report entry" template=`+name) {
				t.Errorf("Butane's report is not logged with the template name:\n%s", out)
			}
		})
	}
}

// TestIgnitionTemplateSizeCap: a template is read up to 1 MiB, the API body
// limit. A larger one is refused before it is read and never cached; the
// template editor reads through the same cap (#192).
func TestIgnitionTemplateSizeCap(t *testing.T) {
	srv, dir := newTestServer(t)
	const limit = 1 << 20
	write := func(name string, size int) {
		t.Helper()
		head := "variant: fcos\nversion: 1.5.0\n#"
		src := head + strings.Repeat("x", size-len(head)-1) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config/limit.yaml", limit)
	write("config/over.yaml", limit+1)
	register(t, srv.URL, `{"mac":"02:00:00:00:00:01","os":"flatcar","ignitionFile":"config/limit.yaml"}`)
	register(t, srv.URL, `{"mac":"02:00:00:00:00:02","os":"flatcar","ignitionFile":"config/over.yaml"}`)
	logs := captureLogs(t)
	if r := do(t, http.MethodGet, srv.URL+"/ignition/user.json?mac=02:00:00:00:00:01", ""); r.status != http.StatusOK {
		t.Errorf("a template of exactly 1 MiB = %d %.300s, want 200", r.status, r.body)
	}
	if r := do(t, http.MethodGet, srv.URL+"/ignition/user.json?mac=02:00:00:00:00:02", ""); r.status != http.StatusInternalServerError {
		t.Errorf("a template of 1 MiB + 1 byte = %d %.300s, want 500", r.status, r.body)
	}
	if out := logs.String(); !strings.Contains(out, "larger than 1 MiB") {
		t.Errorf("the log does not say why the template was refused:\n%.2000s", out)
	}
	templateCache.Lock()
	_, cached := templateCache.m[templateCacheKey(dir, "config/over.yaml")]
	templateCache.Unlock()
	if cached {
		t.Error("an oversize template was cached")
	}
	if r := do(t, http.MethodGet, srv.URL+"/config/template?name=config/over.yaml", ""); r.status != http.StatusInternalServerError || strings.Contains(r.body, "xxxx") {
		t.Errorf("the editor read an oversize template: %d %.300s, want 500", r.status, r.body)
	}
}
