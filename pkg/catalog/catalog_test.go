package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

func TestArtifactHubSearchAndDetailCache(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/api/v1/packages/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"packages": []map[string]any{
					{
						"package_id":      "pkg-1",
						"name":            "jellyfin",
						"normalized_name": "jellyfin",
						"description":     "Media server",
						"version":         "2.3.0",
						"stars":           42,
						"repository":      map[string]any{"name": "jellyfin", "url": "https://jellyfin.github.io/jellyfin-helm", "verified_publisher": true},
					},
				},
			})
		case "/api/v1/packages/helm/jellyfin/jellyfin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"package_id":         "pkg-1",
				"name":               "jellyfin",
				"normalized_name":    "jellyfin",
				"version":            "2.3.0",
				"readme":             "# Jellyfin",
				"available_versions": []map[string]any{{"version": "2.3.0"}, {"version": "2.2.0"}},
				"repository":         map[string]any{"name": "jellyfin", "url": "https://jellyfin.github.io/jellyfin-helm"},
			})
		case "/api/v1/packages/pkg-1/2.3.0/values":
			_, _ = w.Write([]byte("replicaCount: 1\n"))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ah := NewArtifactHubClient(srv.URL)
	res, err := ah.Search(context.Background(), "jellyfin", 10, 0)
	if err != nil || len(res) != 1 || res[0].Name != "jellyfin" {
		t.Fatalf("Search() = %+v, %v", res, err)
	}
	// Second search hits cache.
	if _, err := ah.Search(context.Background(), "jellyfin", 10, 0); err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Fatalf("expected cached search (hits=%d)", hits)
	}

	det, err := ah.GetDetail(context.Background(), "jellyfin", "jellyfin")
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if det.DefaultValues != "replicaCount: 1\n" || len(det.Versions) != 2 {
		t.Fatalf("unexpected detail: %+v", det)
	}
}

func TestHelmIndexParsingAndValidation(t *testing.T) {
	raw := `apiVersion: v1
entries:
  homepage:
    - name: homepage
      version: 2.0.1
      appVersion: 0.10.9
      description: Dashboard
    - name: homepage
      version: 2.0.0
`
	charts, err := ParseHelmIndex([]byte(raw))
	if err != nil {
		t.Fatalf("ParseHelmIndex: %v", err)
	}
	if len(charts) != 1 || charts[0].Latest != "2.0.1" || len(charts[0].Versions) != 2 {
		t.Fatalf("unexpected charts: %+v", charts)
	}
	if oci, _, err := ValidateHelmRepoURL("oci://ghcr.io/immich-app/immich-charts"); err != nil || !oci {
		t.Fatalf("expected oci URL valid, got oci=%v err=%v", oci, err)
	}
	if _, _, err := ValidateHelmRepoURL("ftp://invalid.example"); err == nil {
		t.Fatalf("expected ftp scheme to fail")
	}
}

func TestAppLifecycleInstallUpdateUninstallAndSecrets(t *testing.T) {
	_, k8sClient, _ := fake.New(t)
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("tok"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	files := map[string][]byte{}
	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/"):
			p := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/")
			raw, ok := files[p]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path":    p,
				"sha":     "sha-" + p,
				"content": base64.StdEncoding.EncodeToString(raw),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			var req struct {
				Files []struct {
					Operation string `json:"operation"`
					Path      string `json:"path"`
					Content   string `json:"content"`
				} `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, f := range req.Files {
				if f.Operation == "delete" {
					delete(files, f.Path)
					continue
				}
				raw, _ := base64.StdEncoding.DecodeString(f.Content)
				files[f.Path] = raw
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "commit-1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer giteaSrv.Close()

	mgr, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	mgr.GiteaURL = giteaSrv.URL

	// Install curated preset with exposure enabled.
	app, err := mgr.Install(context.Background(), InstallRequest{
		PresetID: "homepage",
		Expose:   true,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if app.Hostname != "home.192.168.50.10.nip.io" {
		t.Fatalf("hostname = %q, want home.192.168.50.10.nip.io", app.Hostname)
	}
	for _, want := range []string{"argocd-apps/homepage.yaml", "apps/homepage/values.yaml", "envoy-gateway/routes/homepage.yaml"} {
		if _, ok := files[want]; !ok {
			t.Fatalf("expected committed file %q", want)
		}
	}

	// Write a Secret directly to K8s (never committed to Git).
	if err := mgr.UpsertAppSecret(context.Background(), k8sClient, "homepage", "homepage-secrets", map[string]string{
		"API_KEY": "super-secret-value",
	}); err != nil {
		t.Fatalf("UpsertAppSecret: %v", err)
	}
	sec, err := k8sClient.GetSecret(context.Background(), "homepage", "homepage-secrets")
	if err != nil || string(sec.Data["API_KEY"]) != "super-secret-value" {
		t.Fatalf("secret mismatch: %+v, %v", sec, err)
	}
	for p, raw := range files {
		if strings.Contains(string(raw), "super-secret-value") {
			t.Fatalf("secret leaked into Git file %s", p)
		}
	}

	// Update values and disable expose (should delete HTTPRoute).
	expose := false
	vals := "replicaCount: 2\n"
	if _, err := mgr.Update(context.Background(), "homepage", UpdateRequest{
		Version:    "2.1.0",
		ValuesYAML: &vals,
		Expose:     &expose,
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, ok := files["envoy-gateway/routes/homepage.yaml"]; ok {
		t.Fatalf("expected HTTPRoute to be deleted when expose=false")
	}

	// Uninstall cleans up remaining Git files.
	if err := mgr.Uninstall(context.Background(), "homepage"); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("expected all app Git files removed after uninstall, remaining: %v", files)
	}
}

func TestCuratedReposAndOCIRendering(t *testing.T) {
	for _, p := range CuratedCatalog() {
		if strings.Contains(p.RepoURL, "k8s-at-home.com") {
			t.Errorf("curated preset %q still points to defunct k8s-at-home.com: %s", p.ID, p.RepoURL)
		}
	}

	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := Open(t.TempDir(), pm)
	if err != nil {
		t.Fatal(err)
	}
	// OCI repoURL ending with /<chart> must NOT duplicate chart name.
	app := InstalledApp{
		Name:      "immich",
		Namespace: "immich",
		RepoURL:   "oci://ghcr.io/immich-app/immich-charts/immich",
		Chart:     "immich",
		Version:   "0.9.3",
	}
	rendered := mgr.RenderAppFiles(app)
	appYAML := string(rendered["argocd-apps/immich.yaml"])
	if strings.Contains(appYAML, "immich-charts/immich") {
		t.Fatalf("OCI repoURL duplicated chart name:\n%s", appYAML)
	}
	if !strings.Contains(appYAML, `repoURL: "ghcr.io/immich-app/immich-charts"`) || !strings.Contains(appYAML, `chart: "immich"`) {
		t.Fatalf("unexpected OCI Argo CD Application:\n%s", appYAML)
	}
}
