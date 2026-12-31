package platform

import (
	"context"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/gitea"
)

// An upgraded solo install still has the Spegel files in Git. The next
// config sync prunes the Application but keeps the values file the chart's
// PostDelete cleanup hook renders from; promote renders both again
// (#184).
func TestSpegelFollowsPromoteThroughGitOpsSync(t *testing.T) {
	const app, values = "argocd-apps/spegel.yaml", "spegel/values.yaml"
	repo, giteaURL := newGitOpsRepo(t)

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
	repo.mu.Lock()
	for _, p := range []string{app, values} {
		repo.files[p] = oldFiles[p]
		baseline[p] = gitea.ContentHash(oldFiles[p])
	}
	repo.mu.Unlock()
	if err := pm.SaveGitOpsBaseline(baseline); err != nil {
		t.Fatal(err)
	}
	cfg := BootstrapConfig{Manager: pm, GiteaExternalURL: giteaURL, BootyURL: "http://192.0.2.10:8080"}
	present := func() (bool, bool) {
		return repo.has(app), repo.has(values)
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
	got, _ := repo.content(app)
	gotValues, _ := repo.content(values)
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
	// spegel returns pm's Spegel promote warning for req, or "".
	spegel := func(pm *Manager, req PromoteRequest) string {
		for _, w := range pm.PromoteWarnings(req) {
			if strings.Contains(w, "Spegel") && strings.Contains(w, "until the first node joins") {
				return w
			}
		}
		return ""
	}
	pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if spegel(pm, PromoteRequest{}) == "" {
		t.Errorf("PromoteWarnings lacks the Spegel warning: %q", pm.PromoteWarnings(PromoteRequest{}))
	}
	if _, err := pm.UpdateConfig(func(s *State) error { s.Addons.Spegel.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if w := spegel(pm, PromoteRequest{}); w != "" {
		t.Errorf("PromoteWarnings warns about a disabled Spegel: %q", w)
	}

	// The warning names the crash-loop alert of the monitoring profile the
	// promote leaves in effect: the lite monitor's PodCrashLoopBackOff, or
	// the prometheus profile's PodCrashLooping. A request's profile wins
	// over the state's.
	const lite, prom = "PodCrashLoopBackOff", "PodCrashLooping"
	for _, tc := range []struct {
		name       string
		state      MonitoringProfile
		req        PromoteRequest
		alert, not string
	}{
		{"lite", MonitoringLite, PromoteRequest{}, lite, prom},
		{"lite, request prometheus", MonitoringLite, PromoteRequest{Monitoring: MonitoringPrometheus}, prom, lite},
		{"prometheus", MonitoringPrometheus, PromoteRequest{}, prom, lite},
		{"prometheus, request lite", MonitoringPrometheus, PromoteRequest{Monitoring: MonitoringLite}, lite, prom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pm.UpdateConfig(func(s *State) error { s.Monitoring = tc.state; return nil }); err != nil {
				t.Fatal(err)
			}
			w := spegel(pm, tc.req)
			if w == "" {
				t.Fatalf("PromoteWarnings lacks the Spegel warning: %q", pm.PromoteWarnings(tc.req))
			}
			if !strings.Contains(w, "("+tc.alert+")") || strings.Contains(w, tc.not) {
				t.Errorf("the Spegel warning should name %s, not %s: %q", tc.alert, tc.not, w)
			}
		})
	}
}
