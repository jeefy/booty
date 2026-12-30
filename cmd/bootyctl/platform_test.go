package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// stubPlatformServer records the last request body per path, answers
// /platform/config with the given warnings and /platform/status with status.
func stubPlatformServer(t *testing.T, warnings []string, status string) (*httptest.Server, map[string]map[string]any) {
	t.Helper()
	got := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		got[r.URL.Path] = body
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/platform/config":
			_ = json.NewEncoder(w).Encode(map[string]any{"mode": "solo", "warnings": warnings})
		case "/platform/status":
			_, _ = w.Write([]byte(status))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestPlatformCommandsSendOnlyGivenFlags(t *testing.T) {
	cases := []struct {
		args []string
		want map[string]any
	}{
		{[]string{"config", "--tls", "acme", "--gitea-db", "postgres", "--domain", ""},
			map[string]any{"tls": "acme", "giteaDB": "postgres", "domain": ""}},
		{[]string{"kured", "--disable", "--reboot-days", ""},
			map[string]any{"addons": map[string]any{"kured": map[string]any{"enabled": false, "rebootDays": []any{}}}}},
		{[]string{"descheduler", "--low-pods", "30"},
			map[string]any{"addons": map[string]any{"descheduler": map[string]any{"lowNodePodThreshold": float64(30)}}}},
		{[]string{"storage", "--enable", "--parent-dataset", "tank/k8s", "--zvol=false", "--default-class", "dataset"},
			map[string]any{"addons": map[string]any{"storage": map[string]any{"enabled": true, "parentDataset": "tank/k8s", "zvol": false, "defaultClass": "dataset"}}}},
		{[]string{"storage", "--reclaim-policy", "Retain"},
			map[string]any{"addons": map[string]any{"storage": map[string]any{"reclaimPolicy": "Retain"}}}},
		{[]string{"fleet", "--enable", "--domain", "fleet.lan", "--db-size", "20Gi"},
			map[string]any{"addons": map[string]any{"fleet": map[string]any{"enabled": true, "domain": "fleet.lan", "dbStorageSize": "20Gi"}}}},
		{[]string{"spegel", "--enable"},
			map[string]any{"addons": map[string]any{"spegel": map[string]any{"enabled": true}}}},
		{[]string{"backups", "--daily-ttl", "168h", "--namespaces", "a, b"},
			map[string]any{"addons": map[string]any{"backups": map[string]any{"dailyTTL": "168h", "includedNamespaces": []any{"a", "b"}}}}},
		{[]string{"dns", "--adguard=false", "--rewrite", "nas.lan=10.0.0.5"},
			map[string]any{"addons": map[string]any{"dns": map[string]any{"adguardEnabled": false, "rewrites": []any{map[string]any{"domain": "nas.lan", "answer": "10.0.0.5"}}}}}},
		{[]string{"dns", "--rewrite", ""},
			map[string]any{"addons": map[string]any{"dns": map[string]any{"rewrites": []any{}}}}},
	}
	for _, tc := range cases {
		srv, got := stubPlatformServer(t, nil, "")
		out, err := runCLI(t, "", append([]string{"--server", srv.URL, "platform"}, tc.args...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", tc.args, err, out)
		}
		if !reflect.DeepEqual(got["/platform/config"], tc.want) {
			t.Fatalf("%v sent %#v, want %#v", tc.args, got["/platform/config"], tc.want)
		}
	}
}

func TestPlatformCommandsRejectBadInput(t *testing.T) {
	srv, got := stubPlatformServer(t, nil, "")
	for _, args := range [][]string{
		{"kured"},                           // no flags
		{"spegel", "--enable", "--disable"}, // mutually exclusive
		{"storage", "--enable", "--disable"},
		{"storage"},
		{"dns", "--rewrite", "nas.lan"},   // malformed rewrite
		{"bootstrap", "--gitea-url", "x"}, // removed flag
	} {
		if out, err := runCLI(t, "", append([]string{"--server", srv.URL, "platform"}, args...)...); err == nil {
			t.Fatalf("%v accepted:\n%s", args, out)
		}
	}
	if len(got) != 0 {
		t.Fatalf("rejected commands still called the server: %v", got)
	}
}

func TestPlatformConfigWarningsFail(t *testing.T) {
	srv, _ := stubPlatformServer(t, []string{"committing to the GitOps repo failed: boom"}, "")
	out, err := runCLI(t, "", "--server", srv.URL, "platform", "config", "--monitoring", "prometheus")
	if err == nil || !strings.Contains(err.Error(), "boom") || strings.Contains(out, "updated") {
		t.Fatalf("warning not surfaced: %v\n%s", err, out)
	}
}

// bootstrapStub is a Booty stand-in for the bootstrap commands. POST
// /platform/bootstrap answers 202 with accepted, the state a real server
// returns after it has marked the run running. GET /platform/status answers
// statuses in order and then repeats the last one.
type bootstrapStub struct {
	mu       sync.Mutex
	accepted string
	statuses []string
	polls    int
	body     map[string]any
}

func newBootstrapStub(t *testing.T, accepted string, statuses ...string) (*httptest.Server, *bootstrapStub) {
	t.Helper()
	st := &bootstrapStub{accepted: accepted, statuses: statuses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/platform/bootstrap":
			raw, _ := io.ReadAll(r.Body)
			st.body = map[string]any{}
			_ = json.Unmarshal(raw, &st.body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(st.accepted))
		case "/platform/status":
			i := min(st.polls, len(st.statuses)-1)
			st.polls++
			_, _ = w.Write([]byte(st.statuses[i]))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, st
}

func (st *bootstrapStub) result() (polls int, body map[string]any) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.polls, st.body
}

func TestPlatformBootstrapAndStatus(t *testing.T) {
	const t1 = "2026-12-21T10:00:00Z"
	running := `{"mode":"solo","bootstrap":{"phase":"running","startedAt":"` + t1 + `","steps":[{"name":"argocd","status":"running"}]}}`
	failed := `{"mode":"solo","bootstrap":{"phase":"failed","startedAt":"` + t1 + `","lastError":"argo timeout","steps":[{"name":"argocd","status":"failed"}]}}`
	ready := `{"mode":"solo","bootstrap":{"phase":"ready","startedAt":"` + t1 + `","completedAt":"2026-12-21T10:09:41Z","steps":[{"name":"argocd","status":"ready"}]}}`

	// Without --watch the CLI names the run the server accepted.
	srv, stub := newBootstrapStub(t, running, `{"state":`+running+`}`)
	out, err := runCLI(t, "", "--server", srv.URL, "platform", "bootstrap", "--repo", "me/lab")
	if err != nil || !strings.Contains(out, "Platform bootstrap started at "+t1+";") {
		t.Fatalf("bootstrap without --watch: %v\n%s", err, out)
	}
	if polls, body := stub.result(); polls != 0 || body["repo"] != "me/lab" {
		t.Fatalf("bootstrap without --watch: %d status polls, body %v", polls, body)
	}

	// --watch follows that run and fails with it.
	srv, _ = newBootstrapStub(t, running, `{"state":`+failed+`}`)
	out, err = runCLI(t, "", "--server", srv.URL, "platform", "bootstrap", "--watch")
	if err == nil || !strings.Contains(err.Error(), "argo timeout") {
		t.Fatalf("failed bootstrap must exit non-zero: %v\n%s", err, out)
	}
	if !strings.Contains(out, "argocd") || !strings.Contains(out, "Bootstrap:   failed") {
		t.Fatalf("status output:\n%s", out)
	}

	// status --watch polls while the run is running and stops when it is
	// ready.
	srv, stub = newBootstrapStub(t, running, `{"state":`+running+`}`, `{"state":`+running+`}`, `{"state":`+ready+`}`)
	out, err = runCLI(t, "", "--server", srv.URL, "platform", "status", "--watch", "--interval", "1ms")
	if polls, _ := stub.result(); err != nil || polls != 3 || !strings.Contains(out, "Bootstrap:   running") || !strings.Contains(out, "Bootstrap:   ready") {
		t.Fatalf("status --watch through running: %v, %d polls\n%s", err, polls, out)
	}
}

// TestPlatformStatusWatchPendingFails: a watch that finds no bootstrap has
// nothing to wait for, so it must not exit 0 as if one had finished (B3).
func TestPlatformStatusWatchPendingFails(t *testing.T) {
	for _, phase := range []string{"pending", ""} {
		status := `{"state":{"mode":"solo","bootstrap":{"phase":"` + phase + `"}}}`
		srv, _ := newBootstrapStub(t, "{}", status)
		out, err := runCLI(t, "", "--server", srv.URL, "platform", "status")
		if err != nil || !strings.Contains(out, "Bootstrap:   pending") {
			t.Fatalf("status, phase %q: %v\n%s", phase, err, out)
		}
		out, err = runCLI(t, "", "--server", srv.URL, "platform", "status", "--watch")
		if err == nil || !strings.Contains(err.Error(), "bootstrap has not started; run `bootyctl platform bootstrap`") {
			t.Fatalf("status --watch, phase %q: %v\n%s", phase, err, out)
		}
		if !strings.Contains(out, "Bootstrap:   pending") {
			t.Fatalf("status --watch, phase %q, printed no status:\n%s", phase, out)
		}
	}
}

func TestTimeoutFlag(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	t.Cleanup(func() { close(block); srv.Close() })
	_, err := runCLI(t, "", "--server", srv.URL, "--timeout", "50ms", "platform", "status")
	var nerr net.Error
	timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &nerr) && nerr.Timeout())
	if err == nil || !timedOut {
		t.Fatalf("expected client timeout, got %v", err)
	}
}

func TestPrintPlatformStatusBootyImage(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{platform.BootyImageDefault, "Booty image: registry.example/booty:abc (default)\n"},
		// A record without a source predates them: only given images
		// were recorded.
		{"", "Booty image: registry.example/booty:abc (given)\n"},
	} {
		var st platformStatusAPI
		st.State.Bootstrap.Phase = "ready"
		st.State.Bootstrap.BootyImage = "registry.example/booty:abc"
		st.State.Bootstrap.BootyImageSource = tc.source
		var out strings.Builder
		printPlatformStatus(&out, &st)
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("source %q: platform status lacks %q:\n%s", tc.source, tc.want, out.String())
		}
	}
	help := newPlatformBootstrapCmd(&cliOptions{}).Flags().Lookup("booty-image").Usage
	for _, want := range []string{"Renovate", "ZFS agent", "$BOOTY_IMAGE"} {
		if !strings.Contains(help, want) {
			t.Errorf("--booty-image help lacks %q: %s", want, help)
		}
	}
}

// Spegel stays "on" in solo but deploys only in fleet mode (#184), so
// `platform addons` and `status` say so until the platform is promoted.
func TestPlatformAddonsSpegelFleetOnlyHint(t *testing.T) {
	for _, tc := range []struct {
		mode platform.Mode
		hint bool
	}{
		{platform.ModeSolo, true},
		{platform.ModeFleet, false},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			var st platformStatusAPI
			st.State = platform.DefaultState(tc.mode, "192.0.2.10")
			raw, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			srv, _ := stubPlatformServer(t, nil, string(raw))
			out, err := runCLI(t, "", "--server", srv.URL, "platform", "addons")
			if err != nil {
				t.Fatalf("platform addons: %v\n%s", err, out)
			}
			var row string
			for line := range strings.Lines(out) {
				if f := strings.Fields(line); len(f) > 1 && f[0] == "spegel" {
					row = line
				}
			}
			if f := strings.Fields(row); len(f) < 2 || f[1] != "on" {
				t.Fatalf("spegel row %q, want STATE on:\n%s", row, out)
			}
			if got := strings.Contains(row, "(fleet only: deploys at fleet promote)"); got != tc.hint {
				t.Errorf("spegel row %q: fleet-only hint = %v, want %v", row, got, tc.hint)
			}
			out, err = runCLI(t, "", "--server", srv.URL, "status")
			if err != nil {
				t.Fatalf("status: %v\n%s", err, out)
			}
			if got := strings.Contains(out, "spegel=on (fleet only)"); got != tc.hint {
				t.Errorf("status fleet-only hint = %v, want %v:\n%s", got, tc.hint, out)
			}
		})
	}
}
