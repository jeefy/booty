package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

// TestPlatformBootstrapPersistsRunningBefore202: the 202 and every status
// read after it show the accepted run (phase running, a new startedAt), never
// the previous run's result, so `status --watch` cannot return on it (B3).
func TestPlatformBootstrapPersistsRunningBefore202(t *testing.T) {
	const oldStart = "2026-01-01T00:00:00Z"
	api, client, _ := fake.New(t)
	api.Fail = http.StatusServiceUnavailable // cluster-ready keeps polling until the context ends
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := pm.UpdateBootstrap(platform.BootstrapState{Phase: "ready", StartedAt: oldStart, CompletedAt: "2026-01-01T00:05:00Z"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		// The run persists its failure when the context ends; let it finish
		// writing before the temp dir goes.
		deadline := time.Now().Add(10 * time.Second)
		for pm.State().Bootstrap.Phase == "running" && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	})
	h := NewHandler(Options{Context: ctx, Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/bootstrap", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /platform/bootstrap = %d: %s", rec.Code, rec.Body.String())
	}
	var accepted platform.State
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatal(err)
	}
	b := accepted.Bootstrap
	if b.Phase != "running" || b.StartedAt == "" || b.StartedAt == oldStart || b.CompletedAt != "" {
		t.Fatalf("202 body bootstrap = %+v, want phase running with a new startedAt", b)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/platform/status", nil))
	var status struct {
		State platform.State `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if got := status.State.Bootstrap; got.Phase != "running" || got.StartedAt != b.StartedAt {
		t.Fatalf("status after the 202 = %+v, want running since %s", got, b.StartedAt)
	}
}
