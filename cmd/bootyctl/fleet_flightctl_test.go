package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func stubFlightctlServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.Method+" "+r.URL.Path] = string(b)
		got[r.URL.Path+"?"] = r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/fleet/enrollmentrequests":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"dev1","creationTimestamp":"2026-12-01T10:00:00Z"},"spec":{"labels":{"hw":"x"}},"state":"Pending"}]}`))
		case "POST /api/fleet/enrollmentrequests/dev1/approve":
			_, _ = w.Write([]byte(`{"approved":true,"labels":{"fleet":"bluefin","ring":"canary"}}`))
		case "POST /api/fleet/enrollmentrequests/dev1/deny":
			_, _ = w.Write([]byte(`{"approved":false}`))
		case "POST /api/fleet/enrollment-bundles":
			png := base64.StdEncoding.EncodeToString([]byte("\x89PNGfake"))
			_, _ = w.Write([]byte(`{"csrName":"booty-enrollment-1","configYAML":"enrollment-service: {}\n","ignition":"{}","shellCommand":"echo x","installCommand":"curl x | sudo sh","qrPNG":"` + png + `","expiresAt":"2026-12-08T00:00:00Z"}`))
		case "GET /api/fleet/devices":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"ws1","labels":{"ring":"canary","old":"1"}},"status":{"summary":{"status":"Online"},"updated":{"status":"UpToDate"},"lastSeen":"2026-12-01T10:00:00Z"}}]}`))
		case "GET /api/fleet/devices/ws1":
			_, _ = w.Write([]byte(`{"metadata":{"name":"ws1","labels":{"ring":"canary","old":"1"}}}`))
		case "PUT /api/fleet/devices/ws1/labels":
			_, _ = w.Write(b)
		case "GET /api/fleet/fleets":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"bluefin"},"spec":{"selector":{"matchLabels":{"fleet":"bluefin"}}}}]}`))
		case "GET /api/fleet/fleets/bluefin/rollout":
			_, _ = w.Write([]byte(`{"state":"Suspended","templateVersion":"v2","devices":2,"upToDate":1,"batches":[{"name":"batch 1","state":"Suspended","selector":"ring=canary","successThreshold":"90%","matching":2,"updated":1}]}`))
		case "POST /api/fleet/fleets/bluefin/rollback":
			_, _ = w.Write([]byte(`{"mode":"patch","gitops":{"resourceSync":"rs","repositoryURL":"https://git.example/f","path":"/f","patch":"spec:\n  x: 1\n","message":"commit this"}}`))
		case "POST /api/fleet/fleets/bluefin/resume":
			_, _ = w.Write([]byte(`{"mode":"applied","fleet":{"metadata":{"name":"bluefin"}}}`))
		case "GET /api/fleet/events":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"creationTimestamp":"2026-12-01T10:00:00Z"},"involvedObject":{"kind":"Device","name":"ws1"},"reason":"DeviceConnected","type":"Normal","message":"hi"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestFleetFlightctlCLI(t *testing.T) {
	srv, got := stubFlightctlServer(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runCLI(t, "", append([]string{"--server", srv.URL, "fleet"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	if out := run("enrollments", "list"); !strings.Contains(out, "dev1") || !strings.Contains(out, "hw=x") || got["/api/fleet/enrollmentrequests?"] != "state=pending" {
		t.Fatalf("list:\n%s", out)
	}
	run("enrollments", "list", "--state", "all")
	if got["/api/fleet/enrollmentrequests?"] != "" {
		t.Fatalf("all sent %q", got["/api/fleet/enrollmentrequests?"])
	}
	if out := run("enrollments", "approve", "dev1", "--fleet", "bluefin", "--ring", "canary", "--gpu", "nvidia", "-l", "site=home"); !strings.Contains(out, "approved dev1") {
		t.Fatalf("approve:\n%s", out)
	}
	var body struct {
		Labels map[string]string `json:"labels"`
		Fleet  string            `json:"fleet"`
	}
	_ = json.Unmarshal([]byte(got["POST /api/fleet/enrollmentrequests/dev1/approve"]), &body)
	if body.Fleet != "bluefin" || body.Labels["ring"] != "canary" || body.Labels["gpu"] != "nvidia" || body.Labels["site"] != "home" {
		t.Fatalf("approve body %+v", body)
	}
	run("enrollments", "deny", "dev1")

	if out := run("bundle", "--ttl", "24h", "-l", "site=home"); !strings.HasSuffix(out, "enrollment-service: {}\n") {
		t.Fatalf("bundle %q", out)
	}
	if !strings.Contains(got["POST /api/fleet/enrollment-bundles"], `"ttl":"24h"`) {
		t.Fatalf("bundle body %s", got["POST /api/fleet/enrollment-bundles"])
	}
	png := filepath.Join(t.TempDir(), "qr.png")
	run("bundle", "--format", "qr", "-o", png)
	if b, _ := os.ReadFile(png); !strings.HasPrefix(string(b), "\x89PNG") {
		t.Fatal("qr not written")
	}
	if _, err := runCLI(t, "", "--server", srv.URL, "fleet", "bundle", "--format", "qr"); err == nil {
		t.Fatal("qr to stdout accepted")
	}

	if out := run("devices", "list", "--status", "Online", "-l", "ring=canary"); !strings.Contains(out, "ws1") || !strings.Contains(out, "UpToDate") {
		t.Fatalf("devices:\n%s", out)
	}
	if q := got["/api/fleet/devices?"]; !strings.Contains(q, "status=Online") || !strings.Contains(q, "labelSelector=ring%3Dcanary") {
		t.Fatalf("devices query %s", q)
	}
	run("devices", "label", "ws1", "ring=stable", "old-")
	if b := got["PUT /api/fleet/devices/ws1/labels"]; b != `{"labels":{"ring":"stable"}}` {
		t.Fatalf("label body %s", b)
	}
	if out := run("fleets", "rollout", "bluefin"); !strings.Contains(out, "Suspended") || !strings.Contains(out, "1/2") {
		t.Fatalf("rollout:\n%s", out)
	}
	if out := run("fleets", "rollback", "bluefin", "--to", "v1", "--confirm", "bluefin"); !strings.Contains(out, "git.example") || !strings.Contains(got["POST /api/fleet/fleets/bluefin/rollback"], `"templateVersion":"v1"`) {
		t.Fatalf("rollback:\n%s", out)
	}
	if out := run("fleets"); !strings.Contains(out, "fleet=bluefin") {
		t.Fatalf("fleets:\n%s", out)
	}
	if out := run("events", "--device", "ws1", "--since", "1h"); !strings.Contains(out, "DeviceConnected") || !strings.Contains(got["/api/fleet/events?"], "device=ws1") {
		t.Fatalf("events:\n%s", out)
	}
}

// TestFleetsRollbackResumeOverrideImageCheck checks that rollback and
// resume send --override-image-check as imageCheckOverride, as apply does
// (F8), and send none without the flag.
func TestFleetsRollbackResumeOverrideImageCheck(t *testing.T) {
	srv, got := stubFlightctlServer(t)
	for _, tc := range []struct {
		sub  string
		args []string
		want string
	}{
		{"rollback", []string{"bluefin", "--to", "v1", "--confirm", "bluefin"}, "git.example"},
		{"resume", []string{"bluefin", "--confirm", "bluefin"}, "resumed bluefin"},
	} {
		key := "POST /api/fleet/fleets/bluefin/" + tc.sub
		base := append([]string{"--server", srv.URL, "fleet", "fleets", tc.sub}, tc.args...)
		out, err := runCLI(t, "", base...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", tc.sub, err, out)
		}
		if strings.Contains(got[key], "imageCheckOverride") {
			t.Errorf("%s without --override-image-check sent %s", tc.sub, got[key])
		}
		out, err = runCLI(t, "", append(base, "--override-image-check", "quay.io/x:1")...)
		if err != nil {
			t.Fatalf("%s --override-image-check: %v\n%s", tc.sub, err, out)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s --override-image-check printed %q, want %q", tc.sub, out, tc.want)
		}
		if !strings.Contains(got[key], `"imageCheckOverride":"quay.io/x:1"`) {
			t.Errorf("%s body %s, want imageCheckOverride quay.io/x:1", key, got[key])
		}
	}
}
