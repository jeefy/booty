package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/cluster"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/pki"
	"github.com/jeefy/booty/pkg/cluster/token"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/spf13/viper"
)

func setupPlatformServer(t *testing.T, mode platform.Mode) (http.Handler, *platform.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(config.DataDir, dir)
	viper.Set(config.HardwareMap, "hardware.json")
	viper.Set(config.ServerIP, "192.168.50.10")
	viper.Set(config.HttpPort, 8080)
	viper.Set(config.ServerHttpPort, 8080)
	viper.Set(config.K0sVersion, k0s.DefaultVersion)

	if err := hardware.Load(); err != nil {
		t.Fatalf("hardware.Load: %v", err)
	}
	t.Cleanup(func() { _ = hardware.Close() })

	ca, err := pki.LoadOrCreate(filepath.Join(dir, "cluster", "pki"))
	if err != nil {
		t.Fatalf("pki.LoadOrCreate: %v", err)
	}
	tokStore, err := token.Open(filepath.Join(dir, "cluster", "tokens.json"))
	if err != nil {
		t.Fatalf("token.Open: %v", err)
	}
	cm := &cluster.Manager{
		Settings: cluster.Settings{
			Distribution: cluster.K0s,
			ControlPlane: cluster.Managed,
			Endpoint:     "192.168.50.10",
			K0sVersion:   k0s.DefaultVersion,
		},
		PKI:    ca,
		Tokens: tokStore,
	}
	pm, err := platform.Open(filepath.Join(dir, config.PlatformDir), mode, "192.168.50.10")
	if err != nil {
		t.Fatalf("platform.Open: %v", err)
	}
	h := NewHandler(Options{Cluster: cm, Platform: pm})
	return h, pm, dir
}

func TestPlatformEndpointsSoloToFleetAndEnrollment(t *testing.T) {
	h, pm, dir := setupPlatformServer(t, platform.ModeSolo)

	// /data/platform/state.json must be denied.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/data/platform/state.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /data/platform/state.json = %d, want 404", rec.Code)
	}

	// GET /platform/status reports solo + canPromote + warnings.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/platform/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /platform/status = %d: %s", rec.Code, rec.Body.String())
	}
	var st platformStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.State.Mode != platform.ModeSolo || !st.CanPromote || st.CanDowngrade || len(st.PromoteWarnings) == 0 {
		t.Fatalf("unexpected solo status: %+v", st)
	}

	// Fleet endpoints must return 409 Conflict in solo mode.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/fleet/token", `{}`},
		{http.MethodPost, "/fleet/enroll", `{}`},
		{http.MethodGet, "/fleet/k0s", ``},
		{http.MethodGet, "/fleet/join.sh", ``},
	} {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s %s in solo = %d, want 409", tc.method, tc.path, rec.Code)
		}
	}

	// GET /cluster/kubeconfig works in solo mode and returns admin kubeconfig YAML.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cluster/kubeconfig", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://192.168.50.10:6443") {
		t.Fatalf("GET /cluster/kubeconfig = %d: %s", rec.Code, rec.Body.String())
	}

	// Promote without confirm -> 409.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/promote", strings.NewReader(`{"confirm":false}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("promote without confirm = %d, want 409", rec.Code)
	}

	// Promote with confirm -> 200 and returns enrollment token.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/promote", strings.NewReader(`{"confirm":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("promote = %d: %s", rec.Code, rec.Body.String())
	}
	var promoted platform.PromoteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &promoted); err != nil {
		t.Fatal(err)
	}
	if promoted.State.Mode != platform.ModeFleet || promoted.EnrollmentToken == "" {
		t.Fatalf("unexpected promote result: %+v", promoted)
	}

	// Attempting downgrade via /platform/mode -> 409.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/mode", strings.NewReader(`{"mode":"solo"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("downgrade fleet->solo = %d, want 409", rec.Code)
	}

	// Cache a fake k0s binary so /fleet/k0s serves it and /fleet/enroll advertises /fleet/k0s.
	binPath := filepath.Join(dir, "cluster", "bin", "k0s")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("fake-k0s-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Bad enrollment token -> 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet/enroll", strings.NewReader(`{"token":"btj_bad","mac":"aa:bb:cc:dd:ee:01","hostname":"worker-1"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token enroll = %d, want 401", rec.Code)
	}

	// Valid enrollment registers the Linux worker and returns a k0s worker join token.
	enrollBody, _ := json.Marshal(fleetEnrollRequest{
		Token:    promoted.EnrollmentToken,
		MAC:      "AA:BB:CC:DD:EE:01",
		Hostname: "worker-1",
		OSPretty: "Ubuntu 24.04 LTS",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet/enroll", bytes.NewReader(enrollBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid enroll = %d: %s", rec.Code, rec.Body.String())
	}
	var enrolled fleetEnrollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &enrolled); err != nil {
		t.Fatal(err)
	}
	if enrolled.JoinToken == "" || enrolled.K0sURL != "http://192.168.50.10:8080/fleet/k0s?arch=amd64" {
		t.Fatalf("unexpected enroll response: %+v", enrolled)
	}
	host, ok := hardware.Get("aa:bb:cc:dd:ee:01")
	if !ok || host.OS != hardware.OSLinux || host.Role != hardware.RoleWorker || host.Hostname != "worker-1" {
		t.Fatalf("enrolled host not recorded in hardware DB: %+v (ok=%v)", host, ok)
	}

	// Enrolled OSLinux host can be edited via /register without 400 invalid os.
	host.Hostname = "worker-1-renamed"
	editBody, _ := json.Marshal(host)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(editBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("editing enrolled OSLinux host failed: %d %s", rec.Code, rec.Body.String())
	}

	// Enrolling an arm64 worker when only amd64 k0s is cached must return arm64 upstream URL (not amd64 binary).
	// Tokens are single-use: replaying the first one must fail.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet/enroll", bytes.NewReader(enrollBody)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed token = %d, want 401", rec.Code)
	}
	armTok, _, err := pm.MintEnrollmentToken(0, "arm")
	if err != nil {
		t.Fatal(err)
	}
	armBody, _ := json.Marshal(fleetEnrollRequest{
		Token:    armTok,
		MAC:      "AA:BB:CC:DD:EE:02",
		Hostname: "pi-worker-1",
		Arch:     "arm64",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet/enroll", bytes.NewReader(armBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("arm64 enroll = %d: %s", rec.Code, rec.Body.String())
	}
	var armEnrolled fleetEnrollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &armEnrolled); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(armEnrolled.K0sURL, "-arm64") || armEnrolled.K0sSHA256 != "" {
		t.Fatalf("expected upstream arm64 k0s URL with unpinned SHA256, got %+v", armEnrolled)
	}

	// Invalid hostname on enroll is rejected.
	badTok, _, err := pm.MintEnrollmentToken(0, "bad")
	if err != nil {
		t.Fatal(err)
	}
	badHostBody, _ := json.Marshal(fleetEnrollRequest{
		Token:    badTok,
		MAC:      "AA:BB:CC:DD:EE:03",
		Hostname: "bad;rm -rf /",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet/enroll", bytes.NewReader(badHostBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid hostname on enroll, got %d", rec.Code)
	}

	// GET /fleet/k0s returns the cached binary for amd64 and 404 for uncached arm64.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fleet/k0s", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "fake-k0s-binary" {
		t.Fatalf("GET /fleet/k0s = %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fleet/k0s?arch=arm64", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /fleet/k0s?arch=arm64 = %d, want 404", rec.Code)
	}

	// GET /fleet/join.sh works in fleet mode and ignores unsafe Host headers.
	req := httptest.NewRequest(http.MethodGet, "/fleet/join.sh", nil)
	req.Host = "evil.com$(id)"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bootyctl") || strings.Contains(rec.Body.String(), "$(id)") {
		t.Fatalf("GET /fleet/join.sh = %d body=%s", rec.Code, rec.Body.String())
	}
}
