package monitor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

func TestMonitorRootCauseInhibitionHistoryAndSilence(t *testing.T) {
	api, client, _ := fake.New(t)
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	am, err := alerts.Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}

	var received []alerts.Alert
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a alerts.Alert
		_ = json.NewDecoder(r.Body).Decode(&a)
		received = append(received, a)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	_, err = am.UpsertReceiver(context.Background(), client, alerts.Receiver{
		Name:       "Test Hook",
		Type:       alerts.TypeWebhook,
		Enabled:    true,
		WebhookURL: hookSrv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	mon := New(pm, am, func() *k8s.Client { return client })
	mon.Now = func() time.Time { return now }

	setJSON := func(path string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		api.Set(path, b)
	}

	// Seed a NotReady node AND a CrashLooping pod + Degraded Argo app.
	// Root-cause inhibition must fire ONLY NodeNotReady (suppressing pod & Argo alerts),
	// while still recording Argo app health into history!
	setJSON("/api/v1/nodes", map[string]any{
		"items": []map[string]any{
			{
				"metadata": map[string]any{"name": "node-1"},
				"status": map[string]any{
					"conditions": []map[string]any{{"type": "Ready", "status": "False"}},
				},
			},
		},
	})
	setJSON("/api/v1/pods", map[string]any{
		"items": []map[string]any{
			{
				"metadata": map[string]any{"name": "bad-pod", "namespace": "default"},
				"status": map[string]any{
					"containerStatuses": []map[string]any{
						{"name": "app", "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}},
					},
				},
			},
		},
	})
	setJSON("/apis/argoproj.io/v1alpha1/namespaces/argocd/applications", map[string]any{
		"items": []map[string]any{
			{
				"metadata": map[string]any{"name": "jellyfin"},
				"status": map[string]any{
					"sync":   map[string]any{"status": "Synced"},
					"health": map[string]any{"status": "Degraded", "message": "pod crash"},
				},
			},
		},
	})

	mon.EvaluateOnce(context.Background())

	active := mon.ActiveAlerts()
	if len(active) != 1 || active[0].Name != "NodeNotReady" {
		t.Fatalf("expected root-cause inhibition to leave only NodeNotReady, got %+v", active)
	}
	if len(received) != 1 || received[0].Name != "NodeNotReady" {
		t.Fatalf("expected 1 webhook alert (NodeNotReady), got %+v", received)
	}
	hist := mon.AppHistory("jellyfin", 10*time.Minute)
	if len(hist) != 1 || hist[0].Status != "Degraded" {
		t.Fatalf("expected jellyfin history sample recorded even while node down, got %+v", hist)
	}

	// Silence PodCrashLoopBackOff, bring node back Ready, and verify only ArgoAppDegraded notifies (plus NodeNotReady resolved).
	mon.CreateSilence("PodCrashLoopBackOff", "", "known issue", time.Hour)
	setJSON("/api/v1/nodes", map[string]any{
		"items": []map[string]any{
			{
				"metadata": map[string]any{"name": "node-1"},
				"status": map[string]any{
					"conditions": []map[string]any{{"type": "Ready", "status": "True"}},
				},
			},
		},
	})
	now = now.Add(time.Minute)
	mon.EvaluateOnce(context.Background())

	active = mon.ActiveAlerts()
	if len(active) != 2 {
		t.Fatalf("expected ArgoAppDegraded + silenced PodCrashLoopBackOff, got %+v", active)
	}
	// Verify PodCrashLoopBackOff did NOT send a webhook notification because it was silenced.
	for _, a := range received {
		if a.Name == "PodCrashLoopBackOff" {
			t.Fatalf("silenced alert should not have been dispatched: %+v", a)
		}
	}

	// External alerts (e.g. from pr-gate / deploy-watchdog) must survive EvaluateOnce.
	mon.RecordExternalAlert(context.Background(), alerts.Alert{
		Fingerprint: "ext:pr-gate:42",
		Name:        "RenovatePRHeld",
		Severity:    "info",
		State:       "firing",
		Summary:     "PR #42 needs review",
	})
	now = now.Add(time.Minute)
	mon.EvaluateOnce(context.Background())

	foundExt := false
	for _, a := range mon.ActiveAlerts() {
		if a.Fingerprint == "ext:pr-gate:42" && a.Source == "external" {
			foundExt = true
		}
	}
	if !foundExt {
		t.Fatalf("external alert was evicted by EvaluateOnce: %+v", mon.ActiveAlerts())
	}

	// Transient K8s API error on /api/v1/nodes must NOT resolve an active NodeNotReady alert.
	setJSON("/api/v1/nodes", map[string]any{
		"items": []map[string]any{
			{
				"metadata": map[string]any{"name": "node-1"},
				"status":   map[string]any{"conditions": []map[string]any{{"type": "Ready", "status": "False"}}},
			},
		},
	})
	now = now.Add(time.Minute)
	mon.EvaluateOnce(context.Background())

	api.Fail = http.StatusServiceUnavailable
	now = now.Add(time.Minute)
	mon.EvaluateOnce(context.Background())
	api.Fail = 0

	stillNodeDown := false
	for _, a := range mon.ActiveAlerts() {
		if a.Name == "NodeNotReady" {
			stillNodeDown = true
		}
	}
	if !stillNodeDown {
		t.Fatalf("transient K8s 503 spuriously resolved NodeNotReady: %+v", mon.ActiveAlerts())
	}
}
