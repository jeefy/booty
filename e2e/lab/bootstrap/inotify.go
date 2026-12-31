package bootstrap

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// B26: every inotify instance a user opens counts against one per-user
// cap, fs.inotify.max_user_instances, which the kernel sets to 128. On a
// k0s controller+worker, root alone holds about 140 once the platform is
// up: k0s, containerd and its shims, the kubelet, the control plane,
// systemd and the pods that run as root. Booty's sysctl drop-in raises
// the cap on every k0s node.

// InotifyLimit is one inotify sysctl, /proc/sys/fs/inotify/<Name>, and the
// least value a k0s node may run with.
type InotifyLimit struct {
	Name string
	Min  int
}

// InotifyLimits are the values of Booty's drop-in. A node may run with
// more, which a later sysctl.d file or the operator set, and still pass.
var InotifyLimits = []InotifyLimit{
	{"max_user_instances", 8192},
	{"max_user_watches", 524288},
}

// InotifyJournalErrors are the journal lines of a node whose root ran out
// of inotify instances: systemd cannot watch the cgroup of root's user
// manager, so user@0.service fails, and other programs get EMFILE.
// InotifyScript only counts them for the item's artifact: under the
// kernel's limits the lab found them in node1's boots from phase 6 on,
// so their absence at phase 1 proves little.
var InotifyJournalErrors = []string{
	"Failed to create control group inotify object",
	"Failed to start User Manager for UID 0",
	"Too many open files",
}

// InotifyScript prints the node's inotify limits, one
// "fs.inotify.<name> = <value>" line each, which InotifyProblems judges.
// For the item's artifact it then prints the sysctl.d lines that set
// them, how many lines of the current boot's journal hold each of
// InotifyJournalErrors, and the open inotify instances by owner uid. It
// changes nothing, and it needs no awk and no find, which Bluefin Server
// lacks.
func InotifyScript() string {
	var b strings.Builder
	for _, l := range InotifyLimits {
		fmt.Fprintf(&b, "read -r v < /proc/sys/fs/inotify/%[1]s && echo \"fs.inotify.%[1]s = $v\"\n", l.Name)
	}
	b.WriteString("echo\necho '# sysctl.d lines that set fs.inotify.*:'\n")
	b.WriteString("grep -rsH '^[[:space:]]*fs\\.inotify\\.' /etc/sysctl.d /run/sysctl.d /usr/local/lib/sysctl.d /usr/lib/sysctl.d /etc/sysctl.conf\n")
	b.WriteString("echo\nread -r boot < /proc/sys/kernel/random/boot_id\necho \"# lines in the journal of boot $boot that hold:\"\n")
	for _, e := range InotifyJournalErrors {
		q := labenv.ShellQuote(e)
		fmt.Fprintf(&b, "printf '%%s\\t%%s\\n' \"$(journalctl -b 0 --no-pager -q -o cat | grep -c -F -- %s)\" %s\n", q, q)
	}
	// /proc/<pid>/fd belongs to the process's effective uid, or to root when
	// the process is not dumpable, and the kernel charges an instance to
	// the uid that created it, so the counts are approximate.
	b.WriteString("echo\necho '# open inotify instances by owner uid of /proc/<pid>/fd, approximate (count uid):'\n")
	b.WriteString("ls -ln /proc/[0-9]*/fd/ 2>/dev/null | grep -F ' -> anon_inode:inotify' | sed -E 's/^[^ ]+ +[^ ]+ +([^ ]+) .*/\\1/' | sort -n | uniq -c | sort -rn\n")
	b.WriteString("exit 0\n")
	return b.String()
}

// InotifyProblems judges InotifyScript's output: each of InotifyLimits
// must be there, a number, and at least its Min. Only the first line for
// each limit counts.
func InotifyProblems(out string) []string {
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, " = ")
		name, isLimit := strings.CutPrefix(k, "fs.inotify.")
		if _, seen := got[name]; ok && isLimit && !seen {
			got[name] = strings.TrimSpace(v)
		}
	}
	var p []string
	for _, l := range InotifyLimits {
		v, ok := got[l.Name]
		n, err := strconv.Atoi(v)
		switch {
		case !ok:
			p = append(p, fmt.Sprintf("no fs.inotify.%s in the output", l.Name))
		case err != nil:
			p = append(p, fmt.Sprintf("fs.inotify.%s is %q, not a number", l.Name, v))
		case n < l.Min:
			p = append(p, fmt.Sprintf("fs.inotify.%s is %d, want at least %d", l.Name, n, l.Min))
		}
	}
	return p
}
