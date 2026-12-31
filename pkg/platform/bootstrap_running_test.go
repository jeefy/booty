package platform

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

// TestMarkBootstrapRunning: the accepted run replaces the previous run's
// result on disk at once, and keeps the previous run's repo and image
// until RunBootstrap records this run's.
func TestMarkBootstrapRunning(t *testing.T) {
	dir := t.TempDir()
	pm, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.UpdateBootstrap(BootstrapState{
		Phase: "failed", StartedAt: "2026-01-01T00:00:00Z", LastError: "argocd-bootstrap: boom",
		Steps: []BootstrapStep{{Name: "argocd-bootstrap", Status: "failed"}}, Repo: "me/lab", BootyImage: "registry.example/booty:v1",
	}); err != nil {
		t.Fatal(err)
	}
	pm.nowFunc = func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }
	started, err := pm.MarkBootstrapRunning()
	if err != nil {
		t.Fatal(err)
	}
	if started != "2026-12-21T10:00:00Z" {
		t.Fatalf("startedAt = %q", started)
	}
	reopened, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	b := reopened.State().Bootstrap
	if b.Phase != "running" || b.StartedAt != started || b.CompletedAt != "" || b.LastError != "" || len(b.Steps) != 0 || b.Repo != "me/lab" || b.BootyImage != "registry.example/booty:v1" {
		t.Fatalf("persisted bootstrap = %+v", b)
	}
}

// TestMarkBootstrapRunningRollsBack: a run whose save fails leaves the whole
// state as it was, including the simpleDomain the save would have recorded
// (D-B8), so the platform is still pending and nothing is frozen.
func TestMarkBootstrapRunningRollsBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "platform")
	pm, err := Open(dir, ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.Exposure = ExposureSimple
	st.Networking.MetalLBPool = "192.0.2.200-192.0.2.210"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	// A file where the platform dir was: the save fails even as root.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); err == nil {
		t.Fatal("MarkBootstrapRunning succeeded although the state could not be saved")
	}
	got := pm.State()
	if got.Networking.SimpleDomain != "" {
		t.Fatalf("simpleDomain = %q after a failed save, want none", got.Networking.SimpleDomain)
	}
	if got.Bootstrap.Phase != "pending" {
		t.Fatalf("phase = %q after a failed save, want pending", got.Bootstrap.Phase)
	}
}

// TestRunBootstrapKeepsAcceptedRun: RunBootstrap keeps the startedAt the API
// recorded, and a run that fails its prechecks is marked failed instead of
// staying running forever.
func TestRunBootstrapKeepsAcceptedRun(t *testing.T) {
	api, client, _ := fake.New(t)
	api.Fail = http.StatusServiceUnavailable
	pm, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}

	// No MetalLB pool: the precheck fails after the API accepted the run.
	started, err := pm.MarkBootstrapRunning()
	if err != nil {
		t.Fatal(err)
	}
	err = RunBootstrap(context.Background(), BootstrapConfig{Manager: pm, K8s: client, StartedAt: started})
	if !errors.Is(err, ErrLoadBalancerRequired) {
		t.Fatalf("RunBootstrap without a pool = %v", err)
	}
	if b := pm.State().Bootstrap; b.Phase != "failed" || b.StartedAt != started || b.LastError != err.Error() {
		t.Fatalf("bootstrap after a failed precheck = %+v", b)
	}

	// With a pool the run starts and fails at cluster-ready, under the same
	// startedAt.
	if _, err := pm.UpdateConfig(func(s *State) error { s.Networking.MetalLBPool = "192.168.50.200-192.168.50.210"; return nil }); err != nil {
		t.Fatal(err)
	}
	pm.nowFunc = func() time.Time { return time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC) }
	started, err = pm.MarkBootstrapRunning()
	if err != nil {
		t.Fatal(err)
	}
	err = RunBootstrap(context.Background(), BootstrapConfig{Manager: pm, K8s: client, StartedAt: started, WaitTimeout: 50 * time.Millisecond, PollInterval: 10 * time.Millisecond})
	if err == nil {
		t.Fatal("RunBootstrap against a failing API succeeded")
	}
	if b := pm.State().Bootstrap; b.Phase != "failed" || b.StartedAt != started || len(b.Steps) == 0 || b.Steps[0].Name != "cluster-ready" || b.Steps[0].Status != "failed" {
		t.Fatalf("bootstrap after cluster-ready failed = %+v", b)
	}
}

// TestMarkBootstrapRunningRefusesPendingPostgresState: the API marks the run
// running before RunBootstrap's prechecks, and RequireBootstrapGiteaDB passes
// any running state, so MarkBootstrapRunning makes that check itself, under
// the lock that sets the phase (D-B4). A platform that has bootstrapped may
// still re-run.
func TestMarkBootstrapRunningRefusesPendingPostgresState(t *testing.T) {
	dir := t.TempDir()
	pm, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.GiteaDB = GiteaDBPostgres
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); !errors.Is(err, ErrGiteaPostgresUnsupported) {
		t.Fatalf("MarkBootstrapRunning of a pending postgres state = %v, want ErrGiteaPostgresUnsupported", err)
	}
	reopened, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if ph := reopened.State().Bootstrap.Phase; ph != "pending" {
		t.Fatalf("phase = %q after a refused run, want pending", ph)
	}
	if err := pm.UpdateBootstrap(BootstrapState{Phase: "ready"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); err != nil {
		t.Fatalf("re-run of a bootstrapped postgres state: %v", err)
	}
}
