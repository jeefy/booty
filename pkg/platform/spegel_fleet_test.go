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

	"github.com/jeefy/booty/pkg/gitea"
)

// An upgraded solo install still has the Spegel files in Git. The next
// config sync prunes the Application but keeps the values file the chart's
// PostDelete cleanup hook renders from; promote renders both again
// (#184).
func TestSpegelFollowsPromoteThroughGitOpsSync(t *testing.T) {
	const app, values = "argocd-apps/spegel.yaml", "spegel/values.yaml"
	var mu sync.Mutex
	files := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const contents = "/api/v1/repos/homelab/homelab/contents"
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, contents+"/"):
			p := strings.TrimPrefix(r.URL.Path, contents+"/")
			raw, ok := files[p]
			if !ok {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path": p, "sha": "sha-" + p, "content": base64.StdEncoding.EncodeToString(raw),
			})
		case r.Method == http.MethodPost && r.URL.Path == contents:
			var req struct {
				Files []struct{ Operation, Path, Content string } `json:"files"`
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
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "c"}})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("pat"); err != nil {
		t.Fatal(err)
	}
	// What a release that rendered Spegel in solo left in Git. Its values
	// differ from this release's render, so promote must update them.
	old := DefaultState(ModeFleet, "192.0.2.10")
	oldFiles := RenderAddonFiles(DefaultGiteaInternalURL+"/homelab/homelab.git", old)
	oldFiles[values] = []byte("# Spegel values of an older release\n" + string(oldFiles[values]))
	baseline := map[string]string{}
	for _, p := range []string{app, values} {
		files[p] = oldFiles[p]
		baseline[p] = gitea.ContentHash(oldFiles[p])
	}
	if err := pm.SaveGitOpsBaseline(baseline); err != nil {
		t.Fatal(err)
	}
	cfg := BootstrapConfig{Manager: pm, GiteaExternalURL: srv.URL, BootyURL: "http://192.0.2.10:8080"}
	present := func() (bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		_, a := files[app]
		_, v := files[values]
		return a, v
	}

	if err := SyncConfigToGitOps(context.Background(), cfg, "solo sync"); err != nil {
		t.Fatalf("solo SyncConfigToGitOps: %v", err)
	}
	if a, v := present(); a || !v {
		t.Fatalf("after solo sync: %s present=%v (want false), %s present=%v (want true)", app, a, values, v)
	}

	if _, err := pm.Promote(PromoteRequest{Confirm: true, Endpoint: "192.0.2.10"}); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if err := SyncConfigToGitOps(context.Background(), cfg, "promote"); err != nil {
		t.Fatalf("fleet SyncConfigToGitOps: %v", err)
	}
	if a, v := present(); !a || !v {
		t.Fatalf("after promote sync: %s present=%v, %s present=%v, want both", app, a, values, v)
	}
	mu.Lock()
	got, gotValues := string(files[app]), string(files[values])
	mu.Unlock()
	if !strings.Contains(got, "resources-finalizer.argocd.argoproj.io") {
		t.Errorf("promoted spegel Application lost its cascade finalizer:\n%s", got)
	}
	want := string(RenderAddonFiles(DefaultGiteaInternalURL+"/homelab/homelab.git", pm.State())[values])
	if want == "" || gotValues != want {
		t.Errorf("after promote sync %s =\n%s\nwant this release's render:\n%s", values, gotValues, want)
	}
}

// Promote deploys Spegel, which stays Progressing until a second node joins,
// so the promote warnings say so while Spegel is enabled (#184).
func TestPromoteWarnsSpegelWaitsForAJoin(t *testing.T) {
	pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	spegel := func() bool {
		for _, w := range pm.PromoteWarnings(PromoteRequest{}) {
			if strings.Contains(w, "Spegel") && strings.Contains(w, "until the first node joins") {
				return true
			}
		}
		return false
	}
	if !spegel() {
		t.Errorf("PromoteWarnings lacks the Spegel warning: %q", pm.PromoteWarnings(PromoteRequest{}))
	}
	if _, err := pm.UpdateConfig(func(s *State) error { s.Addons.Spegel.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if spegel() {
		t.Errorf("PromoteWarnings warns about a disabled Spegel: %q", pm.PromoteWarnings(PromoteRequest{}))
	}
}
