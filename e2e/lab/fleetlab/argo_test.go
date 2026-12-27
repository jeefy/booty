package fleetlab

import (
	"testing"
	"time"
)

func TestParseAppLabSync(t *testing.T) {
	raw := `{"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},
	  "operationState":{"phase":"Succeeded","message":"successfully synced (no more tasks)","startedAt":"2026-12-24T13:41:57Z",
	    "operation":{"initiatedBy":{"username":"booty-lab"},"sync":{"syncStrategy":{"hook":{}}}}},
	  "resources":[{"kind":"Job","namespace":"flightctl","name":"booty-ca-bundle","status":"Synced","hook":true}]}}`
	a, err := ParseApp([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if a.State() != "Synced/Healthy" || a.OpPhase != "Succeeded" || a.OpUser != "booty-lab" || a.OpStrategy != "hook" || a.Requested {
		t.Errorf("ParseApp = %+v", a)
	}
	if want := time.Date(2026, 12, 24, 13, 41, 57, 0, time.UTC); !a.OpStarted.Equal(want) {
		t.Errorf("OpStarted = %s, want %s", a.OpStarted, want)
	}
	if len(a.Resources) != 1 || a.Resources[0] != (AppResource{Kind: "Job", Namespace: "flightctl", Name: "booty-ca-bundle", Status: "Synced", Hook: true}) {
		t.Errorf("Resources = %+v", a.Resources)
	}
	a, err = ParseApp([]byte(`{"operation":{"sync":{}},"status":{"sync":{"status":"Unknown"}}}`))
	if err != nil || a.OpPhase != "" || !a.Requested || !a.OpStarted.IsZero() {
		t.Errorf("ParseApp(no operation state) = %+v, %v", a, err)
	}
	if _, err := ParseApp([]byte("{")); err == nil {
		t.Error("ParseApp accepted broken JSON")
	}
}

func TestParseAppDeleting(t *testing.T) {
	raw := `{"metadata":{"name":"flightctl","deletionTimestamp":"2026-12-25T10:00:00Z",
	  "finalizers":["resources-finalizer.argocd.argoproj.io","post-delete-finalizer.argocd.argoproj.io"]},
	  "status":{"sync":{"status":"Unknown"},"health":{"status":"Healthy"},
	  "conditions":[{"type":"DeletionError","message":"open /tmp/_argocd-repo/flightctl/values.yaml: no such file or directory","lastTransitionTime":"2026-12-25T10:00:05Z"}]}}`
	a, err := ParseApp([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !a.Deleting || a.Conditions["DeletionError"] != "open /tmp/_argocd-repo/flightctl/values.yaml: no such file or directory" {
		t.Errorf("ParseApp(deleting) = %+v, want Deleting and the DeletionError message", a)
	}
	a, err = ParseApp([]byte(`{"metadata":{"name":"flightctl"},"status":{"sync":{"status":"Synced"}}}`))
	if err != nil || a.Deleting || len(a.Conditions) != 0 {
		t.Errorf("ParseApp(live) = %+v, %v, want not Deleting and no conditions", a, err)
	}
}
