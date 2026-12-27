package profile

import (
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/hardware"
)

// TestK0sIgnitionCarriesContainerdDropIn checks that PXE k0s nodes get the
// containerd drop-in that points k0s's containerd at
// /etc/containerd/certs.d. Ignition runs on every boot of these RAM-root
// hosts, so the file is in place before k0s starts.
func TestK0sIgnitionCarriesContainerdDropIn(t *testing.T) {
	const path = "/etc/k0s/containerd.d/booty-registry.toml"
	for _, tc := range []struct {
		name string
		host *hardware.Host
		role k0s.Role
		os   string
	}{
		{"flatcar controller", &hardware.Host{MAC: "52:54:00:aa:00:44", Hostname: "cp", OS: "flatcar", Role: hardware.RoleControlPlane}, k0s.Controller, "flatcar"},
		{"coreos controller", &hardware.Host{MAC: "52:54:00:aa:00:44", Hostname: "cp", OS: "coreos", Role: hardware.RoleControlPlane}, k0s.Controller, "coreos"},
		{"flatcar worker", &hardware.Host{MAC: "52:54:00:aa:00:41", Hostname: "w", OS: "flatcar"}, k0s.Worker, "flatcar"},
		{"coreos worker", &hardware.Host{MAC: "52:54:00:aa:00:41", Hostname: "w", OS: "coreos"}, k0s.Worker, "coreos"},
	} {
		cfg, _ := k0sRender(t, tc.host, k0sOptions(t, tc.role, tc.os, cni.Cilium, ""))
		found := false
		for _, f := range cfg.Storage.Files {
			found = found || f.Path == path
		}
		if !found {
			t.Errorf("%s: no %s in the Ignition config", tc.name, path)
			continue
		}
		if m := fileMode(t, cfg, path); m != 0o644 {
			t.Errorf("%s: %s mode %o, want 644", tc.name, path, m)
		}
		if got := decodeAnyFile(t, cfg, path); !strings.HasPrefix(got, "version = 3\n") || !strings.Contains(got, `config_path = "/etc/containerd/certs.d"`) {
			t.Errorf("%s: %s:\n%s", tc.name, path, got)
		}
	}
}
