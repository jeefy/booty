package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLocalPathVolumesAreNeverServed plants a PersistentVolume file where
// homelab hosts bootstrapped with /var/lib/booty/local-path keep their
// volumes (<dataDir>/local-path) and checks that neither /data/ nor the
// template editor reads or overwrites it (S7).
func TestLocalPathVolumesAreNeverServed(t *testing.T) {
	srv, dir := newTestServer(t)
	const rel = "local-path/pvc-1_gitea_gitea-data/config.yaml"
	const secret = "variant: fcos\nversion: 1.5.0\n# pv-canary-secret\n"
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/data/" + rel, "/data/local-path", "/data/local-path/", "/data/./" + rel, "/data/config/../" + rel} {
		r := do(t, http.MethodGet, srv.URL+path, "")
		if r.status != http.StatusNotFound || strings.Contains(r.body, "pv-canary-secret") {
			t.Errorf("GET %s: status %d body %q, want 404 without the volume's content", path, r.status, r.body)
		}
	}

	r := do(t, http.MethodGet, srv.URL+"/config/template?name="+rel, "")
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "not a template") || strings.Contains(r.body, "pv-canary-secret") {
		t.Errorf("GET /config/template?name=%s: status %d body %q, want 400 \"not a template\"", rel, r.status, r.body)
	}

	body, err := json.Marshal(map[string]string{"name": rel, "content": minimalButane})
	if err != nil {
		t.Fatal(err)
	}
	r = do(t, http.MethodPut, srv.URL+"/config/template", string(body))
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "not a template") {
		t.Errorf("PUT /config/template %s: status %d body %q, want 400 \"not a template\"", rel, r.status, r.body)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != secret {
		t.Errorf("the volume file changed: %q, %v", got, err)
	}
}
