package renovate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/jeefy/booty/pkg/gitea"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPRGateSoakAndHoldFlagging(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	statuses := map[string]string{}
	comments := map[string][]string{}
	alerts := []NotifyAlert{}

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number":     1,
					"title":      "chore(deps): update jellyfin to v2.0.0",
					"body":       "| Package | Type | Update |\n|---|---|---|\n| jellyfin | helm | major |",
					"html_url":   "http://gitea/homelab/homelab/pulls/1",
					"created_at": now.Add(-12 * time.Hour),
					"updated_at": now.Add(-12 * time.Hour),
					"head":       map[string]any{"sha": "sha-major"},
				},
				{
					"number":     2,
					"title":      "chore(deps): update cert-manager",
					"body":       "Requires pr-gate/soak before automerge.",
					"html_url":   "http://gitea/homelab/homelab/pulls/2",
					"created_at": now.Add(-96 * time.Hour),
					"updated_at": now.Add(-80 * time.Hour),
					"head":       map[string]any{"sha": "sha-soak-ready"},
				},
				{
					"number":     3,
					"title":      "chore(deps): update grafana",
					"body":       "Requires pr-gate/soak before automerge.",
					"html_url":   "http://gitea/homelab/homelab/pulls/3",
					"created_at": now.Add(-24 * time.Hour),
					"updated_at": now.Add(-24 * time.Hour),
					"head":       map[string]any{"sha": "sha-soak-pending"},
				},
				{
					"number":     4,
					"title":      "chore(deps): patch update homepage",
					"body":       "| Package | Type | Update |\n|---|---|---|\n| homepage | helm | patch |",
					"html_url":   "http://gitea/homelab/homelab/pulls/4",
					"created_at": now.Add(-72 * time.Hour),
					"updated_at": now.Add(-72 * time.Hour),
					"head":       map[string]any{"sha": "sha-stalled"},
				},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/statuses/"):
			sha := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			var req struct {
				State   string `json:"state"`
				Context string `json:"context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			statuses[sha+"|"+req.Context] = req.State
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/labels":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 9, "name": FlagLabel}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			comments[r.URL.Path] = append(comments[r.URL.Path], req.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/alerts/notify":
			var a NotifyAlert
			_ = json.NewDecoder(r.Body).Decode(&a)
			alerts = append(alerts, a)
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer giteaSrv.Close()

	res, err := RunPRGate(context.Background(), PRGateConfig{
		GiteaURL:       giteaSrv.URL,
		GiteaToken:     "tok",
		Repo:           "homelab/homelab",
		BootyNotifyURL: giteaSrv.URL + "/alerts/notify",
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunPRGate: %v", err)
	}
	if got := statuses["sha-soak-ready|"+SoakContext]; got != "success" {
		t.Fatalf("soak ready status = %q, want success", got)
	}
	if got := statuses["sha-soak-pending|"+SoakContext]; got != "pending" {
		t.Fatalf("soak pending status = %q, want pending", got)
	}
	if got := statuses["sha-major|"+HoldContext]; got != "failure" {
		t.Fatalf("held PR hold status = %q, want failure", got)
	}
	if got := statuses["sha-stalled|"+HoldContext]; got != "success" {
		t.Fatalf("patch PR hold status = %q, want success", got)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", res.Errors)
	}
	if len(res.Flagged) != 1 || res.Flagged[0] != 1 {
		t.Fatalf("Flagged = %v, want [1]", res.Flagged)
	}
	if len(res.Stalled) != 1 || res.Stalled[0] != 4 {
		t.Fatalf("Stalled = %v, want [4]", res.Stalled)
	}
	if len(alerts) != 2 {
		t.Fatalf("expected 2 alerts (held + stalled), got %d: %+v", len(alerts), alerts)
	}
}

type fakeHealthBackend struct {
	apps       []AppHealthSnapshot
	history    map[string][]AppHealthSample
	historyErr error
}

func (f *fakeHealthBackend) ListApps(context.Context) ([]AppHealthSnapshot, error) {
	return f.apps, nil
}
func (f *fakeHealthBackend) AppHistory(_ context.Context, app string, _ time.Duration) ([]AppHealthSample, error) {
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	return f.history[app], nil
}

// TestDeployWatchdogLogsHistoryErrors: a history request that fails (for
// example 401 under OIDC, A1) must be logged, not skipped silently.
func TestDeployWatchdogLogsHistoryErrors(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/homelab/homelab/commits", "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer giteaSrv.Close()

	res, err := RunDeployWatchdog(context.Background(), WatchdogConfig{
		GiteaURL: giteaSrv.URL,
		Repo:     "homelab/homelab",
		Backend: &fakeHealthBackend{
			apps:       []AppHealthSnapshot{{Name: "jellyfin", Health: "Degraded", Sync: "Synced"}},
			historyErr: errors.New("monitor history returned 401"),
		},
	})
	if err != nil {
		t.Fatalf("RunDeployWatchdog: %v", err)
	}
	if len(res.RevertedCommits) != 0 {
		t.Fatalf("RevertedCommits = %v, want none", res.RevertedCommits)
	}
	if want := []string{"jellyfin"}; !slices.Equal(res.HistoryFailed, want) {
		t.Errorf("HistoryFailed = %v, want %v", res.HistoryFailed, want)
	}
	out := buf.String()
	for _, want := range []string{"level=WARN", "app=jellyfin", "monitor history returned 401"} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q lacks %q", out, want)
		}
	}
}

func TestDeployWatchdogRevertsSustainedDegradedApp(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	reverted := false
	closedPR := false

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/commits":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"sha":     "badsha123456",
					"created": now.Add(-30 * time.Minute),
					"commit": map[string]any{
						"message": "chore(deps): update jellyfin to 10.9.9 (#42)",
						"author":  map[string]any{"name": "Renovate Bot", "date": now.Add(-30 * time.Minute)},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/git/commits/badsha123456":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":     "badsha123456",
				"parents": []map[string]any{{"sha": "goodparent000"}},
				"files":   []map[string]any{{"filename": "apps/jellyfin/values.yaml", "status": "modified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 43, "title": "chore(deps): update jellyfin to 10.9.9"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/contents/apps/jellyfin/values.yaml":
			ref := r.URL.Query().Get("ref")
			val := "tag: 10.9.9\n"
			if ref == "goodparent000" {
				val = "tag: 10.9.8\n"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path":    "apps/jellyfin/values.yaml",
				"sha":     "file-sha-" + ref,
				"content": base64.StdEncoding.EncodeToString([]byte(val)),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			reverted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "revert-sha"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/labels":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 5, "name": AutoRevertedLabel}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/labels"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls/43":
			closedPR = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/alerts/notify":
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer giteaSrv.Close()

	backend := &fakeHealthBackend{
		apps: []AppHealthSnapshot{
			{Name: "jellyfin", Health: "Degraded", Sync: "Synced"},
			{Name: "argocd", Health: "Degraded", Sync: "Synced"}, // protected by NoAutoRevert
		},
		history: map[string][]AppHealthSample{
			"jellyfin": {
				{Timestamp: now.Add(-15 * time.Minute), Status: "Degraded"},
				{Timestamp: now.Add(-10 * time.Minute), Status: "Degraded"},
				{Timestamp: now.Add(-5 * time.Minute), Status: "Degraded"},
				{Timestamp: now, Status: "Degraded"},
			},
			"argocd": {
				{Timestamp: now.Add(-15 * time.Minute), Status: "Degraded"},
				{Timestamp: now, Status: "Degraded"},
			},
		},
	}

	res, err := RunDeployWatchdog(context.Background(), WatchdogConfig{
		GiteaURL:   giteaSrv.URL,
		GiteaToken: "tok",
		Repo:       "homelab/homelab",
		BootyURL:   giteaSrv.URL,
		Backend:    backend,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunDeployWatchdog: %v", err)
	}
	if !reverted {
		t.Fatalf("expected jellyfin commit to be auto-reverted")
	}
	if len(res.RevertedCommits) != 1 || res.RevertedCommits[0] != "badsha123456" {
		t.Fatalf("RevertedCommits = %v, want [badsha123456]", res.RevertedCommits)
	}
	if !closedPR || len(res.ClosedFollowupPRs) != 1 || res.ClosedFollowupPRs[0] != 43 {
		t.Fatalf("expected duplicate PR #43 to be closed, got %v", res.ClosedFollowupPRs)
	}
}

func TestIsSustainedDegradedTrailingStreak(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	// Healthy 15m ago, then continuously Degraded for 14m30s -> must be sustained!
	samples := []AppHealthSample{
		{Timestamp: now.Add(-15 * time.Minute), Status: "Healthy"},
		{Timestamp: now.Add(-14*time.Minute - 30*time.Second), Status: "Degraded"},
		{Timestamp: now.Add(-7 * time.Minute), Status: "Degraded"},
		{Timestamp: now, Status: "Degraded"},
	}
	if !isSustainedDegraded(samples, now, WatchdogSustained) {
		t.Fatalf("expected Healthy-then-14m30s-Degraded to count as sustained degraded")
	}

	// Recovered at latest sample -> must NOT be sustained.
	recovered := append(append([]AppHealthSample(nil), samples...), AppHealthSample{
		Timestamp: now.Add(30 * time.Second),
		Status:    "Healthy",
	})
	if isSustainedDegraded(recovered, now.Add(30*time.Second), WatchdogSustained) {
		t.Fatalf("expected recovered app not to count as sustained degraded")
	}
}

func TestWatchdogTransientGetFileErrorSkipsRevertAndPrefersCommitterDate(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	reverted := false

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/commits":
			// Author date is 4 days old (soaked PR), Committer date is 25m ago (merged recently).
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"sha": "soakedsha123",
					"commit": map[string]any{
						"message":   "chore(deps): update jellyfin (#50)",
						"author":    map[string]any{"name": "Renovate Bot", "date": now.Add(-96 * time.Hour).Format(time.RFC3339)},
						"committer": map[string]any{"name": "Gitea", "date": now.Add(-25 * time.Minute).Format(time.RFC3339)},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/git/commits/soakedsha123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":     "soakedsha123",
				"parents": []map[string]string{{"sha": "parentsha"}},
				"files":   []map[string]string{{"filename": "apps/jellyfin/values.yaml"}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/"):
			// Simulate transient Gitea 500 when fetching parent file; watchdog must NOT issue a delete!
			if r.URL.Query().Get("ref") == "parentsha" {
				http.Error(w, "upstream busy", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path":    "apps/jellyfin/values.yaml",
				"sha":     "cur-sha",
				"content": base64.StdEncoding.EncodeToString([]byte("tag: broken\n")),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			reverted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "rev"}})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer giteaSrv.Close()

	backend := &fakeHealthBackend{
		apps: []AppHealthSnapshot{{Name: "jellyfin", Health: "Degraded", Sync: "Synced"}},
		history: map[string][]AppHealthSample{
			"jellyfin": {
				{Timestamp: now.Add(-15 * time.Minute), Status: "Degraded"},
				{Timestamp: now, Status: "Degraded"},
			},
		},
	}

	res, err := RunDeployWatchdog(context.Background(), WatchdogConfig{
		GiteaURL:   giteaSrv.URL,
		GiteaToken: "tok",
		Repo:       "homelab/homelab",
		Backend:    backend,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunDeployWatchdog: %v", err)
	}
	if reverted || len(res.RevertedCommits) != 0 {
		t.Fatalf("watchdog must NOT revert/delete files on transient GetFile 500 error")
	}
}

func TestPRGateSoakUsesHeadCommitTimestampNotPRUpdatedAt(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	var postedState string

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number":     7,
					"title":      "chore(deps): update app",
					"body":       "requires pr-gate/soak",
					"created_at": now.Add(-5 * 24 * time.Hour).Format(time.RFC3339),
					// Updated 1 hour ago due to a comment, NOT a force-push.
					"updated_at": now.Add(-1 * time.Hour).Format(time.RFC3339),
					"head":       map[string]string{"sha": "headsha777"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/git/commits/headsha777":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": "headsha777",
				"commit": map[string]any{
					"committer": map[string]string{"date": now.Add(-4 * 24 * time.Hour).Format(time.RFC3339)},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/statuses/headsha777":
			var body struct {
				State string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			postedState = body.State
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer giteaSrv.Close()

	res, err := RunPRGate(context.Background(), PRGateConfig{
		GiteaURL:   giteaSrv.URL,
		GiteaToken: "tok",
		Repo:       "homelab/homelab",
		SoakOnly:   true,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunPRGate: %v", err)
	}
	if postedState != "success" || len(res.SoakReady) != 1 {
		t.Fatalf("expected soak success based on 4d-old head commit despite recent comment, got state=%q ready=%v", postedState, res.SoakReady)
	}
}

func TestParseUpdateTypeByHeader(t *testing.T) {
	cases := map[string]string{
		"| Package | Update | Change |\n|---|---|---|\n| argo-cd | major | `5.0` -> `6.0` |":                          "major",
		"| Package | Type | Update | Change |\n|---|---|---|---|\n| a | helm | minor | x |\n| b | helm | major | y |": "major",
		"| Package | Type | Update |\n|---|---|---|\n| a | major | patch |":                                           "patch",
		"no table here, but major":                        "",
		"| A | B | C |\n|---|---|---|\n| x | y | major |": "",
	}
	for body, want := range cases {
		if got := ParseUpdateType(body); got != want {
			t.Errorf("ParseUpdateType(%q) = %q, want %q", body, got, want)
		}
	}
}

func TestIsSoakPRIgnoresIncidentalWord(t *testing.T) {
	if IsSoakPR(gitea.PullRequest{Body: "this release soaks up less memory"}) {
		t.Fatal("incidental 'soak' must not trigger soak gating")
	}
}

func TestDeployWatchdogSkipsRevertWhenFileChangedSince(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	reverted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/commits":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"sha": "badsha123456",
				"commit": map[string]any{
					"message": "chore(deps): update jellyfin to 10.9.9 (#42)",
					"author":  map[string]any{"name": "Renovate Bot", "date": now.Add(-30 * time.Minute)},
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/git/commits/badsha123456":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":     "badsha123456",
				"parents": []map[string]any{{"sha": "goodparent000"}},
				"files":   []map[string]any{{"filename": "apps/jellyfin/values.yaml", "status": "modified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab/contents/apps/jellyfin/values.yaml":
			val := map[string]string{"goodparent000": "tag: 10.9.8\n", "badsha123456": "tag: 10.9.9\n", "main": "tag: 10.9.9\nreplicas: 2\n"}[r.URL.Query().Get("ref")]
			_ = json.NewEncoder(w).Encode(map[string]any{"path": "apps/jellyfin/values.yaml", "sha": "s", "content": base64.StdEncoding.EncodeToString([]byte(val))})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			reverted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "revert-sha"}})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	backend := &fakeHealthBackend{
		apps: []AppHealthSnapshot{{Name: "jellyfin", Health: "Degraded", Sync: "Synced"}},
		history: map[string][]AppHealthSample{"jellyfin": {
			{Timestamp: now.Add(-15 * time.Minute), Status: "Degraded"},
			{Timestamp: now, Status: "Degraded"},
		}},
	}
	if _, err := RunDeployWatchdog(context.Background(), WatchdogConfig{
		GiteaURL: srv.URL, GiteaToken: "tok", Repo: "homelab/homelab", BootyURL: srv.URL,
		Backend: backend, Now: func() time.Time { return now },
	}); err != nil {
		t.Fatal(err)
	}
	if reverted {
		t.Fatal("must not revert when main changed the file after the target commit")
	}
}
