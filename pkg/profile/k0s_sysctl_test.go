package profile

import (
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/hardware"
)

// TestK0sIgnitionCarriesInotifySysctl checks that PXE k0s controllers and
// workers get the sysctl drop-in that raises the inotify limits (B26).
// Ignition writes it before the real root boots, so systemd-sysctl.service
// applies it before k0s starts.
func TestK0sIgnitionCarriesInotifySysctl(t *testing.T) {
	const (
		path = "/etc/sysctl.d/60-booty-inotify.conf"
		want = "# Written by Booty: a k0s node needs more inotify instances and watches per user than the kernel's defaults.\n" +
			"fs.inotify.max_user_instances = 8192\n" +
			"fs.inotify.max_user_watches = 524288\n"
	)
	for _, tc := range []struct {
		name           string
		host           *hardware.Host
		role           k0s.Role
		containerdDisk string
	}{
		{"flatcar controller", &hardware.Host{MAC: "52:54:00:aa:00:44", Hostname: "cp", OS: "flatcar", Role: hardware.RoleControlPlane}, k0s.Controller, "/dev/vda"},
		{"coreos controller", &hardware.Host{MAC: "52:54:00:aa:00:44", Hostname: "cp", OS: "coreos", Role: hardware.RoleControlPlane}, k0s.Controller, ""},
		{"default-os controller", &hardware.Host{MAC: "52:54:00:aa:00:44", Hostname: "cp", Role: hardware.RoleControlPlane}, k0s.Controller, ""},
		{"flatcar worker", &hardware.Host{MAC: "52:54:00:aa:00:41", Hostname: "w", OS: "flatcar"}, k0s.Worker, "/dev/vda"},
		{"coreos worker", &hardware.Host{MAC: "52:54:00:aa:00:41", Hostname: "w", OS: "coreos"}, k0s.Worker, ""},
	} {
		cfg, _ := k0sRender(t, tc.host, k0sOptions(t, tc.role, tc.host.OS, cni.Cilium, tc.containerdDisk))
		n := 0
		for _, f := range cfg.Storage.Files {
			if f.Path == path {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d %s in the Ignition config, want 1", tc.name, n, path)
			continue
		}
		if m := fileMode(t, cfg, path); m != 0o644 {
			t.Errorf("%s: %s mode %o, want 644", tc.name, path, m)
		}
		if got := decodeAnyFile(t, cfg, path); got != want {
			t.Errorf("%s: %s:\n%s\nwant:\n%s", tc.name, path, got, want)
		}
	}
}
