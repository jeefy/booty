package platform

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

// gitopsRepo is a fake Gitea holding the files of homelab/homelab. It
// answers the two calls SyncConfigToGitOps makes: GET contents/<path> and
// POST contents (one commit of creates, updates and deletes).
type gitopsRepo struct {
	mu    sync.Mutex
	files map[string][]byte
}

func newGitOpsRepo(t *testing.T) (*gitopsRepo, string) {
	t.Helper()
	g := &gitopsRepo{files: map[string][]byte{}}
	const contents = "/api/v1/repos/homelab/homelab/contents"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, contents+"/"):
			p := strings.TrimPrefix(r.URL.Path, contents+"/")
			raw, ok := g.files[p]
			if !ok {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"path": p, "sha": "sha-" + p, "content": base64.StdEncoding.EncodeToString(raw)})
		case r.Method == http.MethodPost && r.URL.Path == contents:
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
					delete(g.files, f.Path)
					continue
				}
				g.files[f.Path], _ = base64.StdEncoding.DecodeString(f.Content)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "commit-sha"}})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return g, srv.URL
}

func (g *gitopsRepo) has(p string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.files[p]
	return ok
}

// content returns the committed content of p, and whether p exists.
func (g *gitopsRepo) content(p string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	raw, ok := g.files[p]
	return string(raw), ok
}

// argoAppPath is where the fake API serves the Argo CD Application app.
func argoAppPath(app string) string {
	return "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/" + app
}

// disabledWhileAppsExist syncs a fleet-mode platform with fleet and spegel
// enabled to a fake Gitea, then disables both and syncs again while the
// cluster still has their Argo CD Applications (Argo CD is running their
// post-delete hooks). Spegel renders only in fleet mode, so the platform
// is promoted first.
func disabledWhileAppsExist(t *testing.T) (*gitopsRepo, *k8s.Client, BootstrapConfig) {
	t.Helper()
	ctx := context.Background()
	repo, giteaURL := newGitOpsRepo(t)
	api, client, _ := fake.New(t)
	pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.Promote(PromoteRequest{Confirm: true, Endpoint: "192.0.2.10"}); err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("gitea-token"); err != nil {
		t.Fatal(err)
	}
	on := fleetState()
	if _, err := pm.UpdateConfig(func(s *State) error { s.Networking, s.Addons = on.Networking, on.Addons; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg := BootstrapConfig{Manager: pm, K8s: client, GiteaExternalURL: giteaURL}
	if err := SyncConfigToGitOps(ctx, cfg, "enable"); err != nil {
		t.Fatal(err)
	}
	for _, f := range append(append([]string{}, fleetFiles...), "argocd-apps/spegel.yaml", "spegel/values.yaml") {
		if !repo.has(f) {
			t.Fatalf("the enable sync did not write %s", f)
		}
	}
	for _, app := range []string{"flightctl", "spegel"} {
		api.Set(argoAppPath(app), []byte(`{"kind":"Application","metadata":{"name":"`+app+`","deletionTimestamp":"2026-12-25T10:00:00Z"}}`))
	}
	if _, err := pm.UpdateConfig(func(s *State) error { s.Addons.Fleet.Enabled, s.Addons.Spegel.Enabled = false, false; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := SyncConfigToGitOps(ctx, cfg, "disable"); err != nil {
		t.Fatal(err)
	}
	return repo, client, cfg
}

func TestDisableFleetKeepsValuesWhileAppExists(t *testing.T) {
	repo, client, cfg := disabledWhileAppsExist(t)
	for _, f := range []string{"argocd-apps/flightctl.yaml", "envoy-gateway/routes/flightctl.yaml", "argocd-apps/spegel.yaml"} {
		if repo.has(f) {
			t.Errorf("%s is still in Git after the disable", f)
		}
	}
	for _, f := range []string{"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml", "spegel/values.yaml"} {
		if !repo.has(f) {
			t.Errorf("%s was pruned while its Application exists: Argo CD renders the sources again to run the chart's post-delete hook, and the deletion sticks", f)
		}
	}

	ctx := context.Background()
	for _, app := range []string{"flightctl", "spegel"} {
		if err := client.DeleteResource(ctx, argoAppPath(app)); err != nil {
			t.Fatal(err)
		}
	}
	if err := SyncConfigToGitOps(ctx, cfg, "after the Applications are gone"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml", "spegel/values.yaml"} {
		if repo.has(f) {
			t.Errorf("%s is still in Git after its Application is gone", f)
		}
	}
}

func TestPruneAfterAppDeletion(t *testing.T) {
	repo, client, cfg := disabledWhileAppsExist(t)
	ctx := context.Background()
	err := PruneAfterAppDeletion(ctx, cfg, 5*time.Millisecond, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "flightctl, spegel") {
		t.Errorf("PruneAfterAppDeletion with both Applications in the cluster = %v, want a timeout naming flightctl, spegel", err)
	}
	if !repo.has("flightctl/values.yaml") || !repo.has("spegel/values.yaml") {
		t.Fatal("the waiter pruned values while the Applications exist")
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		for _, app := range []string{"flightctl", "spegel"} {
			_ = client.DeleteResource(ctx, argoAppPath(app))
		}
	}()
	if err := PruneAfterAppDeletion(ctx, cfg, 5*time.Millisecond, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml", "spegel/values.yaml"} {
		if repo.has(f) {
			t.Errorf("%s is still in Git after the waiter saw its Application gone", f)
		}
	}
}

// An API error is not a deleted Application: the waiter keeps the files,
// and its timeout names the error, not only Argo CD.
func TestPruneAfterAppDeletionReportsAPIErrors(t *testing.T) {
	repo, _, cfg := disabledWhileAppsExist(t)
	api, client, _ := fake.New(t)
	api.Fail = http.StatusInternalServerError
	cfg.K8s = client
	err := PruneAfterAppDeletion(context.Background(), cfg, 5*time.Millisecond, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "still waiting for Argo CD to delete flightctl, spegel (the last check failed: ") || !strings.Contains(err.Error(), "scripted failure") {
		t.Errorf("PruneAfterAppDeletion with the API answering 500 = %v, want a timeout naming flightctl, spegel and the 500's message", err)
	}
	for _, f := range []string{"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml", "spegel/values.yaml"} {
		if !repo.has(f) {
			t.Errorf("the waiter pruned %s while the API answers 500", f)
		}
	}
}
