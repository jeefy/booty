package k0s

import (
	"testing"

	"github.com/jeefy/booty/pkg/cni"
)

// B26: the kernel allows 128 inotify instances per uid, and on a k0s
// controller+worker root alone holds more, so systemd cannot start root's
// user manager. Every k0s node therefore gets a sysctl drop-in that raises
// both inotify limits.
const (
	wantInotifyPath   = "/etc/sysctl.d/60-booty-inotify.conf"
	wantInotifyDropIn = "# Written by Booty: a k0s node needs more inotify instances and watches per user than the kernel's defaults.\n" +
		"fs.inotify.max_user_instances = 8192\n" +
		"fs.inotify.max_user_watches = 524288\n"
)

func TestRenderInotifySysctlDropIn(t *testing.T) {
	labelled := workerOptions(t, "bluefin")
	labelled.Labels = []string{"booty.dev/zfs=true"}
	for name, o := range map[string]Options{
		"controller flatcar":      controllerOptions(t, "flatcar", cni.Cilium),
		"controller coreos":       controllerOptions(t, "coreos", cni.None),
		"controller bluefin":      controllerOptions(t, "bluefin", cni.Flannel),
		"worker flatcar":          workerOptions(t, "flatcar"),
		"worker coreos":           workerOptions(t, "coreos"),
		"worker bluefin":          workerOptions(t, "bluefin"),
		"worker bluefin labelled": labelled,
	} {
		n, err := Render(o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var found int
		for _, f := range n.Files {
			if f.Path != wantInotifyPath {
				continue
			}
			found++
			if f.Mode != 0o644 || f.Contents != wantInotifyDropIn {
				t.Errorf("%s: drop-in mode %o:\n%s\nwant mode 644:\n%s", name, f.Mode, f.Contents, wantInotifyDropIn)
			}
		}
		if found != 1 {
			t.Errorf("%s: %d %s in %v, want 1", name, found, wantInotifyPath, n.paths())
		}
	}
}
