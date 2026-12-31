package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

// pruneRepo is a fake Gitea holding the files of homelab/homelab. It
// answers the two calls SyncConfigToGitOps makes, GET contents/<path> and
// POST contents, and records the message of every commit.
type pruneRepo struct {
	mu       sync.Mutex
	files    map[string][]byte
	messages []string
}

func newPruneRepo(t *testing.T) (*pruneRepo, string) {
	t.Helper()
	g := &pruneRepo{files: map[string][]byte{}}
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
				Message string `json:"message"`
				Files   []struct {
					Operation string `json:"operation"`
					Path      string `json:"path"`
					Content   string `json:"content"`
				} `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			g.messages = append(g.messages, req.Message)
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

func (g *pruneRepo) has(p string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.files[p]
	return ok
}

// commits counts the commits with message msg.
func (g *pruneRepo) commits(msg string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, m := range g.messages {
		if m == msg {
			n++
		}
	}
	return n
}

// TestPlatformConfigStartsOnePruneWaiter drives F22's waiter through POST
// /platform/config. Disabling fleet while its Argo CD Application exists
// keeps flightctl/values.yaml in Git and starts one waiter, however many
// config changes follow. The waiter prunes the file once the Application
// is gone, in one commit. No waiter starts before Gitea is seeded, or once
// nothing is waiting.
func TestPlatformConfigStartsOnePruneWaiter(t *testing.T) {
	ctx := context.Background()
	repo, giteaURL := newPruneRepo(t)
	t.Setenv("BOOTY_GITEA_URL", giteaURL)
	api, client, _ := fake.New(t)
	const app = "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/flightctl"
	api.Set(app, []byte(`{"kind":"Application","metadata":{"name":"flightctl","deletionTimestamp":"2026-12-25T10:00:00Z"}}`))
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	enableFleet := func(s *platform.State) error {
		s.Networking.Exposure, s.Networking.Domain = platform.ExposureCustom, "lab.booty.test"
		s.Addons = platform.DefaultAddonsConfig(platform.ModeSolo)
		s.Addons.Dex = platform.DexConfig{Enabled: true, BootyURL: "https://booty.lab.booty.test", AdminEmail: "admin@lab.booty.test", AdminPasswordHash: "$2y$10$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz01234"}
		s.Addons.Fleet = platform.FleetConfig{Enabled: true}
		return nil
	}
	if _, err := pm.UpdateConfig(enableFleet); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Options{Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})
	t.Cleanup(func() { setAutopilot(nil) })
	s := cur()
	// Each waiter reports its start, then polls every 10ms.
	started := make(chan struct{}, 8)
	s.pruneWait = func(wctx context.Context, cfg platform.BootstrapConfig) error {
		started <- struct{}{}
		return platform.PruneAfterAppDeletion(wctx, cfg, 10*time.Millisecond, 10*time.Second)
	}
	const disable = `{"addons":{"fleet":{"enabled":false}}}`
	post := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(disable)))
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"warnings"`) {
			t.Fatalf("POST /platform/config %s = %d: %s", disable, rec.Code, rec.Body.String())
		}
	}

	// Before Gitea is seeded there is nothing to prune.
	post()
	if s.pruneWaiting.Load() {
		t.Fatal("a waiter started before Gitea is seeded")
	}

	// Seed Gitea with fleet enabled, then disable it twice while Argo CD
	// still has the Application.
	if err := pm.SaveGiteaToken("gitea-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(enableFleet); err != nil {
		t.Fatal(err)
	}
	if err := platform.SyncConfigToGitOps(ctx, platform.BootstrapConfig{Manager: pm, GiteaExternalURL: giteaURL}, "enable"); err != nil {
		t.Fatal(err)
	}
	post()
	post()
	if !s.pruneWaiting.Load() {
		t.Fatal("no waiter runs after disabling fleet while its Application exists")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not start")
	}
	if repo.has("argocd-apps/flightctl.yaml") || !repo.has("flightctl/values.yaml") {
		t.Errorf("Application in Git %v, values %v: want the Application deleted and the values kept while it exists", repo.has("argocd-apps/flightctl.yaml"), repo.has("flightctl/values.yaml"))
	}

	// Argo CD finishes the deletion: the waiter prunes the values.
	if err := client.DeleteResource(ctx, app); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.pruneWaiting.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s.pruneWaiting.Load() {
		t.Fatal("the waiter still runs 10s after the Application is gone")
	}
	for _, f := range []string{"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml"} {
		if repo.has(f) {
			t.Errorf("%s is still in Git after the waiter saw the Application gone", f)
		}
	}
	if n := repo.commits("chore(booty): prune the files of deleted addons"); n != 1 {
		t.Errorf("%d prune commits, want 1", n)
	}

	// Nothing waits any more, so a later change starts no waiter.
	post()
	if s.pruneWaiting.Load() {
		t.Error("a waiter started with nothing to wait for")
	}
	select {
	case <-started:
		t.Error("a second waiter started")
	case <-time.After(100 * time.Millisecond):
	}
}

// A shutdown cancels the waiter's context. That is not a failed prune, so
// only a real error is logged as one.
func TestPruneWaiterLogsOnlyRealFailures(t *testing.T) {
	api, client, _ := fake.New(t)
	api.Set("/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/flightctl", []byte(`{"kind":"Application","metadata":{"name":"flightctl","deletionTimestamp":"2026-12-25T10:00:00Z"}}`))
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(func(s *platform.State) error {
		s.Addons = platform.DefaultAddonsConfig(platform.ModeSolo)
		s.Addons.Fleet.Enabled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("gitea-token"); err != nil {
		t.Fatal(err)
	}
	NewHandler(Options{Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})
	t.Cleanup(func() { setAutopilot(nil) })
	s := cur()
	const failed = "Pruning the GitOps files of deleted addons failed"
	for _, tc := range []struct {
		err    error
		logged bool
	}{
		{context.Canceled, false},
		{fmt.Errorf("syncing: %w", context.Canceled), false},
		{errors.New("gitea answered 500"), true},
	} {
		logs := captureLogs(t)
		s.pruneWait = func(context.Context, platform.BootstrapConfig) error { return tc.err }
		s.pruneAfterAppDeletion(platform.BootstrapConfig{Manager: pm, K8s: client})
		deadline := time.Now().Add(5 * time.Second)
		for s.pruneWaiting.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if s.pruneWaiting.Load() {
			t.Fatalf("the waiter returning %v still runs after 5s", tc.err)
		}
		if got := strings.Contains(logs.String(), failed); got != tc.logged {
			t.Errorf("waiter returning %v: logged %q = %v, want %v; logs:\n%s", tc.err, failed, got, tc.logged, logs)
		}
	}
}

// Promote's GitOps sync prunes the files a disabled addon's delete hook
// needed once its Application is gone: the sync asks the cluster, so it
// needs promote's Kubernetes client.
func TestPromotePrunesHookFilesOnceTheAppIsGone(t *testing.T) {
	repo, giteaURL := newPruneRepo(t)
	t.Setenv("BOOTY_GITEA_URL", giteaURL)
	// No fixture: the flightctl Application answers 404.
	_, client, _ := fake.New(t)
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "10.77.0.10")
	if err != nil {
		t.Fatal(err)
	}
	// Initialized, with fleet disabled explicitly, so the fleet-mode
	// defaults do not enable it after the promote.
	if _, err := pm.UpdateConfig(func(s *platform.State) error {
		s.Addons = platform.DefaultAddonsConfig(platform.ModeSolo)
		s.Addons.Fleet.Enabled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("gitea-token"); err != nil {
		t.Fatal(err)
	}
	const values = "flightctl/values.yaml"
	repo.mu.Lock()
	repo.files[values] = []byte("# flightctl values a fleet once used\n")
	repo.mu.Unlock()
	h := NewHandler(Options{Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})
	t.Cleanup(func() { setAutopilot(nil) })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/promote", strings.NewReader(`{"confirm":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /platform/promote = %d: %s", rec.Code, rec.Body.String())
	}
	if n := repo.commits("chore(booty): promote platform from solo to fleet"); n != 1 {
		t.Fatalf("%d promote commits, want 1", n)
	}
	if repo.has(values) {
		t.Errorf("%s is still in Git after promote's sync, though the flightctl Application is gone", values)
	}
}
