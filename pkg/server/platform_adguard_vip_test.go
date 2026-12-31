package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// newAdGuardVIPTestServer opens a fresh solo platform state with the MetalLB
// pool 192.168.50.200-192.168.50.220, so the ingress VIP is 192.168.50.200.
func newAdGuardVIPTestServer(t *testing.T) (*platform.Manager, http.Handler) {
	t.Helper()
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	return pm, NewHandler(Options{Platform: pm})
}

// TestPlatformConfigRejectsAdGuardOnIngressVIP: an AdGuard LoadBalancer IP
// equal to the ingress VIP would take the address DNS hands out for every
// platform host, so the API refuses it (D-B7).
func TestPlatformConfigRejectsAdGuardOnIngressVIP(t *testing.T) {
	pm, h := newAdGuardVIPTestServer(t)
	for _, body := range []string{
		`{"addons":{"dns":{"adguardEnabled":true,"adguardIP":"192.168.50.200"}}}`,
		`{"addons":{"dns":{"adguardSecondaryIP":" 192.168.50.200"}}}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "is the ingress VIP") {
			t.Fatalf("POST %s = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	if dns := pm.State().Addons.DNS; dns.AdGuardIP != "" || dns.AdGuardSecondaryIP != "" {
		t.Fatalf("a rejected request changed the AdGuard IPs: %+v", dns)
	}

	// Moving the pool so its first address lands on AdGuard is refused too.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(`{"addons":{"dns":{"adguardIP":"192.168.50.201"}}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("adguardIP off the VIP = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(`{"metallbPool":"192.168.50.201-192.168.50.220"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "dns.adguardIP 192.168.50.201 is the ingress VIP") {
		t.Fatalf("pool moved onto adguardIP = %d: %s", rec.Code, rec.Body.String())
	}
	if pool := pm.State().Networking.MetalLBPool; pool != "192.168.50.200-192.168.50.220" {
		t.Fatalf("a rejected request changed the pool to %q", pool)
	}
}

// TestPlatformConfigKeepsExistingAdGuardVIPClashEditable: only what a
// request changes is checked, not ValidateState, so a state saved with the
// clash by an older Booty can still change unrelated settings and fix the
// clash. The web UI's DNS form sends the current AdGuard IP back unchanged,
// and the CLI may repeat the current pool; neither is refused.
func TestPlatformConfigKeepsExistingAdGuardVIPClashEditable(t *testing.T) {
	pm, h := newAdGuardVIPTestServer(t)
	st := pm.State()
	st.Addons.DNS.AdGuardIP = "192.168.50.200"
	if err := pm.Save(st); err != nil {
		t.Fatalf("Save with the clash: %v", err)
	}
	for _, body := range []string{
		`{"monitoring":"prometheus"}`,
		`{"addons":{"dns":{"adguardIP":"192.168.50.200","upstreams":["9.9.9.9"]}}}`,
		`{"metallbPool":"192.168.50.200-192.168.50.220"}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s with an existing clash = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	if st := pm.State(); st.Monitoring != platform.MonitoringPrometheus || strings.Join(st.Addons.DNS.Upstreams, ",") != "9.9.9.9" {
		t.Fatalf("the accepted requests were not saved: monitoring %q, upstreams %v", st.Monitoring, st.Addons.DNS.Upstreams)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(`{"addons":{"dns":{"adguardIP":"192.168.50.201"}}}`)))
	if rec.Code != http.StatusOK || pm.State().Addons.DNS.AdGuardIP != "192.168.50.201" {
		t.Fatalf("fixing the clash = %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPlatformPromoteRejectsPoolOnAdGuardIP: promote may set the pool, so it
// runs the same check (D-B7).
func TestPlatformPromoteRejectsPoolOnAdGuardIP(t *testing.T) {
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Addons.DNS.AdGuardIP = "192.168.50.230"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Options{Platform: pm})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/promote", strings.NewReader(`{"confirm":true,"metallbPool":"192.168.50.230-192.168.50.240"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "dns.adguardIP 192.168.50.230 is the ingress VIP") {
		t.Fatalf("promote with the pool on adguardIP = %d: %s", rec.Code, rec.Body.String())
	}
	if pm.Mode() != platform.ModeSolo {
		t.Fatalf("a rejected promote changed the mode to %q", pm.Mode())
	}
}

// TestPlatformPromoteKeepsExistingAdGuardVIPClash: the web UI's promote form
// sends the current pool back, so promote checks the pool only when it moves
// the ingress VIP (D-B7).
func TestPlatformPromoteKeepsExistingAdGuardVIPClash(t *testing.T) {
	pm, h := newAdGuardVIPTestServer(t)
	st := pm.State()
	st.Addons.DNS.AdGuardIP = "192.168.50.200"
	if err := pm.Save(st); err != nil {
		t.Fatalf("Save with the clash: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/promote", strings.NewReader(`{"confirm":true,"metallbPool":"192.168.50.200-192.168.50.220"}`)))
	if rec.Code != http.StatusOK || pm.Mode() != platform.ModeFleet {
		t.Fatalf("promote with the unchanged pool = %d, mode %q: %s", rec.Code, pm.Mode(), rec.Body.String())
	}
}
