package k0s

import (
	"testing"

	"github.com/jeefy/booty/pkg/cni"
)

// B24: the containerd k0s v1.36.4 bundles (2.3.4) pulls through its transfer
// service, which takes the default config_path list as one directory and so
// reads no hosts.toml. Every k0s node therefore gets a drop-in that sets
// config_path to /etc/containerd/certs.d alone.
const wantRegistryDropIn = "version = 3\n\n[plugins.\"io.containerd.cri.v1.images\".registry]\n  config_path = \"/etc/containerd/certs.d\"\n"

func TestRenderContainerdRegistryDropIn(t *testing.T) {
	for name, o := range map[string]Options{
		"controller flatcar": controllerOptions(t, "flatcar", cni.Cilium),
		"controller coreos":  controllerOptions(t, "coreos", cni.None),
		"controller bluefin": controllerOptions(t, "bluefin", cni.Flannel),
		"worker flatcar":     workerOptions(t, "flatcar"),
		"worker bluefin":     workerOptions(t, "bluefin"),
	} {
		t.Run(name, func(t *testing.T) {
			n, err := Render(o)
			if err != nil {
				t.Fatal(err)
			}
			const path = "/etc/k0s/containerd.d/booty-registry.toml"
			f := n.file(t, path)
			if f.Mode != 0o644 || f.Contents != wantRegistryDropIn {
				t.Errorf("drop-in mode %o:\n%s\nwant mode 644:\n%s", f.Mode, f.Contents, wantRegistryDropIn)
			}
			var count int
			for _, f := range n.Files {
				if f.Path == path {
					count++
				}
			}
			if count > 1 {
				t.Errorf("%d copies of %s in %v, want one", count, path, n.paths())
			}
		})
	}
}
