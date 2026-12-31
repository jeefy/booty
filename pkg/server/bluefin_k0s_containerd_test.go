package server

import (
	"os"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/config"
	"github.com/spf13/viper"
)

// TestK0sBluefinNodesCarryContainerdDropIn checks that diskless Bluefin k0s
// controllers and workers get the containerd drop-in that points k0s's
// containerd at /etc/containerd/certs.d, overwritten on every boot.
func TestK0sBluefinNodesCarryContainerdDropIn(t *testing.T) {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		t.Skip("running inside a cluster")
	}
	const path = "/etc/k0s/containerd.d/booty-registry.toml"
	srv, _ := newK0sServer(t, "managed")
	installBluefinFixture(t, viper.GetString(config.DataDir))
	registerK0sHosts(t, srv.URL)
	for _, mac := range []string{k0sBluefinCP, k0sBluefinW} {
		_, files, _ := bluefinNode(t, srv.URL, mac, "")
		f, ok := files[path]
		if !ok {
			t.Errorf("%s: no %s", mac, path)
			continue
		}
		if f.mode != 0o644 || !f.overwrite || !strings.HasPrefix(f.contents, "version = 3\n") || !strings.Contains(f.contents, `config_path = "/etc/containerd/certs.d"`) {
			t.Errorf("%s: %s: %+v", mac, path, f)
		}
	}
}
