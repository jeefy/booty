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
	"testing"
)

// stubPlatformServer records the last request body per path and answers
// /platform/config with the given warnings.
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
		case "/platform/bootstrap":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{}`))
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

func TestPlatformBootstrapAndStatus(t *testing.T) {
	status := `{"state":{"mode":"solo","bootstrap":{"phase":"failed","lastError":"argo timeout","steps":[{"name":"argocd","status":"failed"}]}}}`
	srv, got := stubPlatformServer(t, nil, status)
	out, err := runCLI(t, "", "--server", srv.URL, "platform", "bootstrap", "--repo", "me/lab", "--watch")
	if err == nil || !strings.Contains(err.Error(), "argo timeout") {
		t.Fatalf("failed bootstrap must exit non-zero: %v\n%s", err, out)
	}
	if got["/platform/bootstrap"]["repo"] != "me/lab" {
		t.Fatalf("bootstrap body = %v", got["/platform/bootstrap"])
	}
	if !strings.Contains(out, "argocd") || !strings.Contains(out, "Bootstrap:   failed") {
		t.Fatalf("status output:\n%s", out)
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
