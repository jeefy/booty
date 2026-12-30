package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBaseDomainSimpleUsesIngressVIP: simple-exposure names resolve to the
// gateway, not to the node (B8). nip.io answers <vip>.nip.io with the VIP
// Envoy holds (B7).
func TestBaseDomainSimpleUsesIngressVIP(t *testing.T) {
	st := DefaultState(ModeSolo, "192.168.50.10")
	for _, tc := range []struct {
		name, pool, want string
	}{
		{"no pool", "", "192.168.50.10.nip.io"},
		{"range", "192.168.50.200-192.168.50.220", "192.168.50.200.nip.io"},
		{"CIDR", "192.168.50.192/27", "192.168.50.192.nip.io"},
		{"one address", "192.168.50.200", "192.168.50.200.nip.io"},
		// nip.io has no IPv6 names, so an IPv6 VIP keeps the endpoint's.
		{"IPv6 pool", "fd00::10-fd00::20", "192.168.50.10.nip.io"},
	} {
		st.Networking.MetalLBPool = tc.pool
		if got := st.BaseDomain(); got != tc.want {
			t.Errorf("%s: BaseDomain = %q, want %q", tc.name, got, tc.want)
		}
	}
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	if route := string(files["envoy-gateway/routes/argocd.yaml"]); !strings.Contains(route, "argocd.192.168.50.200.nip.io") {
		t.Fatalf("the Argo CD route does not use the ingress VIP's name:\n%s", route)
	}
	st.Networking.Exposure = ExposureCustom
	if got := st.BaseDomain(); got != "192.168.50.200.nip.io" {
		t.Errorf("custom without a domain: BaseDomain = %q, want the VIP's", got)
	}
	st.Networking.Domain = "home.example"
	st.Networking.SimpleDomain = "192.168.50.10.nip.io"
	if got := st.BaseDomain(); got != "home.example" {
		t.Errorf("custom domain: BaseDomain = %q", got)
	}
	st.Networking.Exposure = ExposureSimple
	if got := st.BaseDomain(); got != "192.168.50.10.nip.io" {
		t.Errorf("frozen domain: BaseDomain = %q, want the recorded 192.168.50.10.nip.io", got)
	}
}

// writeLegacyState writes the state.json an older Booty left for a
// simple-exposure install at the given bootstrap phase.
func writeLegacyState(t *testing.T, phase string) string {
	t.Helper()
	dir := t.TempDir()
	data := `{"mode":"solo","controlPlaneEndpoint":"192.168.50.10",` +
		`"networking":{"exposure":"simple","metallbPool":"192.168.50.200-192.168.50.220","tls":"local-ca"},` +
		`"bootstrap":{"phase":"` + phase + `"}}`
	if err := os.WriteFile(filepath.Join(dir, StateFileName), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestOpenFreezesLegacySimpleDomain: an install an older Booty bootstrapped
// keeps the endpoint names it was deployed with, through later endpoint and
// pool changes and restarts (D-B8). One that never bootstrapped gets the
// VIP's names.
func TestOpenFreezesLegacySimpleDomain(t *testing.T) {
	dir := writeLegacyState(t, "ready")
	pm, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if got := pm.State().BaseDomain(); got != "192.168.50.10.nip.io" {
		t.Fatalf("bootstrapped legacy install: BaseDomain = %q, want its endpoint name 192.168.50.10.nip.io", got)
	}
	st := pm.State()
	st.ControlPlaneEndpoint = "192.168.50.11"
	st.Networking.MetalLBPool = "192.168.50.230-192.168.50.240"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, ModeSolo, "192.168.50.11")
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.State().BaseDomain(); got != "192.168.50.10.nip.io" {
		t.Fatalf("after endpoint and pool changes: BaseDomain = %q, want 192.168.50.10.nip.io", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"simpleDomain": "192.168.50.10.nip.io"`) {
		t.Fatalf("state.json does not record the frozen domain:\n%s", data)
	}

	pending, err := Open(writeLegacyState(t, "pending"), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if got := pending.State(); got.Networking.SimpleDomain != "" || got.BaseDomain() != "192.168.50.200.nip.io" {
		t.Fatalf("never-bootstrapped install: simpleDomain %q, BaseDomain %q, want none and 192.168.50.200.nip.io", got.Networking.SimpleDomain, got.BaseDomain())
	}
}

// TestBootstrapFreezesSimpleDomain: a new bootstrap records the VIP's names,
// so a restart does not take the install for a legacy one, and a later pool
// change does not rename its hosts (D-B8).
func TestBootstrapFreezesSimpleDomain(t *testing.T) {
	for _, start := range []struct {
		name string
		run  func(*Manager) error
	}{
		{"MarkBootstrapRunning", func(pm *Manager) error { _, err := pm.MarkBootstrapRunning(); return err }},
		{"UpdateBootstrap", func(pm *Manager) error { return pm.UpdateBootstrap(BootstrapState{Phase: "running"}) }},
	} {
		dir := t.TempDir()
		pm, err := Open(dir, ModeSolo, "192.168.50.10")
		if err != nil {
			t.Fatal(err)
		}
		st := pm.State()
		st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
		if err := pm.Save(st); err != nil {
			t.Fatal(err)
		}
		if err := pm.UpdateBootstrap(BootstrapState{Phase: "pending"}); err != nil {
			t.Fatal(err)
		}
		if got := pm.State().Networking.SimpleDomain; got != "" {
			t.Fatalf("%s: a pending bootstrap froze %q", start.name, got)
		}
		if err := start.run(pm); err != nil {
			t.Fatal(err)
		}
		st = pm.State()
		if st.Networking.SimpleDomain != "192.168.50.200.nip.io" {
			t.Fatalf("%s: simpleDomain = %q, want 192.168.50.200.nip.io", start.name, st.Networking.SimpleDomain)
		}
		st.Networking.MetalLBPool = "192.168.50.230-192.168.50.240"
		if err := pm.Save(st); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(dir, ModeSolo, "192.168.50.10")
		if err != nil {
			t.Fatal(err)
		}
		if got := reopened.State().BaseDomain(); got != "192.168.50.200.nip.io" {
			t.Fatalf("%s: after a pool change and a restart, BaseDomain = %q, want 192.168.50.200.nip.io", start.name, got)
		}
	}

	// A custom domain is the user's to change, so nothing is recorded.
	pm, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.Exposure = ExposureCustom
	st.Networking.Domain = "home.example"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); err != nil {
		t.Fatal(err)
	}
	if got := pm.State().Networking.SimpleDomain; got != "" {
		t.Fatalf("custom domain: simpleDomain = %q, want none", got)
	}
}

// TestSwitchToSimpleExposureFreezesDomain: an install bootstrapped with a
// custom domain records nothing, so a later switch to simple exposure must
// record the names it then gets. Otherwise a restart takes it for a legacy
// install and renames its hosts to the endpoint's (D-B8).
func TestSwitchToSimpleExposureFreezesDomain(t *testing.T) {
	dir := t.TempDir()
	pm, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	st.Networking.Exposure = ExposureCustom
	st.Networking.Domain = "home.example"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); err != nil {
		t.Fatal(err)
	}
	if err := pm.UpdateBootstrap(BootstrapState{Phase: "ready"}); err != nil {
		t.Fatal(err)
	}
	if got := pm.State().Networking.SimpleDomain; got != "" {
		t.Fatalf("custom domain: simpleDomain = %q, want none", got)
	}
	if _, err := pm.UpdateConfig(func(s *State) error {
		s.Networking.Exposure = ExposureSimple
		s.Networking.Domain = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := pm.State().BaseDomain(); got != "192.168.50.200.nip.io" {
		t.Fatalf("after the switch to simple exposure: BaseDomain = %q, want 192.168.50.200.nip.io", got)
	}
	reopened, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.State().BaseDomain(); got != "192.168.50.200.nip.io" {
		t.Fatalf("after a restart: BaseDomain = %q, want 192.168.50.200.nip.io", got)
	}
}

// TestValidateStateChecksSimpleDomain: the recorded nip.io domain names
// every service route, so ValidateState checks it like networking.domain.
func TestValidateStateChecksSimpleDomain(t *testing.T) {
	st := DefaultState(ModeSolo, "192.0.2.10")
	st.Networking.SimpleDomain = "bad_label..nip.io"
	if err := ValidateState(st); err == nil || !strings.Contains(err.Error(), "networking.simpleDomain") {
		t.Fatalf("ValidateState with simpleDomain %q = %v, want a networking.simpleDomain error", st.Networking.SimpleDomain, err)
	}
	st.Networking.SimpleDomain = "192.0.2.200.nip.io"
	if err := ValidateState(st); err != nil {
		t.Fatalf("ValidateState with simpleDomain %q: %v", st.Networking.SimpleDomain, err)
	}
}

// TestFreezeTreatsBlankSimpleDomainAsNone: BaseDomain ignores a blank
// recorded domain, so the freeze helpers must too. Otherwise a bootstrapped
// install with simpleDomain " " is never frozen and its hosts follow the
// pool.
func TestFreezeTreatsBlankSimpleDomainAsNone(t *testing.T) {
	dir := t.TempDir()
	data := `{"mode":"solo","controlPlaneEndpoint":"192.168.50.10",` +
		`"networking":{"exposure":"simple","metallbPool":"192.168.50.200-192.168.50.220","tls":"local-ca","simpleDomain":" "},` +
		`"bootstrap":{"phase":"ready"}}`
	if err := os.WriteFile(filepath.Join(dir, StateFileName), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy, err := Open(dir, ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy.State().Networking.SimpleDomain; got != "192.168.50.10.nip.io" {
		t.Fatalf("Open of a bootstrapped state with a blank simpleDomain: simpleDomain = %q, want the endpoint's 192.168.50.10.nip.io", got)
	}

	pm, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	st.Networking.SimpleDomain = " "
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.MarkBootstrapRunning(); err != nil {
		t.Fatal(err)
	}
	if got := pm.State().Networking.SimpleDomain; got != "192.168.50.200.nip.io" {
		t.Fatalf("bootstrap with a blank simpleDomain: simpleDomain = %q, want the VIP's 192.168.50.200.nip.io", got)
	}
}

// TestFreezeSkipsInvalidSimpleDomain: a bracketed IPv6 endpoint yields no
// valid nip.io name ("[fd00::1]:6443" gives "[fd00.nip.io"). The freeze
// runs after ValidateState, so recording that name would let one save
// through and fail every later one. The freeze records nothing instead.
func TestFreezeSkipsInvalidSimpleDomain(t *testing.T) {
	const endpoint = "[fd00::1]:6443"
	if d := endpointNipDomain(endpoint); ValidateDomain(d) == nil {
		t.Fatalf("endpointNipDomain(%q) = %q is valid; the test needs an invalid one", endpoint, d)
	}
	for _, start := range []struct {
		name string
		open func(*testing.T) *Manager
	}{
		{"new bootstrap", func(t *testing.T) *Manager {
			pm, err := Open(t.TempDir(), ModeSolo, endpoint)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pm.MarkBootstrapRunning(); err != nil {
				t.Fatal(err)
			}
			return pm
		}},
		{"legacy install", func(t *testing.T) *Manager {
			dir := t.TempDir()
			data := `{"mode":"solo","controlPlaneEndpoint":"` + endpoint + `",` +
				`"networking":{"exposure":"simple","tls":"local-ca"},"bootstrap":{"phase":"ready"}}`
			if err := os.WriteFile(filepath.Join(dir, StateFileName), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			pm, err := Open(dir, ModeSolo, endpoint)
			if err != nil {
				t.Fatal(err)
			}
			return pm
		}},
	} {
		pm := start.open(t)
		for i := 1; i <= 2; i++ {
			if err := pm.Save(pm.State()); err != nil {
				t.Fatalf("%s: save %d: %v", start.name, i, err)
			}
		}
		if got := pm.State().Networking.SimpleDomain; got != "" {
			t.Fatalf("%s: simpleDomain = %q, want none", start.name, got)
		}
	}
}
