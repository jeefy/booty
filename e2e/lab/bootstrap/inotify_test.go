package bootstrap

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// inotifyReport is InotifyScript's output on a node with Booty's drop-in.
const inotifyReport = `fs.inotify.max_user_instances = 8192
fs.inotify.max_user_watches = 524288

# sysctl.d lines that set fs.inotify.*:
/etc/sysctl.d/60-booty-inotify.conf:fs.inotify.max_user_instances = 8192
/etc/sysctl.d/60-booty-inotify.conf:fs.inotify.max_user_watches = 524288

# lines in the journal of boot 0b6f1c1e-6f43-4c8e-9a43-0d7c5b1a2e3f that hold:
0	Failed to create control group inotify object
0	Failed to start User Manager for UID 0
0	Too many open files

# open inotify instances by owner uid of /proc/<pid>/fd, approximate (count uid):
    141 0
      4 65532
`

func TestInotifyProblems(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      []string
	}{
		{"Booty's drop-in", inotifyReport, nil},
		{"more than the drop-in", "fs.inotify.max_user_instances = 65536\nfs.inotify.max_user_watches = 1048576\n", nil},
		{"kernel defaults", "fs.inotify.max_user_instances = 128\nfs.inotify.max_user_watches = 103871\n", []string{
			"fs.inotify.max_user_instances is 128, want at least 8192",
			"fs.inotify.max_user_watches is 103871, want at least 524288",
		}},
		{"one below", "fs.inotify.max_user_instances = 8191\nfs.inotify.max_user_watches = 524288\n", []string{
			"fs.inotify.max_user_instances is 8191, want at least 8192",
		}},
		{"watches missing", "fs.inotify.max_user_instances = 8192\n", []string{
			"no fs.inotify.max_user_watches in the output",
		}},
		{"not a number", "fs.inotify.max_user_instances = \nfs.inotify.max_user_watches = lots\n", []string{
			`fs.inotify.max_user_instances is "", not a number`,
			`fs.inotify.max_user_watches is "lots", not a number`,
		}},
		{"only the sysctl.d lines", "/etc/sysctl.d/60-booty-inotify.conf:fs.inotify.max_user_instances = 8192\n/etc/sysctl.d/60-booty-inotify.conf:fs.inotify.max_user_watches = 524288\n", []string{
			"no fs.inotify.max_user_instances in the output",
			"no fs.inotify.max_user_watches in the output",
		}},
		{"the first line counts", "fs.inotify.max_user_instances = 128\nfs.inotify.max_user_watches = 524288\nfs.inotify.max_user_instances = 8192\n", []string{
			"fs.inotify.max_user_instances is 128, want at least 8192",
		}},
		{"empty", "", []string{
			"no fs.inotify.max_user_instances in the output",
			"no fs.inotify.max_user_watches in the output",
		}},
	} {
		if got := InotifyProblems(tc.out); !slices.Equal(got, tc.want) {
			t.Errorf("%s: InotifyProblems = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestInotifyScript(t *testing.T) {
	s := InotifyScript()
	for _, want := range []string{
		"read -r v < /proc/sys/fs/inotify/max_user_instances && echo \"fs.inotify.max_user_instances = $v\"\n",
		"read -r v < /proc/sys/fs/inotify/max_user_watches && echo \"fs.inotify.max_user_watches = $v\"\n",
		"journalctl -b 0 --no-pager -q -o cat | grep -c -F -- 'Failed to create control group inotify object'",
		"journalctl -b 0 --no-pager -q -o cat | grep -c -F -- 'Failed to start User Manager for UID 0'",
		"journalctl -b 0 --no-pager -q -o cat | grep -c -F -- 'Too many open files'",
		"anon_inode:inotify",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("InotifyScript does not contain %q:\n%s", want, s)
		}
	}
	// Bluefin Server has no awk and no find, and the script must change
	// nothing on the node.
	for _, bad := range []string{"awk", "find ", "sysctl -w", "sysctl -p", "--system", " > ", " >> ", "tee "} {
		if strings.Contains(s, bad) {
			t.Errorf("InotifyScript contains %q:\n%s", bad, s)
		}
	}
	if out, err := exec.Command("bash", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Errorf("bash -n: %v: %s", err, out)
	}
}
