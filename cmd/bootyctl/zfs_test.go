package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func stubZFSServer(t *testing.T) (*httptest.Server, map[string]string) {
	t.Helper()
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got[r.URL.Path] = string(b)
		got[r.URL.Path+"?"] = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/zfs/pools":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"tank"},"spec":{"nodeName":"n1"},"status":{"health":"ONLINE"}}]}`))
		case "/api/zfs/jobs":
			var req map[string]any
			_ = json.Unmarshal(b, &req)
			p := `{"kind":"ZFSJob","cli":"zpool scrub tank","findings":[],"confirmName":"tank"}`
			if req["confirm"] != "tank" && req["dryRun"] != true {
				w.WriteHeader(422)
				_, _ = w.Write([]byte(`{"error":"typed confirmation does not match","preview":` + p + `}`))
				return
			}
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"namespace":"booty-zfs","name":"pool-scrub-x","preview":` + p + `}`))
		case "/api/zfs/snapshots/browse":
			_, _ = w.Write([]byte(`[{"name":"a.txt"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestZFSCLI(t *testing.T) {
	srv, got := stubZFSServer(t)
	out, err := runCLI(t, "", "--server", srv.URL, "zfs", "list", "pools")
	if err != nil || !strings.Contains(out, "tank") || !strings.Contains(out, "ONLINE") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "", "--server", srv.URL, "zfs", "job", "create", "pool.scrub", "--target", "ZFSPool/tank"); err == nil {
		t.Fatalf("unconfirmed job accepted:\n%s", out)
	}
	out, err = runCLI(t, "", "--server", srv.URL, "zfs", "job", "create", "pool.scrub", "--target", "ZFSPool/tank", "--confirm", "tank")
	if err != nil || !strings.Contains(out, "pool-scrub-x") || !strings.Contains(out, "zpool scrub tank") {
		t.Fatalf("job: %v\n%s", err, out)
	}
	if !strings.Contains(got["/api/zfs/jobs"], `"targetRef":{"kind":"ZFSPool","name":"tank"}`) {
		t.Errorf("job body %s", got["/api/zfs/jobs"])
	}
	out, err = runCLI(t, "", "--server", srv.URL, "zfs", "snapshots", "browse", "tank/data", "daily")
	if err != nil || !strings.Contains(out, "a.txt") || got["/api/zfs/snapshots/browse?"] != "dataset=tank%2Fdata&snapshot=daily" {
		t.Fatalf("browse: %v %q\n%s", err, got["/api/zfs/snapshots/browse?"], out)
	}
	if _, err := runCLI(t, "", "--server", srv.URL, "zfs", "list", "bogus"); err == nil {
		t.Fatal("bogus resource accepted")
	}
}

func TestZFSStatusProgressPct(t *testing.T) {
	for _, tc := range []struct {
		st   map[string]any
		want string
	}{
		{map[string]any{"phase": "Running", "progressPct": "42.50"}, "Running 42.50%"},
		{map[string]any{"phase": "Succeeded", "progressPct": "100.00"}, "Succeeded 100.00%"},
		{map[string]any{"phase": "Pending"}, "Pending"},
		{map[string]any{"health": "ONLINE"}, "ONLINE"},
		{map[string]any{"state": "Idle"}, "Idle"},
		{nil, "-"},
	} {
		if got := zfsStatus(tc.st); got != tc.want {
			t.Errorf("zfsStatus(%v) = %q, want %q", tc.st, got, tc.want)
		}
	}
}

// TestZFSJobCreateFlagHelp: --target takes the object name that
// `bootyctl zfs list` prints, and a device's typed confirmation is the base
// name of its /dev/disk/by-id path (Z6).
func TestZFSJobCreateFlagHelp(t *testing.T) {
	create, _, err := newZFSJobCmd(&cliOptions{}).Find([]string{"create"})
	if err != nil {
		t.Fatal(err)
	}
	if u := create.Flags().Lookup("target").Usage; !strings.Contains(u, "object name") || !strings.Contains(u, "bootyctl zfs list") {
		t.Errorf("--target help %q does not say it takes the object name from bootyctl zfs list", u)
	}
	if u := create.Flags().Lookup("confirm").Usage; !strings.Contains(u, "/dev/disk/by-id base name") {
		t.Errorf("--confirm help %q does not name a device's /dev/disk/by-id base name", u)
	}
}
