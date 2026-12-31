package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/hardware"
)

// plantDeniedAliases adds to newTestServer's data dir files in denied trees,
// each holding deniedCanary, and names that reach them, the hardware map or
// the pin file under another spelling (A14). A filesystem that folds case or
// normalizes names makes such aliases itself; here a symlink stands in for
// the alias of a directory and a hard link for that of a file. Every alias
// exists, so before the fix /data/ served it. Booty's own release links and
// a symlink to a plain file stay servable. On a filesystem that ignores
// letter case, where AUTH cannot sit next to auth, the test is skipped.
func plantDeniedAliases(t *testing.T, dir string) {
	t.Helper()
	for name, content := range map[string]string{
		"auth/session.key":   deniedCanary,
		"cluster/pki/ca.key": deniedCanary,
		"cluster/k0s.yaml":   deniedButane,
		"plain.txt":          "plain",
		"releases/v1/kernel": "KERNEL",
		"x.TMP":              deniedCanary,
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "AUTH")); err == nil {
		t.Skip("the data dir's filesystem ignores letter case")
	}
	for link, target := range map[string]string{
		"AUTH":                     "auth",               // a case alias
		"CLUSTER":                  "cluster",            // a case alias
		"clu\u017Fter":             "cluster",            // U+017F folds to s
		"\uff41\uff55\uff54\uff48": "auth",               // fullwidth "auth": an NFKC alias
		"kube":                     "cluster",            // a symlink to a denied tree
		"pki":                      "cluster/pki",        // a symlink into a denied tree
		"ca.pem":                   "cluster/pki/ca.key", // a symlink to a file in one
		"k0s.yaml":                 "cluster/k0s.yaml",
		"linked.txt":               "plain.txt",
		"upload.bin":               "x.TMP", // a symlink to a temp file
		"releases/current":         "v1",
	} {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"HARDWARE.JSON":   "hardware.json", // a case alias of a file
		"hw-alias.json":   "hardware.json", // another name of the same file
		"FLATCAR_PIN.TXT": "flatcar_pin.txt",
		"pin-alias.txt":   "flatcar_pin.txt",
	} {
		if err := os.Link(filepath.Join(dir, target), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
}

// deniedAliasPaths are data-dir paths that reach a denied file through an
// alias plantDeniedAliases makes, URL-escaped.
var deniedAliasPaths = []string{
	"AUTH/session.key",
	"CLUSTER/pki/ca.key",
	url.PathEscape("clu\u017Fter") + "/pki/ca.key",
	url.PathEscape("\uff41\uff55\uff54\uff48") + "/session.key",
	"kube/pki/ca.key",
	"pki/ca.key",
	"ca.pem",
	"k0s.yaml",
	"HARDWARE.JSON",
	"hw-alias.json",
	"FLATCAR_PIN.TXT",
	"pin-alias.txt",
	"x.TMP",
	"upload.bin",
}

// TestDataHandlerDeniesAliases: /data/ refuses a denied file under each
// alias, by its folded name or because it resolves to a denied tree or
// file (A14), with the 404 of any denied path. Symlinks that stay out of
// the denied trees are still served.
func TestDataHandlerDeniesAliases(t *testing.T) {
	srv, dir := newTestServer(t)
	plantDeniedAliases(t, dir)
	for _, p := range deniedAliasPaths {
		r := do(t, http.MethodGet, srv.URL+"/data/"+p, "")
		if r.status != http.StatusNotFound || strings.Contains(r.body, deniedCanary) {
			t.Errorf("GET /data/%s = %d, canary in the body %v, want 404", p, r.status, strings.Contains(r.body, deniedCanary))
		}
	}
	for p, want := range map[string]string{
		"plain.txt":               "plain",
		"linked.txt":              "plain",
		"releases/current/kernel": "KERNEL",
	} {
		if r := do(t, http.MethodGet, srv.URL+"/data/"+p, ""); r.status != http.StatusOK || r.body != want {
			t.Errorf("GET /data/%s = %d %q, want 200 %q", p, r.status, r.body, want)
		}
	}
}

// deniedAliasTemplates are template names that reach cluster/k0s.yaml
// through an alias plantDeniedAliases makes.
var deniedAliasTemplates = []string{"CLUSTER/k0s.yaml", "clu\u017Fter/k0s.yaml", "kube/k0s.yaml", "k0s.yaml"}

// TestConfigTemplateDeniesAliases: the template editor neither reads nor
// writes a denied file under an alias (A14), with the 400 of any denied
// template name, and does not create a file in a denied tree.
func TestConfigTemplateDeniesAliases(t *testing.T) {
	srv, dir := newTestServer(t)
	plantDeniedAliases(t, dir)
	for _, name := range deniedAliasTemplates {
		r := do(t, http.MethodGet, srv.URL+"/config/template?name="+url.QueryEscape(name), "")
		if r.status != http.StatusBadRequest || strings.Contains(r.body, deniedCanary) {
			t.Errorf("GET /config/template?name=%s = %d, canary in the body %v, want 400", name, r.status, strings.Contains(r.body, deniedCanary))
		}
	}
	put := func(name string) response {
		b, err := json.Marshal(map[string]string{"name": name, "content": minimalButane})
		if err != nil {
			t.Fatal(err)
		}
		return do(t, http.MethodPut, srv.URL+"/config/template", string(b))
	}
	for _, name := range append(deniedAliasTemplates, "\uff41\uff55\uff54\uff48/new.yaml", "AUTH/new.yaml") {
		if r := put(name); r.status != http.StatusBadRequest {
			t.Errorf("PUT /config/template %s = %d, want 400", name, r.status)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cluster", "k0s.yaml")); err != nil || string(b) != deniedButane {
		t.Errorf("a PUT changed cluster/k0s.yaml (%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "auth", "new.yaml")); err == nil {
		t.Error("a PUT created auth/new.yaml")
	}
}

// TestRegisterRefusesAliasIgnitionFile: /register refuses an ignitionFile
// that reaches a denied file under an alias (A14), as it refuses the
// denied name itself, and stores nothing.
func TestRegisterRefusesAliasIgnitionFile(t *testing.T) {
	srv, dir := newTestServer(t)
	plantDeniedAliases(t, dir)
	for _, name := range deniedAliasTemplates {
		b, err := json.Marshal(map[string]string{"mac": "02:00:00:00:00:01", "os": "flatcar", "ignitionFile": name})
		if err != nil {
			t.Fatal(err)
		}
		if r := do(t, http.MethodPost, srv.URL+"/register", string(b)); r.status != http.StatusBadRequest || !strings.Contains(r.body, "invalid ignitionFile") {
			t.Errorf("ignitionFile %q: %d %.80s, want 400 invalid ignitionFile", name, r.status, r.body)
		}
	}
	if n := len(hardware.Snapshot().Hosts); n != 0 {
		t.Errorf("refused registrations stored %d hosts, want 0", n)
	}
}

// TestIgnitionRefusesAliasTemplate: a host saved with an ignitionFile that
// reaches a denied file under an alias (a hardware map from before the fix,
// or an alias made later) gets the bare 500 of any denied template, and the
// file's content reaches neither the reply nor the log (A14).
func TestIgnitionRefusesAliasTemplate(t *testing.T) {
	srv, dir := newTestServer(t)
	plantDeniedAliases(t, dir)
	logs := captureLogs(t)
	for i, name := range deniedAliasTemplates {
		mac := fmt.Sprintf("02:00:00:00:00:%02x", i+1)
		if _, err := hardware.Put(hardware.Host{MAC: mac, OS: "flatcar", IgnitionFile: name}); err != nil {
			t.Fatal(err)
		}
		r := do(t, http.MethodGet, srv.URL+"/ignition/user.json?mac="+mac, "")
		if r.status != http.StatusInternalServerError || strings.Contains(r.body, deniedCanary) {
			t.Errorf("ignitionFile %q: GET user.json = %d, canary in the body %v, want 500", name, r.status, strings.Contains(r.body, deniedCanary))
		}
	}
	out := logs.String()
	if strings.Contains(out, deniedCanary) {
		t.Error("a denied file's content reached the log")
	}
	if n := strings.Count(out, "never serves"); n < len(deniedAliasTemplates) {
		t.Errorf("the log says %d times why a template was refused, want %d", n, len(deniedAliasTemplates))
	}
}
