package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/platform"
)

// TestUpRerunRefusesVIPOnAdGuardIP: a re-run of up with --metallb-pool
// checks the new pool's first address, the ingress VIP, against the pinned
// AdGuard IPs, as the API does (D-B7). It stops before the platform state is
// saved and before the cluster PKI or k0s are touched.
func TestUpRerunRefusesVIPOnAdGuardIP(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs up without --dry-run; never as root, where a gate bug would install k0s on this host")
	}
	// A run that gets past the check goes on to download k0s. The dead
	// proxy alone does not stop that: the transport reads the proxy
	// environment once per process, so an earlier HTTP test in this binary
	// has fixed it already. The checksum lookup and the download both use
	// http.DefaultTransport, so replacing it blocks them in any test order.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("up reached the network: %s %s", r.Method, r.URL)
		return nil, errors.New("the test blocks the network")
	})
	stubHostChecks(t, platform.UsrLocal, false, nil)
	dataDir := t.TempDir()
	platformDir := filepath.Join(dataDir, config.PlatformDir)
	pm, err := platform.Open(platformDir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	st.Addons.DNS.AdGuardIP = "192.168.50.230"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "", "up", "--data-dir", dataDir, "--endpoint", "192.168.50.10", "--metallb-pool", "192.168.50.230-192.168.50.240")
	if err == nil || !strings.Contains(err.Error(), "dns.adguardIP 192.168.50.230 is the ingress VIP") {
		t.Fatalf("up re-run with the VIP on adguardIP = %v, want the ingress VIP error:\n%s", err, out)
	}
	saved, err := platform.Open(platformDir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if pool := saved.State().Networking.MetalLBPool; pool != "192.168.50.200-192.168.50.220" {
		t.Errorf("a refused up re-run saved the pool %q", pool)
	}
	if _, err := os.Stat(filepath.Join(dataDir, config.ClusterDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused up re-run went on to the cluster dir: %v", err)
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
