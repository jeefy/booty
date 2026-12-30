package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

func TestSoloToFleetRatchet(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatalf("Open solo: %v", err)
	}
	if m.Mode() != ModeSolo {
		t.Fatalf("mode = %q, want solo", m.Mode())
	}

	// Enrollment tokens are refused in solo mode.
	if _, _, err := m.MintEnrollmentToken(time.Hour, "test"); !errors.Is(err, ErrNotFleetMode) {
		t.Fatalf("MintEnrollmentToken in solo = %v, want ErrNotFleetMode", err)
	}

	// Promotion without confirmation is refused.
	if _, err := m.Promote(PromoteRequest{Confirm: false}); !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("Promote without confirm = %v, want ErrConfirmationRequired", err)
	}

	// Promotion with loopback endpoint is refused.
	if _, err := m.Promote(PromoteRequest{Confirm: true, Endpoint: "127.0.0.1"}); !errors.Is(err, ErrUnreachableEndpoint) {
		t.Fatalf("Promote with loopback = %v, want ErrUnreachableEndpoint", err)
	}

	// Valid promotion transitions solo -> fleet and mints an enrollment token.
	res, err := m.Promote(PromoteRequest{
		Confirm:     true,
		MetalLBPool: "192.168.50.200-192.168.50.220",
		Monitoring:  MonitoringPrometheus,
	})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if res.State.Mode != ModeFleet || res.State.PromotedAt == "" {
		t.Fatalf("unexpected promoted state: %+v", res.State)
	}
	if res.State.Networking.MetalLBPool != "192.168.50.200-192.168.50.220" || res.State.Monitoring != MonitoringPrometheus {
		t.Fatalf("optional fleet upgrades not persisted: %+v", res.State)
	}
	if !strings.HasPrefix(res.EnrollmentToken, enrollmentPrefix) {
		t.Fatalf("unexpected enrollment token: %q", res.EnrollmentToken)
	}

	// Promoting again fails with ErrAlreadyFleet.
	if _, err := m.Promote(PromoteRequest{Confirm: true}); !errors.Is(err, ErrAlreadyFleet) {
		t.Fatalf("second Promote = %v, want ErrAlreadyFleet", err)
	}

	// Downgrading fleet -> solo via Save is refused.
	bad := res.State
	bad.Mode = ModeSolo
	if err := m.Save(bad); !errors.Is(err, ErrDowngradeUnsupported) {
		t.Fatalf("Save fleet->solo = %v, want ErrDowngradeUnsupported", err)
	}

	// Re-opening persisted fleet state with --platform=solo (the env file
	// written by `bootyctl up`) keeps fleet mode instead of crash-looping.
	if mSolo, err := Open(dir, ModeSolo, "192.168.50.10"); err != nil || mSolo.Mode() != ModeFleet {
		t.Fatalf("Open fleet dir as solo = (%v, %v), want fleet manager", mSolo, err)
	}

	// Re-opening persisted fleet state with ModeFleet succeeds and retains token.
	m2, err := Open(dir, ModeFleet, "")
	if err != nil {
		t.Fatalf("reopen fleet: %v", err)
	}
	if err := m2.ValidateEnrollmentToken(res.EnrollmentToken); err != nil {
		t.Fatalf("persisted token failed validation: %v", err)
	}

	// Raw token must never be written to enrollment.json on disk.
	rawFile, err := os.ReadFile(filepath.Join(dir, EnrollmentFileName))
	if err != nil {
		t.Fatalf("reading enrollment.json: %v", err)
	}
	if strings.Contains(string(rawFile), res.EnrollmentToken) {
		t.Fatal("raw enrollment token must not be stored in plaintext on disk")
	}
}

func TestEnrollmentTokenExpiryAndRevoke(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	m, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	m.nowFunc = func() time.Time { return now }
	if _, err := m.Promote(PromoteRequest{Confirm: true}); err != nil {
		t.Fatal(err)
	}

	tok, _, err := m.MintEnrollmentToken(time.Hour, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateEnrollmentToken(tok); err != nil {
		t.Fatalf("fresh token invalid: %v", err)
	}
	if err := m.ValidateEnrollmentToken("btj_wrong"); !errors.Is(err, ErrInvalidEnrollmentToken) {
		t.Fatalf("wrong token = %v, want ErrInvalidEnrollmentToken", err)
	}

	now = now.Add(2 * time.Hour)
	if err := m.ValidateEnrollmentToken(tok); !errors.Is(err, ErrInvalidEnrollmentToken) {
		t.Fatalf("expired token = %v, want ErrInvalidEnrollmentToken", err)
	}

	tok2, _, err := m.MintEnrollmentToken(time.Hour, "worker-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RevokeEnrollmentTokens(); err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateEnrollmentToken(tok2); !errors.Is(err, ErrInvalidEnrollmentToken) {
		t.Fatalf("revoked token = %v, want ErrInvalidEnrollmentToken", err)
	}
}

// TestPromoteRejectsInvalidPool: a pool Promote is given goes through
// ValidateState, so one that does not parse is refused and the platform
// stays in solo mode.
func TestPromoteRejectsInvalidPool(t *testing.T) {
	m, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(PromoteRequest{Confirm: true, MetalLBPool: "garbage"}); err == nil || !strings.Contains(err.Error(), `invalid metallbPool "garbage"`) {
		t.Fatalf("Promote with pool garbage = %v, want the invalid metallbPool error", err)
	}
	if st := m.State(); st.Mode != ModeSolo || st.Networking.MetalLBPool != "" {
		t.Fatalf("a refused promote changed the state: mode %q, pool %q", st.Mode, st.Networking.MetalLBPool)
	}
}

// TestPromoteRejectsPoolOnAdGuardIP: Promote itself, under its lock, refuses
// a pool whose first address, the ingress VIP, is a pinned AdGuard IP (D-B7).
func TestPromoteRejectsPoolOnAdGuardIP(t *testing.T) {
	m, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := m.State()
	st.Addons.DNS.AdGuardIP = "192.168.50.230"
	if err := m.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(PromoteRequest{Confirm: true, MetalLBPool: "192.168.50.230-192.168.50.240"}); err == nil || !strings.Contains(err.Error(), "dns.adguardIP 192.168.50.230 is the ingress VIP") {
		t.Fatalf("Promote with the VIP on adguardIP = %v, want the ingress VIP error", err)
	}
	if st := m.State(); st.Mode != ModeSolo || st.Networking.MetalLBPool != "" {
		t.Fatalf("a refused promote changed the state: mode %q, pool %q", st.Mode, st.Networking.MetalLBPool)
	}
}

func TestHostUnitsAndLocalPathManifest(t *testing.T) {
	unit := SoloControllerUnit("", nil)
	if strings.Contains(unit, "--single") {
		t.Fatalf("solo controller unit must NOT pass --single (blocks scaling to fleet): %s", unit)
	}
	for _, want := range []string{"--enable-worker", "--no-taints", "--disable-components=helm,autopilot"} {
		if !strings.Contains(unit, want) {
			t.Errorf("solo controller unit missing %q:\n%s", want, unit)
		}
	}

	env := RenderBootyEnv(BootyServiceConfig{ServerIP: "192.168.50.10"})
	for _, want := range []string{"BOOTY_PLATFORM=solo", "BOOTY_CNI=cilium", "BOOTY_CLUSTERDISTRIBUTION=k0s", "BOOTY_CONTROLPLANE=managed"} {
		if !strings.Contains(env, want) {
			t.Errorf("booty env missing %q:\n%s", want, env)
		}
	}

	// Verify every document in LocalPathManifest applies cleanly through k8s.Client.ApplyYAML.
	api, client, _ := fake.New(t)
	if err := client.ApplyYAML(context.Background(), LocalPathManifest(""), "booty"); err != nil {
		t.Fatalf("ApplyYAML(LocalPathManifest): %v", err)
	}
	if len(api.Applied["/apis/storage.k8s.io/v1/storageclasses/local-path"]) != 1 {
		t.Fatalf("local-path StorageClass not applied: %v", api.Applied)
	}
	if len(api.Applied["/apis/apps/v1/namespaces/local-path-storage/deployments/local-path-provisioner"]) != 1 {
		t.Fatalf("local-path-provisioner Deployment not applied: %v", api.Applied)
	}
}

func TestOpenFreshFleetRequiresPromotion(t *testing.T) {
	if _, err := Open(t.TempDir(), ModeFleet, "10.0.0.1"); !errors.Is(err, ErrFleetRequiresPromotion) {
		t.Fatalf("Open fresh dir as fleet = %v, want ErrFleetRequiresPromotion", err)
	}
}
