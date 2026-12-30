package main

import (
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// B26: up and join write the sysctl drop-in that raises the inotify limits
// and apply it before k0s starts. Their writes need root and systemd, so
// the dry runs pin that each command names it; pkg/cluster/k0s pins its
// contents.
const wantUpSysctl = "\n--- /etc/sysctl.d/60-booty-inotify.conf ---\n" +
	"# Written by Booty: a k0s node needs more inotify instances and watches per user than the kernel's defaults.\n" +
	"fs.inotify.max_user_instances = 8192\n" +
	"fs.inotify.max_user_watches = 524288\n"

func TestUpDryRunPrintsInotifySysctl(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	out, err := runCLI(t, "", "up", "--dry-run", "--endpoint", "192.0.2.10")
	if err != nil {
		t.Fatalf("up --dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, wantUpSysctl) {
		t.Errorf("up --dry-run lacks %q:\n%s", wantUpSysctl, out)
	}
}

func TestJoinDryRunNamesInotifySysctl(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	stubHostChecks(t, platform.UsrLocal, false, nil)
	out, err := runJoin(t, srv.URL, "--dry-run")
	if err != nil {
		t.Fatalf("join --dry-run: %v\n%s", err, out)
	}
	if want := "/etc/sysctl.d/60-booty-inotify.conf"; !strings.Contains(out, want) {
		t.Errorf("join --dry-run lacks %q:\n%s", want, out)
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("dry run enrolled %d time(s)", n)
	}
}
