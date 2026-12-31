package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

// TestGiteaDBStartupWarning: Booty logs a warning at startup for a state an
// older Booty left on postgres, and says how to get back to sqlite while
// bootstrap is still pending (B4).
func TestGiteaDBStartupWarning(t *testing.T) {
	st := DefaultState(ModeSolo, "10.0.0.1")
	if w := GiteaDBStartupWarning(st); w != "" {
		t.Fatalf("warning for a sqlite state: %q", w)
	}
	st.GiteaDB = GiteaDBPostgres
	w := GiteaDBStartupWarning(st)
	if !strings.Contains(w, "migration") || !strings.Contains(w, "bootyctl platform config --gitea-db sqlite") {
		t.Fatalf("pending postgres warning = %q", w)
	}
	st.Bootstrap.Phase = "ready"
	w = GiteaDBStartupWarning(st)
	if !strings.Contains(w, "migration") || strings.Contains(w, "--gitea-db sqlite") {
		t.Fatalf("bootstrapped postgres warning = %q", w)
	}
}

// TestRunBootstrapRefusesPendingPostgresState: RunBootstrap itself refuses a
// postgres state that has never bootstrapped, before it touches the cluster
// or the persisted phase (D-B4).
func TestRunBootstrapRefusesPendingPostgresState(t *testing.T) {
	api, client, _ := fake.New(t)
	pm, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.GiteaDB = GiteaDBPostgres
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.210"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	// A short wait, so a missing precheck fails fast instead of waiting out
	// the default WaitTimeout.
	err = RunBootstrap(context.Background(), BootstrapConfig{Manager: pm, K8s: client, WaitTimeout: time.Second, PollInterval: 10 * time.Millisecond})
	if !errors.Is(err, ErrGiteaPostgresUnsupported) {
		t.Fatalf("RunBootstrap of a pending postgres state = %v, want ErrGiteaPostgresUnsupported", err)
	}
	if seen := api.Seen(); len(seen) != 0 {
		t.Fatalf("RunBootstrap reached the cluster before refusing: %v", seen)
	}
	if ph := pm.State().Bootstrap.Phase; ph != "pending" {
		t.Fatalf("phase = %q, want pending", ph)
	}
}
