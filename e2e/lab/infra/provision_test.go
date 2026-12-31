package infra

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

// goodFacts is factsScript's output on a node that passes every check.
// Bluefin Server has no smartctl, which is only reported (the ZFS agent
// image ships its own), as is zfs-load-module.service.
const goodFacts = `hostname=node1
sshd=enabled/active
sysext_files=zfs_42.20260901.0.raw
sysext_merged=zfs_42.20260901.0
zfs_version={"output_version": {"command": "zfs version", "vers_major": 0, "vers_minor": 1}, "zfs_version": {"userland": "zfs-2.3.4-1", "kernel": "zfs-kmod-2.3.4-1"}}
zfs_load_module=active/success
smartctl=absent
var_lib_booty_bin=writable
`

func TestParseFacts(t *testing.T) {
	f := parseFacts("a=1\nb= two words \nnot a fact\nc=x=y\n")
	if f["a"] != "1" || f["b"] != "two words" || f["c"] != "x=y" || len(f) != 3 {
		t.Errorf("parseFacts = %v", f)
	}
}

func TestNodeProblems(t *testing.T) {
	if p := nodeProblems(labenv.Node1, parseFacts(goodFacts)); len(p) != 0 {
		t.Fatalf("good node: %v", p)
	}
	// smartctl and zfs_load_module are informational: no value of theirs
	// is a problem, and no fact at all is none either.
	info := map[string]map[string]string{}
	for k, v := range map[string]string{
		"smartctl":        "smartctl 7.5 2025-04-30 r5714 [x86_64-linux-6.15.9] (local build)",
		"zfs_load_module": "failed/exit-code",
	} {
		set, missing := parseFacts(goodFacts), parseFacts(goodFacts)
		set[k] = v
		delete(missing, k)
		info[k+"="+v], info["no "+k+" fact"] = set, missing
	}
	for name, f := range info {
		if p := nodeProblems(labenv.Node1, f); len(p) != 0 {
			t.Errorf("%s: problems %q, want none", name, p)
		}
	}
	tests := []struct {
		key, value, want string
	}{
		{"hostname", "localhost", `hostname is "localhost", want "node1"`},
		{"sshd", "disabled/active", `sshd.service is "disabled/active", want enabled/active`},
		{"sysext_files", "", "no zfs_*.raw in /var/lib/extensions"},
		{"sysext_merged", "", "zfs_42.20260901.0.raw is not merged"},
		{"zfs_version", "zfs-2.2.7-1 zfs-kmod-2.2.7-1", "`zfs version -j` did not print JSON"},
		{"var_lib_booty_bin", "read-only", platform.VarLib.BinDir + " is not writable"},
		{"var_lib_booty_bin", "", platform.VarLib.BinDir + " is not writable"},
	}
	for _, tt := range tests {
		f := parseFacts(goodFacts)
		f[tt.key] = tt.value
		p := nodeProblems(labenv.Node1, f)
		if len(p) != 1 || !strings.Contains(p[0], tt.want) {
			t.Errorf("%s=%q: problems %q, want one containing %q", tt.key, tt.value, p, tt.want)
		}
	}
	if p := nodeProblems(labenv.Node2, map[string]string{}); len(p) != 5 {
		t.Errorf("no facts: %d problems %q, want 5", len(p), p)
	}
}

func TestCheckZFSVersion(t *testing.T) {
	tests := []struct {
		out, wantErr string
	}{
		{`{"zfs_version": {"userland": "zfs-2.3.0-1", "kernel": "zfs-kmod-2.3.0-1"}}`, ""},
		{`{"zfs_version": {"userland": "zfs-2.4.1-1", "kernel": "zfs-kmod-2.4.1-1"}}`, ""},
		{`{"zfs_version": {"userland": "zfs-3.0.0-1", "kernel": "zfs-kmod-3.0.0-1"}}`, ""},
		{`{"zfs_version": {"userland": "zfs-2.2.7-1", "kernel": "zfs-kmod-2.2.7-1"}}`, "zfs 2.2 is older than 2.3"},
		{`{"zfs_version": {}}`, "names no zfs-X.Y version"},
		{"unrecognized command '-j'", "did not print JSON"},
		{"", "did not print JSON"},
	}
	for _, tt := range tests {
		err := checkZFSVersion(tt.out)
		if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("checkZFSVersion(%q) = %v, want %q", tt.out, err, tt.wantErr)
		}
	}
}

func TestContainerdFiles(t *testing.T) {
	ca := `  ca = "/etc/pki/ca-trust/source/anchors/booty-lab-ca.crt"` + "\n"
	want := map[string]string{
		"/etc/containerd/certs.d/docker.io/hosts.toml":      "server = \"https://registry-1.docker.io\"\n\n[host.\"https://10.77.0.1:5001\"]\n  capabilities = [\"pull\", \"resolve\"]\n" + ca,
		"/etc/containerd/certs.d/10.77.0.1:5000/hosts.toml": "server = \"https://10.77.0.1:5000\"\n\n[host.\"https://10.77.0.1:5000\"]\n  capabilities = [\"pull\", \"resolve\", \"push\"]\n" + ca,
	}
	got := containerdFiles()
	if len(got) != len(want) {
		t.Errorf("containerdFiles has %d files, want %d", len(got), len(want))
	}
	for path, body := range want {
		if got[path] != body {
			t.Errorf("%s =\n%s\nwant\n%s", path, got[path], body)
		}
	}
	// B24: the lab pulls with the containerd config a user's host has, so
	// that phase1/dockerio-cache and phase1/spegel-mirror test the drop-in
	// Booty writes.
	for path := range got {
		if strings.HasPrefix(path, "/etc/k0s/") {
			t.Errorf("containerdFiles writes %s: the lab must leave k0s's containerd config as `bootyctl up` writes it", path)
		}
	}
}

func TestScriptsParse(t *testing.T) {
	for name, s := range map[string]string{"settle": settleScript(zfsModuleDir), "facts": factsScript(platform.VarLib.BinDir, zfsModuleDir), "setup": setupScript, "firewall": firewallScript()} {
		if out, err := exec.Command("bash", "-n", "-c", s).CombinedOutput(); err != nil {
			t.Errorf("%s script: %v: %s", name, err, out)
		}
	}
}

func TestWriteScript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "certs.d", "10.77.0.1:5000", "hosts.toml")
	for _, body := range []string{"first\n", "second\n"} {
		cmd := exec.Command("bash", "-c", writeScript(path))
		cmd.Stdin = strings.NewReader(body)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := readFile(t, path); got != body {
			t.Errorf("content = %q, want %q", got, body)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %o, want 644", info.Mode().Perm())
	}
	if fileExists(path + ".lab-new") {
		t.Error("staged file left behind")
	}
}

// fakeBin writes an executable bash script called name into dir.
func fakeBin(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFirewallScript(t *testing.T) {
	run := func(t *testing.T, active bool) (string, string) {
		bin := t.TempDir()
		log := filepath.Join(bin, "calls")
		status := "exit 3"
		if active {
			status = "exit 0"
		}
		fakeBin(t, bin, "systemctl", status)
		fakeBin(t, bin, "firewall-cmd", `echo "$*" >> `+labenv.ShellQuote(log))
		cmd := exec.Command("bash", "-c", firewallScript())
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		calls, _ := os.ReadFile(log)
		return strings.TrimSpace(string(out)), string(calls)
	}
	t.Run("inactive", func(t *testing.T) {
		out, calls := run(t, false)
		if out != "firewalld is not active; no ports to open" || calls != "" {
			t.Errorf("out %q, calls %q", out, calls)
		}
	})
	t.Run("active", func(t *testing.T) {
		out, calls := run(t, true)
		if out != "firewalld: opened the node ports" {
			t.Errorf("out = %q", out)
		}
		var want strings.Builder
		for _, p := range []string{"6443/tcp", "8132/tcp", "9443/tcp", "10250/tcp", "8080/tcp", "8472/udp", "4240/tcp", "7946/tcp", "7946/udp", "80/tcp", "443/tcp", "53/tcp", "53/udp", "30000-32767/tcp"} {
			want.WriteString("--permanent --add-port=" + p + "\n")
		}
		want.WriteString("--permanent --zone=trusted --add-source=10.244.0.0/16\n")
		want.WriteString("--permanent --zone=trusted --add-source=10.96.0.0/12\n")
		want.WriteString("--reload\n")
		if calls != want.String() {
			t.Errorf("firewall-cmd calls:\n%s\nwant\n%s", calls, want.String())
		}
	})
}

func TestForgetHost(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	st := labenv.State{Root: t.TempDir()}
	env := labenv.NewEnv(st)
	if err := ForgetHost(context.Background(), env, labenv.Node1.IP); err != nil {
		t.Fatalf("without known_hosts: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(st.KnownHosts()), 0o700); err != nil {
		t.Fatal(err)
	}
	const other = "10.77.0.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICuLm3GmyJ2mkssVy1FLTwuZ1xgjwpG2wKGVllU6y4zR\n"
	lines := "10.77.0.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDNj2s9NXYy8sTfOazXZhyxRUUw6WzeZlIbnyjJ5KpH2\n" + other
	if err := os.WriteFile(st.KnownHosts(), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ForgetHost(context.Background(), env, labenv.Node1.IP); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, st.KnownHosts()); got != other {
		t.Errorf("known_hosts after ForgetHost = %q, want %q", got, other)
	}
}

// linkTools links the named host tools into dir, so a script run with
// PATH=dir finds them and nothing else. It skips the test when one is
// missing.
func linkTools(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s not installed", name)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeZFSTools stand in for a node's zfs and modprobe and log each call to
// $FAKE/calls. zfs behaves like OpenZFS 2.2 and newer: when $MODULE, the
// node's /sys/module/zfs, is missing, libzfs runs `modprobe zfs`, whatever
// the environment says (ZFS_MODULE_LOADING is gone since 2.2), and here
// that fails as it does before the sysext is merged. With the module
// loaded zfs fails its first $ZFS_FAILS calls (default 0), then prints
// `zfs version -j` JSON.
var fakeZFSTools = map[string]string{
	"zfs": `echo "zfs $*" >> "$FAKE/calls"
if [ ! -d "$MODULE" ]; then
  modprobe zfs || { echo "The ZFS modules cannot be auto-loaded."; exit 1; }
fi
n=0; [ -e "$FAKE/zfs.n" ] && n=$(<"$FAKE/zfs.n")
echo $((n + 1)) > "$FAKE/zfs.n"
if [ "$n" -lt "${ZFS_FAILS:-0}" ]; then echo "/dev/zfs and /proc/self/mounts are required."; exit 1; fi
echo '{"zfs_version": {"userland": "zfs-2.4.5-1", "kernel": "zfs-kmod-2.4.5-1"}}'`,
	"modprobe": `echo "modprobe $*" >> "$FAKE/calls"
exit 1`,
}

// readCalls returns the calls the fake tools in bin logged. It fails t on
// any call that loads ZFS: the lab checks that #104's units do that.
func readCalls(t *testing.T, bin string) []string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(bin, "calls"))
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, c := range calls {
		if strings.HasPrefix(c, "modprobe ") || strings.HasPrefix(c, "systemctl start ") || strings.HasPrefix(c, "systemctl restart ") {
			t.Errorf("the lab loaded ZFS itself: %s", c)
		}
	}
	return calls
}

// count returns how often call is in calls.
func count(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestFactsScript(t *testing.T) {
	// run runs factsScript(binDir, module) with only bin on PATH and
	// returns its facts and the calls the fake tools logged.
	run := func(t *testing.T, bin, binDir, module string) (map[string]string, []string) {
		t.Helper()
		cmd := exec.Command("bash", "-c", factsScript(binDir, module))
		cmd.Env = []string{"PATH=" + bin, "FAKE=" + bin, "MODULE=" + module}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("facts script: %v", err)
		}
		return parseFacts(string(out)), readCalls(t, bin)
	}
	tools := []string{"tr", "head", "mkdir", "touch", "rm"}
	// setup returns a bin directory with the linked tools, the fake zfs and
	// modprobe, and a systemctl that reports zfs-load-module.service as
	// $state/$result.
	setup := func(t *testing.T, state, result string) string {
		t.Helper()
		bin := t.TempDir()
		linkTools(t, bin, tools...)
		for name, body := range fakeZFSTools {
			fakeBin(t, bin, name, body)
		}
		fakeBin(t, bin, "systemctl", `echo "systemctl $*" >> "$FAKE/calls"
case "$*" in
"show -P ActiveState zfs-load-module.service") echo `+state+` ;;
"show -P Result zfs-load-module.service") echo `+result+` ;;
*) exit 1 ;;
esac`)
		return bin
	}
	const zfs = "zfs version -j"
	t.Run("writable bin dir, no smartctl", func(t *testing.T) {
		bin := setup(t, "active", "success")
		binDir := filepath.Join(t.TempDir(), "var", "lib", "booty", "bin")
		f, _ := run(t, bin, binDir, t.TempDir())
		if f["var_lib_booty_bin"] != "writable" || f["smartctl"] != "absent" {
			t.Errorf("var_lib_booty_bin=%q smartctl=%q, want writable and absent", f["var_lib_booty_bin"], f["smartctl"])
		}
		if entries, err := os.ReadDir(binDir); err != nil || len(entries) != 0 {
			t.Errorf("bin dir after the probe: %v, %v; want it created and empty", entries, err)
		}
	})
	t.Run("read-only bin dir, smartctl present", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write to a read-only directory")
		}
		bin := setup(t, "active", "success")
		fakeBin(t, bin, "smartctl", `[ "$1" = --version ] && printf 'smartctl 7.5 2025-04-30 r5714\nCopyright (C) 2002-25\n'`)
		binDir := filepath.Join(t.TempDir(), "bin")
		if err := os.Mkdir(binDir, 0o555); err != nil {
			t.Fatal(err)
		}
		f, _ := run(t, bin, binDir, t.TempDir())
		if f["var_lib_booty_bin"] != "read-only" || f["smartctl"] != "smartctl 7.5 2025-04-30 r5714" {
			t.Errorf("var_lib_booty_bin=%q smartctl=%q, want read-only and the version line", f["var_lib_booty_bin"], f["smartctl"])
		}
	})
	t.Run("zfs module loaded", func(t *testing.T) {
		bin := setup(t, "active", "success")
		f, calls := run(t, bin, t.TempDir(), t.TempDir())
		if err := checkZFSVersion(f["zfs_version"]); err != nil || count(calls, zfs) != 1 {
			t.Errorf("zfs_version=%q (%v), %d zfs calls; want the JSON from one call", f["zfs_version"], err, count(calls, zfs))
		}
		if f["zfs_load_module"] != "active/success" {
			t.Errorf("zfs_load_module=%q, want active/success", f["zfs_load_module"])
		}
	})
	t.Run("zfs module not loaded", func(t *testing.T) {
		// libzfs would modprobe zfs itself: zfs must not run at all.
		bin := setup(t, "failed", "exit-code")
		module := filepath.Join(t.TempDir(), "zfs")
		f, calls := run(t, bin, t.TempDir(), module)
		if n := count(calls, zfs); n != 0 {
			t.Errorf("zfs ran %d times without the module", n)
		}
		if want := "not run: " + module + " is missing, so the zfs module is not loaded"; f["zfs_version"] != want {
			t.Errorf("zfs_version=%q, want %q", f["zfs_version"], want)
		}
		if err := checkZFSVersion(f["zfs_version"]); err == nil {
			t.Error("checkZFSVersion accepts the not-loaded fact")
		}
		if f["zfs_load_module"] != "failed/exit-code" {
			t.Errorf("zfs_load_module=%q, want failed/exit-code", f["zfs_load_module"])
		}
	})
}

// fakeSettleTools stand in for a node's systemctl and sleep, next to
// fakeZFSTools, and log each call to $FAKE/calls. `systemctl show` prints
// activating for the first $ACTIVATING calls, then active. The zfs module
// loads ($MODULE appears) during the $LOADS_AFTER-th `sleep 2`.
var fakeSettleTools = map[string]string{
	"systemctl": `echo "systemctl $*" >> "$FAKE/calls"
if [ "$1" = show ]; then
  n=0; [ -e "$FAKE/show.n" ] && n=$(<"$FAKE/show.n")
  echo $((n + 1)) > "$FAKE/show.n"
  if [ "$n" -lt "$ACTIVATING" ]; then echo activating; else echo active; fi
fi`,
	"sleep": `echo "sleep $*" >> "$FAKE/calls"
if [ "$1" = 2 ]; then
  n=0; [ -e "$FAKE/sleep.n" ] && n=$(<"$FAKE/sleep.n")
  n=$((n + 1)); echo "$n" > "$FAKE/sleep.n"
  [ "$n" != "$LOADS_AFTER" ] || mkdir "$MODULE"
fi`,
}

func TestSettleScript(t *testing.T) {
	// run runs settleScript against fakeSettleTools and fakeZFSTools and
	// returns its output, the calls it made and its error. With loadsAfter
	// 0 the zfs module is loaded from the start.
	run := func(t *testing.T, activating, loadsAfter, zfsFails int) (string, []string, error) {
		t.Helper()
		bin := t.TempDir()
		linkTools(t, bin, "seq", "timeout", "jq", "mkdir")
		for name, body := range fakeSettleTools {
			fakeBin(t, bin, name, body)
		}
		for name, body := range fakeZFSTools {
			fakeBin(t, bin, name, body)
		}
		module := filepath.Join(t.TempDir(), "zfs")
		if loadsAfter == 0 {
			if err := os.Mkdir(module, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-c", settleScript(module))
		cmd.Env = []string{"PATH=" + bin, "FAKE=" + bin, "MODULE=" + module,
			fmt.Sprintf("ACTIVATING=%d", activating), fmt.Sprintf("LOADS_AFTER=%d", loadsAfter), fmt.Sprintf("ZFS_FAILS=%d", zfsFails)}
		out, err := cmd.CombinedOutput()
		return string(out), readCalls(t, bin), err
	}
	const show, zfs = "systemctl show -P ActiveState booty-sysext-zfs.service", "zfs version -j"

	t.Run("waits for the sysext unit, then for the zfs module", func(t *testing.T) {
		out, calls, err := run(t, 2, 3, 0)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		want := []string{
			"systemctl is-system-running --wait",
			show, "sleep 10", show, "sleep 10", show,
			"sleep 2", "sleep 2", "sleep 2", zfs,
		}
		if !slices.Equal(calls, want) {
			t.Errorf("calls:\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("waits for zfs once the module is loaded", func(t *testing.T) {
		out, calls, err := run(t, 0, 0, 2)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		want := []string{"systemctl is-system-running --wait", show, zfs, "sleep 2", zfs, "sleep 2", zfs}
		if !slices.Equal(calls, want) {
			t.Errorf("calls:\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("zfs module never loads", func(t *testing.T) {
		out, calls, err := run(t, 0, 1<<20, 0)
		if err != nil {
			t.Fatalf("settle failed, but the facts check reports zfs: %v: %s", err, out)
		}
		if n, m := count(calls, zfs), count(calls, "sleep 2"); n != 0 || m != 60 {
			t.Errorf("zfs ran %d times and settle slept %d times, want 0 and 60", n, m)
		}
		if !strings.Contains(out, "the zfs module is not loaded after 2 minutes") {
			t.Errorf("output %q does not say the zfs module is not loaded", out)
		}
	})
	t.Run("zfs never answers", func(t *testing.T) {
		out, calls, err := run(t, 0, 0, 1<<20)
		if err != nil {
			t.Fatalf("settle failed, but the facts check reports zfs: %v: %s", err, out)
		}
		if n := count(calls, zfs); n != 60 {
			t.Errorf("zfs version -j ran %d times, want 60", n)
		}
		if !strings.Contains(out, "zfs version -j printed no JSON within 2 minutes") {
			t.Errorf("output %q does not say zfs printed no JSON", out)
		}
	})
	t.Run("sysext unit never settles", func(t *testing.T) {
		out, calls, err := run(t, 1<<20, 0, 0)
		if err == nil || !strings.Contains(out, "booty-sysext-zfs.service is still activating after 10 minutes") {
			t.Errorf("err %v, output %q", err, out)
		}
		if n := count(calls, zfs); n != 0 {
			t.Errorf("zfs version -j ran %d times before the sysext unit settled", n)
		}
	})
}

// wantCoredumpCap is the systemd-coredump drop-in every lab VM gets at
// /etc/systemd/coredump.conf.d/50-lab-cap.conf.
const wantCoredumpCap = "# booty-lab: process and keep at most 2 GiB of a core (docs/lab.md).\n[Coredump]\nProcessSizeMax=2G\nExternalSizeMax=2G\n"

// fakeProvisionSSH stands in for ssh to a node. It logs each script, its
// newlines flattened, as "ssh <target> <script>" to $FAKE/log and prints
// $FAKE/facts for the facts script. For a writeScript it also logs
// "wrote <path> <stdin>", with stdin's newlines turned into |. It fails a
// script that runs zfs without checking $ZFS_MODULE_DIR first, a facts
// script that does not probe $BIN_DIR and an `install -d` of any other
// directory.
const fakeProvisionSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
target=$1
shift 2 # <target> --, then bash -c <script>
printf 'ssh %s %s\n' "$target" "$(printf '%s' "$3" | tr '\n' ' ')" >> "$FAKE/log"
eval "script=$3" # undo labenv.ShellQuote
fail() { echo "fake ssh: $*" >&2; exit 1; }
case "$script" in
"set -e; mkdir -p "*"; cat > "*) printf 'wrote %s %s\n' "${script##* }" "$(tr '\n' '|')" >> "$FAKE/log" ;;
esac
case "$script" in
*"zfs version"*)
  case "$script" in
  *"[ -d $ZFS_MODULE_DIR ]"*) ;;
  *) fail "runs zfs without checking $ZFS_MODULE_DIR" ;;
  esac ;;
esac
case "$script" in
*"fact hostname"*)
  case "$script" in
  *"mkdir -p $BIN_DIR "*"touch $BIN_DIR/"*) cat "$FAKE/facts" ;;
  *) fail "the facts script does not probe $BIN_DIR" ;;
  esac ;;
"install -d "*)
  [ "$script" = "install -d -m 0755 $BIN_DIR" ] || fail "$script does not create $BIN_DIR" ;;
esac
`

func TestProvisionNode(t *testing.T) {
	b := Build{Booty: "/s/bin/booty", Bootyctl: "/s/bin/bootyctl"}
	ca := CA{CertPath: "/s/ca/ca.crt"}
	// run provisions node1 through fakeProvisionSSH and fakeNodeSCP and
	// returns their log.
	run := func(t *testing.T, facts string) ([]string, error) {
		t.Helper()
		fake := t.TempDir()
		writeFile(t, filepath.Join(fake, "ssh"), fakeProvisionSSH)
		writeFile(t, filepath.Join(fake, "scp"), fakeNodeSCP)
		writeFile(t, filepath.Join(fake, "facts"), facts)
		env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
		env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake,
			"BIN_DIR": platform.VarLib.BinDir, "ZFS_MODULE_DIR": "/sys/module/zfs"}
		err := ProvisionNode(context.Background(), env, labenv.Node1, b, ca)
		data, _ := os.ReadFile(filepath.Join(fake, "log"))
		return strings.Split(strings.TrimSpace(string(data)), "\n"), err
	}
	index := func(lines []string, sub string) int {
		return slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, sub) })
	}

	t.Run("passing node without smartctl", func(t *testing.T) {
		lines, err := run(t, goodFacts)
		if err != nil {
			t.Fatal(err)
		}
		log := strings.Join(lines, "\n")
		// scp does not create directories, and the bin directory does not
		// exist before `bootyctl up`.
		mkdir := index(lines, "install -d -m 0755 "+platform.VarLib.BinDir)
		if mkdir < 0 {
			t.Fatalf("%s is never created:\n%s", platform.VarLib.BinDir, log)
		}
		for _, path := range []string{platform.VarLib.BootyBin(), platform.VarLib.BootyctlBin()} {
			staged := path + ".lab-new"
			cp := index(lines, "scp root@"+labenv.Node1.IP+":"+staged)
			mv := index(lines, "mv -f "+staged+" "+path)
			if cp < mkdir || mv < cp {
				t.Errorf("want %s created, then %s copied, then moved into place; got:\n%s", platform.VarLib.BinDir, staged, log)
			}
		}
		// The cap is on the node before `bootyctl up` deploys anything that
		// can crash (MetalLB's FRR).
		wrote := "wrote /etc/systemd/coredump.conf.d/50-lab-cap.conf " + strings.ReplaceAll(wantCoredumpCap, "\n", "|")
		if !slices.Contains(lines, wrote) {
			t.Errorf("the node gets no systemd-coredump cap; want the line %q in:\n%s", wrote, log)
		}
	})
	t.Run("failing node", func(t *testing.T) {
		f := strings.Replace(goodFacts, "hostname=node1", "hostname=localhost", 1)
		f = strings.Replace(f, "var_lib_booty_bin=writable", "var_lib_booty_bin=read-only", 1)
		lines, err := run(t, f)
		for _, want := range []string{`hostname is "localhost"`, platform.VarLib.BinDir + " is not writable", "INFO smartctl: absent", "INFO zfs_load_module: active/success"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want one containing %q", err, want)
			}
		}
		if index(lines, "scp ") >= 0 || index(lines, "install -d") >= 0 || index(lines, "wrote ") >= 0 {
			t.Errorf("a node that fails the checks was changed:\n%s", strings.Join(lines, "\n"))
		}
	})
}
