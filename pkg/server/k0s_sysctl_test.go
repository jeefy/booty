package server

import (
	"net/http"
	"os"
	"regexp"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/spf13/viper"
)

// inotifySysctlPath and inotifySysctl are the sysctl drop-in that raises
// the inotify limits of a k0s node (B26).
const (
	inotifySysctlPath = "/etc/sysctl.d/60-booty-inotify.conf"
	inotifySysctl     = "# Written by Booty: a k0s node needs more inotify instances and watches per user than the kernel's defaults.\n" +
		"fs.inotify.max_user_instances = 8192\n" +
		"fs.inotify.max_user_watches = 524288\n"
)

// TestK0sNodesServeInotifySysctl checks both Ignition paths a k0s node
// boots from (B26): the builtin fragment of PXE Flatcar and Fedora CoreOS
// controllers and workers, and the node config of diskless Bluefin
// controllers and workers, which overwrites it on every boot. Each carries
// the sysctl drop-in that raises the inotify limits exactly once.
func TestK0sNodesServeInotifySysctl(t *testing.T) {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		t.Skip("running inside a cluster")
	}
	const path, want = inotifySysctlPath, inotifySysctl
	entry := regexp.MustCompile(`"path":\s*"` + regexp.QuoteMeta(path) + `"`)
	srv, _ := newK0sServer(t, "managed")
	installBluefinFixture(t, viper.GetString(config.DataDir))
	registerK0sHosts(t, srv.URL)
	register(t, srv.URL, `{"mac":"`+k0sFlatcarCP+`","hostname":"flatcar-cp","os":"flatcar","role":"control-plane"}`)

	for _, mac := range []string{k0sFlatcarCP, k0sFlatcarW, k0sCoreOSW} {
		for _, url := range []string{"/ignition/builtin.json?mac=" + mac + "&preview=1", "/ignition.json?mac=" + mac + "&preview=1&part=merged"} {
			r := do(t, http.MethodGet, srv.URL+url, "")
			if r.status != 200 {
				t.Fatalf("%s: %+v", url, r)
			}
			if n := len(entry.FindAllString(r.body, -1)); n != 1 {
				t.Errorf("%s: %d %s, want 1", url, n, path)
			}
			if got := ignitionFiles(t, r.body)[path]; got != want {
				t.Errorf("%s: %s:\n%s\nwant:\n%s", url, path, got, want)
			}
		}
	}
	for _, mac := range []string{k0sBluefinCP, k0sBluefinW} {
		_, files, _ := bluefinNode(t, srv.URL, mac, "?preview=1")
		f, ok := files[path]
		if !ok {
			t.Errorf("%s: no %s", mac, path)
			continue
		}
		if f.mode != 0o644 || !f.overwrite || f.contents != want {
			t.Errorf("%s: %s: %+v", mac, path, f)
		}
	}
}

// TestBluefinK0sExtensionServesInotifySysctl checks a Bluefin host that
// opts into the k0s sysext without --clusterDistribution=k0s: the image's
// k0s-first-boot.service runs k0s from it, so the host gets the drop-in
// too. A host without the extension does not.
func TestBluefinK0sExtensionServesInotifySysctl(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	register(t, srv.URL, `{"mac":"aa:bb:cc:dd:ee:c3","hostname":"k0s","os":"bluefin","extensions":["k0s"]}`)
	register(t, srv.URL, `{"mac":"aa:bb:cc:dd:ee:c1","hostname":"plain","os":"bluefin","extensions":["zfs"]}`)
	_, files, _ := bluefinNode(t, srv.URL, "aa:bb:cc:dd:ee:c3", "?preview=1")
	if f, ok := files[inotifySysctlPath]; !ok || f.mode != 0o644 || !f.overwrite || f.contents != inotifySysctl {
		t.Errorf("k0s extension host: %s: %+v (present %v)", inotifySysctlPath, f, ok)
	}
	if _, files, _ := bluefinNode(t, srv.URL, "aa:bb:cc:dd:ee:c1", "?preview=1"); files[inotifySysctlPath].source != "" {
		t.Errorf("a host without k0s gets %s", inotifySysctlPath)
	}
}

// TestK0sBluefinWithoutK0sNodeServesInotifySysctl checks the Bluefin hosts
// under --clusterDistribution=k0s that Booty renders no k0s node for: a
// control-plane host under an external control plane, and a worker without
// a token source. They still get the k0s sysext and k0s-first-boot.service,
// so they run k0s and get the drop-in, exactly once (B26).
func TestK0sBluefinWithoutK0sNodeServesInotifySysctl(t *testing.T) {
	srv, _ := newK0sServer(t, "external")
	installBluefinFixture(t, viper.GetString(config.DataDir))
	registerK0sHosts(t, srv.URL)
	for _, mac := range []string{k0sBluefinCP, k0sBluefinW} {
		cfg, files, units := bluefinNode(t, srv.URL, mac, "?preview=1")
		if !files["/var/lib/k0s/k0s.raw"].remote || units["k0s-first-boot.service"].Name == "" {
			t.Fatalf("%s: no k0s sysext or k0s-first-boot.service", mac)
		}
		if _, ok := files[k0s.TokenPath]; ok {
			t.Fatalf("%s: a k0s node with %s", mac, k0s.TokenPath)
		}
		if _, ok := files[k0s.BluefinSysconfig]; ok {
			t.Fatalf("%s: a k0s node with %s", mac, k0s.BluefinSysconfig)
		}
		n := 0
		for _, f := range cfg.Storage.Files {
			if f.Path == inotifySysctlPath {
				n++
			}
		}
		f := files[inotifySysctlPath]
		switch {
		case n == 0:
			t.Errorf("%s: no %s", mac, inotifySysctlPath)
		case n > 1:
			t.Errorf("%s: %d %s, want 1", mac, n, inotifySysctlPath)
		case f.mode != 0o644 || !f.overwrite || f.contents != inotifySysctl:
			t.Errorf("%s: %s: %+v", mac, inotifySysctlPath, f)
		}
	}
}
