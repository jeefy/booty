package topology

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/hardware"
)

// loadHost strictly decodes a phase 0 fixture into hardware.Host.
func loadHost(t *testing.T, name string) hardware.Host {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "phase0", name))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var h hardware.Host
	if err := dec.Decode(&h); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return h
}

func TestNetbootAndInstallDone(t *testing.T) {
	netbooted, installed := loadHost(t, "host-netbooted.json"), loadHost(t, "host-installed.json")
	if err := NetbootDone(netbooted); err != nil {
		t.Errorf("NetbootDone(netbooted) = %v", err)
	}
	if err := InstallDone(netbooted); err == nil || !strings.Contains(err.Error(), `mode is "" and doInstall true`) {
		t.Errorf("InstallDone(netbooted) = %v", err)
	}
	if err := InstallDone(installed); err != nil {
		t.Errorf("InstallDone(installed) = %v", err)
	}
	// The install report clears installServedAt when it marks the host
	// installed, so a poll after a fast install finds it installed.
	if err := NetbootDone(installed); err != nil {
		t.Errorf("NetbootDone(installed) = %v", err)
	}
	if err := NetbootDone(hardware.Host{DoInstall: true}); err == nil || !strings.Contains(err.Error(), `netbootPlatform is "", want "efi"`) {
		t.Errorf("NetbootDone(registered) = %v", err)
	}
	if err := NetbootDone(hardware.Host{NetbootPlatform: hardware.PlatformEFI}); err == nil || !strings.Contains(err.Error(), "installServedAt is empty") {
		t.Errorf("NetbootDone(no install) = %v", err)
	}
}

func TestPreviewURL(t *testing.T) {
	got := PreviewURL("http://10.77.0.1:18080/", labenv.Node2.MAC)
	want := "http://10.77.0.1:18080/bluefin/52-54-00-77-00-12/bluefin-server-netboot.efi?preview=1"
	if got != want {
		t.Errorf("PreviewURL = %q, want %q", got, want)
	}
}

// TestCheckInstallReported reads lab Booty journal lines as journalctl
// -o cat prints them: node1 last marked installed by its install unit's
// report passes; the next-boot timing rule, the Ignition fetch, another
// host's report or no line at all fail, naming the triggers found.
func TestCheckInstallReported(t *testing.T) {
	const (
		served   = `time=2026-12-29T03:38:47.118Z level=INFO msg="Serving Bluefin netboot" mac=52:54:00:77:00:11 platform=efi version=26.12.4748 file=bluefin-server-netboot.efi method=GET doInstall=true`
		reported = `time=2026-12-29T03:39:20.402Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:11 trigger="install reported success"`
		timing   = `time=2026-12-29T03:39:28.518Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:11 trigger="next boot after install"`
		ignition = `time=2026-12-29T03:39:01.000Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:11 trigger="ignition fetch"`
		node2    = `time=2026-12-29T03:39:27.967Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:12 trigger="install reported success"`
	)
	mac := labenv.Node1.MAC
	for _, tc := range []struct {
		name    string
		journal []string
		err     string // "" accepts the journal
	}{
		{name: "reported", journal: []string{served, reported}},
		{name: "reported after an earlier timing clear", journal: []string{served, timing, served, reported}},
		{name: "timing rule after a report", journal: []string{served, reported, served, timing}, err: `trigger ["install reported success" "next boot after install"]`},
		{name: "timing rule", journal: []string{served, timing}, err: `P9: the lab Booty marked 52:54:00:77:00:11 installed with trigger ["next boot after install"], want "install reported success"`},
		{name: "ignition fetch", journal: []string{served, ignition}, err: `trigger ["ignition fetch"]`},
		{name: "only another host reported", journal: []string{served, node2}, err: `logged no "Cleared doInstall; Bluefin host now boots from disk" for 52:54:00:77:00:11`},
		{name: "unquoted trigger", journal: []string{served, `time=2026-12-29T03:39:28.518Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:11 trigger=manual`}, err: `trigger ["manual"]`},
		{name: "no trigger", journal: []string{served, `time=2026-12-29T03:39:28.518Z level=INFO msg="Cleared doInstall; Bluefin host now boots from disk" mac=52:54:00:77:00:11 `}, err: `trigger [""]`},
		{name: "empty journal", err: "logged no"},
	} {
		err := CheckInstallReported(strings.Join(tc.journal, "\n")+"\n", mac)
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: err = %v, want it to contain %q", tc.name, err, tc.err)
		}
	}
}

func TestCheckInstalledAnswer(t *testing.T) {
	if err := CheckInstalledAnswer(404, `{"error":"host is installed; set doInstall to reinstall it"}`); err != nil {
		t.Errorf("installed 404: %v", err)
	}
	for _, tt := range []struct {
		status int
		body   string
	}{{200, "MZ..."}, {404, `{"error":"host not registered as bluefin"}`}} {
		if err := CheckInstalledAnswer(tt.status, tt.body); err == nil {
			t.Errorf("CheckInstalledAnswer(%d, %q) = nil", tt.status, tt.body)
		}
	}
}

func TestHardwareScriptAndProblems(t *testing.T) {
	script := HardwareScript(labenv.Node1)
	for _, id := range []string{"ata-QEMU_HARDDISK_LABN1D1", "ata-QEMU_HARDDISK_LABN1D2", "ata-QEMU_HARDDISK_LABN1D3"} {
		if !strings.Contains(script, id) {
			t.Errorf("script misses %s", id)
		}
	}
	const good = `MemTotal:       12234180 kB
ata-QEMU_HARDDISK_LABN1D1 present 10737418240 0
ata-QEMU_HARDDISK_LABN1D2 present 10737418240 0
ata-QEMU_HARDDISK_LABN1D3 present 10737418240 0
`
	if p := HardwareProblems(labenv.Node1, good); len(p) != 0 {
		t.Errorf("good node1: %q", p)
	}
	bad := `MemTotal:        6087412 kB
ata-QEMU_HARDDISK_LABN1D1 missing
ata-QEMU_HARDDISK_LABN1D2 present 5368709120 0
ata-QEMU_HARDDISK_LABN1D3 present 10737418240 2
`
	want := []string{
		"MemTotal is 6087412 KiB, want at least 8 GiB",
		"/dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1 is missing",
		"ata-QEMU_HARDDISK_LABN1D2 is 5368709120 bytes, want 10 GiB",
		"ata-QEMU_HARDDISK_LABN1D3 is not blank: wipefs finds 2 signatures",
	}
	if p := HardwareProblems(labenv.Node1, bad); strings.Join(p, "\n") != strings.Join(want, "\n") {
		t.Errorf("bad node1:\n%s\nwant\n%s", strings.Join(p, "\n"), strings.Join(want, "\n"))
	}
	// node2 has 6 GiB by design; only node1 has a memory floor.
	if p := HardwareProblems(labenv.Node2, "MemTotal:        6087412 kB\nata-QEMU_HARDDISK_LABN2D1 present 10737418240 0\n"); len(p) != 0 {
		t.Errorf("good node2: %q", p)
	}
	if p := HardwareProblems(labenv.Node2, ""); len(p) != 2 {
		t.Errorf("empty output: %q", p)
	}
}

func TestPoolIPs(t *testing.T) {
	ips, err := PoolIPs(labenv.MetalLBPool)
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 21 || ips[0] != "10.77.0.200" || ips[20] != "10.77.0.220" {
		t.Errorf("PoolIPs = %v", ips)
	}
	for _, bad := range []string{"10.77.0.200", "10.77.0.220-10.77.0.200", "x-10.77.0.1"} {
		if _, err := PoolIPs(bad); err == nil {
			t.Errorf("PoolIPs(%q) = nil error", bad)
		}
	}
	if s := PoolInUseScript(ips[:2]); !strings.Contains(s, "for ip in 10.77.0.200 10.77.0.201; do") {
		t.Errorf("PoolInUseScript = %q", s)
	}
}

// fakeTool writes an executable bash script called name into dir.
func fakeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// linkTool links the host's name into dir, so a script run with PATH=dir
// finds it. It skips the test when the host has no name.
func linkTool(t *testing.T, dir, name string) {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not installed", name)
	}
	if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// runScript runs script with bash, with PATH=bin and env, and returns its
// stdout, its stderr and its error.
func runScript(script, bin string, env ...string) (string, string, error) {
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append([]string{"PATH=" + bin}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// exitCode is the exit status in err, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// fakePoolTools stand in for node1's timeout and ip; they use only bash
// builtins. timeout accepts only the TCP probe of one address and marks it
// probed in $FAKE. `ip neigh show <ip>` fails when $FAKE/fail-<ip> exists,
// prints nothing for an address nothing probed (the kernel has no entry
// before something resolves it), and otherwise prints the entry in the
// state $FAKE/state-<ip> names, INCOMPLETE by default.
var fakePoolTools = map[string]string{
	"timeout": `[ "$#" = 4 ] && [ "$1 $2 $3" = "1 bash -c" ] || exit 99
case $4 in "</dev/tcp/"*"/9") ;; *) exit 99 ;; esac
a=${4#</dev/tcp/}
: > "$FAKE/probed-${a%/9}"
exit 124`,
	"ip": `[ "$#" = 3 ] && [ "$1 $2" = "neigh show" ] || { echo "unexpected: ip $*" >&2; exit 99; }
[ -e "$FAKE/fail-$3" ] && { echo "ip: cannot talk to the kernel" >&2; exit 1; }
[ -e "$FAKE/probed-$3" ] || exit 0
state=INCOMPLETE
[ -e "$FAKE/state-$3" ] && state=$(<"$FAKE/state-$3")
case $state in
INCOMPLETE|FAILED) echo "$3 dev enp1s0 $state" ;;
*) echo "$3 dev enp1s0 lladdr 52:54:00:77:00:aa $state" ;;
esac`,
}

func TestPoolInUseScript(t *testing.T) {
	ips, err := PoolIPs("10.77.0.200-10.77.0.207")
	if err != nil {
		t.Fatal(err)
	}
	// setup returns a bin directory with bash and the fake tools, except
	// the one named missing, and writes the given files into it.
	setup := func(t *testing.T, missing string, files map[string]string) string {
		t.Helper()
		bin := t.TempDir()
		if missing != "bash" {
			linkTool(t, bin, "bash")
		}
		for name, body := range fakePoolTools {
			if name != missing {
				fakeTool(t, bin, name, body)
			}
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return bin
	}

	t.Run("reports every address a machine claims", func(t *testing.T) {
		// 10.77.0.201 and 10.77.0.207 stay INCOMPLETE: nothing answers.
		bin := setup(t, "", map[string]string{
			"state-10.77.0.200": "REACHABLE", "state-10.77.0.202": "STALE", "state-10.77.0.203": "FAILED",
			"state-10.77.0.204": "DELAY", "state-10.77.0.205": "PROBE", "state-10.77.0.206": "PERMANENT",
		})
		stdout, stderr, err := runScript(PoolInUseScript(ips), bin, "FAKE="+bin)
		if err != nil {
			t.Fatalf("%v: %s", err, stderr)
		}
		got := strings.Fields(stdout)
		slices.Sort(got)
		if want := []string{"10.77.0.200", "10.77.0.202", "10.77.0.204", "10.77.0.205", "10.77.0.206"}; !slices.Equal(got, want) {
			t.Errorf("in use: %q, want %q", got, want)
		}
		for _, ip := range ips {
			if _, err := os.Stat(filepath.Join(bin, "probed-"+ip)); err != nil {
				t.Errorf("%s: no TCP probe made the kernel resolve it before its entry was read", ip)
			}
		}
	})
	// A missing tool must fail the check, not read as a free pool.
	for _, tool := range []string{"bash", "ip", "timeout"} {
		t.Run("fails without "+tool, func(t *testing.T) {
			bin := setup(t, tool, map[string]string{"state-10.77.0.200": "REACHABLE"})
			stdout, stderr, err := runScript(PoolInUseScript(ips), bin, "FAKE="+bin)
			if exitCode(err) != 2 || !strings.Contains(stderr, tool+" is not installed") || stdout != "" {
				t.Errorf("err %v, stdout %q, stderr %q; want exit status 2 naming %s", err, stdout, stderr, tool)
			}
		})
	}
	t.Run("fails when ip neigh fails", func(t *testing.T) {
		bin := setup(t, "", map[string]string{"state-10.77.0.200": "REACHABLE", "fail-10.77.0.203": ""})
		_, stderr, err := runScript(PoolInUseScript(ips), bin, "FAKE="+bin)
		if exitCode(err) != 2 || !strings.Contains(stderr, "cannot talk to the kernel") {
			t.Errorf("err %v, stderr %q; want exit status 2 with ip's error", err, stderr)
		}
	})
}

func TestCheckPoolFree(t *testing.T) {
	const pool = "10.77.0.200-10.77.0.220"
	control := labenv.HostIP
	noControl := "did not report " + control + ", the lab host's bridge address, which is up"
	tests := []struct {
		name, out string
		want      []string // substrings of the error; none means it passes
	}{
		{"control seen, pool free", control + "\n", nil},
		{"control not seen", "", []string{noControl, "cannot show that MetalLB pool " + pool + " is free"}},
		{"pool address seen", "10.77.0.205\n" + control + "\n10.77.0.200\n", []string{"MetalLB pool " + pool + " is not free: 10.77.0.205 10.77.0.200 answer ARP"}},
		{"pool address seen, control not", "10.77.0.205\n", []string{noControl, "is not free: 10.77.0.205 answer ARP"}},
	}
	for _, tt := range tests {
		err := CheckPoolFree(pool, tt.out)
		if len(tt.want) == 0 && err != nil || len(tt.want) > 0 && err == nil {
			t.Errorf("%s: CheckPoolFree = %v, want an error: %t", tt.name, err, len(tt.want) > 0)
			continue
		}
		for _, w := range tt.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: CheckPoolFree = %v, want one containing %q", tt.name, err, w)
			}
		}
		if tt.name == "pool address seen" && strings.Contains(err.Error(), noControl) {
			t.Errorf("%s: CheckPoolFree = %v, but the control answered", tt.name, err)
		}
	}
}

// TestPoolProbe runs PoolProbeScript against fakePoolTools and judges its
// output with CheckPoolFree, as phase0/dns-and-pool does.
func TestPoolProbe(t *testing.T) {
	ips, err := PoolIPs("10.77.0.200-10.77.0.203")
	if err != nil {
		t.Fatal(err)
	}
	script := PoolProbeScript(ips)
	if want := "for ip in " + labenv.HostIP + " 10.77.0.200 10.77.0.201 10.77.0.202 10.77.0.203; do"; !strings.Contains(script, want) {
		t.Fatalf("PoolProbeScript does not probe the lab host first: want %q in\n%s", want, script)
	}
	// probe runs the script with the given neighbour states and returns
	// CheckPoolFree's verdict.
	probe := func(t *testing.T, states map[string]string) error {
		t.Helper()
		bin := t.TempDir()
		linkTool(t, bin, "bash")
		for name, body := range fakePoolTools {
			fakeTool(t, bin, name, body)
		}
		for ip, state := range states {
			if err := os.WriteFile(filepath.Join(bin, "state-"+ip), []byte(state), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		stdout, stderr, err := runScript(script, bin, "FAKE="+bin)
		if err != nil {
			t.Fatalf("%v: %s", err, stderr)
		}
		return CheckPoolFree("10.77.0.200-10.77.0.203", stdout)
	}
	t.Run("control seen, pool free", func(t *testing.T) {
		if err := probe(t, map[string]string{labenv.HostIP: "REACHABLE", "10.77.0.201": "FAILED"}); err != nil {
			t.Error(err)
		}
	})
	t.Run("control not seen", func(t *testing.T) {
		// A probe that sees nothing must not read as a free pool.
		err := probe(t, map[string]string{labenv.HostIP: "INCOMPLETE"})
		if err == nil || !strings.Contains(err.Error(), "did not report "+labenv.HostIP) {
			t.Errorf("err = %v, want one naming the silent control", err)
		}
	})
	t.Run("pool address seen", func(t *testing.T) {
		err := probe(t, map[string]string{labenv.HostIP: "STALE", "10.77.0.202": "REACHABLE"})
		if err == nil || !strings.Contains(err.Error(), "is not free: 10.77.0.202 answer ARP") || strings.Contains(err.Error(), "did not report") {
			t.Errorf("err = %v, want only 10.77.0.202 in use", err)
		}
	})
}

// fakeSysextTools stand in for a node's systemctl and sleep, using only
// bash builtins, and log each call to $FAKE/calls. `systemctl show` prints
// the n-th word of $STATES on its n-th call, or the last word once they
// run out. On call $RAW_AT it first writes $DIR/zfs_26.12.4748.raw, as the
// unit's mv does.
var fakeSysextTools = map[string]string{
	"systemctl": `echo "systemctl $*" >> "$FAKE/calls"
[ "$1" = show ] || exit 0
n=0; [ -e "$FAKE/show.n" ] && n=$(<"$FAKE/show.n")
n=$((n + 1)); echo "$n" > "$FAKE/show.n"
[ "$n" = "$RAW_AT" ] && : > "$DIR/zfs_26.12.4748.raw"
read -ra states <<< "$STATES"
i=$((n - 1)); [ "$i" -ge "${#states[@]}" ] && i=$((${#states[@]} - 1))
echo "${states[$i]}"`,
	"sleep": `echo "sleep $*" >> "$FAKE/calls"`,
}

func TestSysextFetchedScript(t *testing.T) {
	// run runs SysextFetchedScript against fakeSysextTools and returns its
	// stderr, the calls it made and its error.
	run := func(t *testing.T, states string, rawAt int) (string, []string, error) {
		t.Helper()
		bin, dir := t.TempDir(), t.TempDir()
		linkTool(t, bin, "ls")
		for name, body := range fakeSysextTools {
			fakeTool(t, bin, name, body)
		}
		_, stderr, err := runScript(SysextFetchedScript(dir), bin, "FAKE="+bin, "DIR="+dir, "STATES="+states, fmt.Sprintf("RAW_AT=%d", rawAt))
		data, _ := os.ReadFile(filepath.Join(bin, "calls"))
		return stderr, strings.Split(strings.TrimSpace(string(data)), "\n"), err
	}
	const show = "systemctl show -P ActiveState booty-sysext-zfs.service"
	// repeat lists show, "sleep 2" n times, then a final show.
	repeat := func(n int) []string {
		var calls []string
		for range n {
			calls = append(calls, show, "sleep 2")
		}
		return append(calls, show)
	}

	t.Run("waits until the unit has fetched the sysext", func(t *testing.T) {
		// Not started yet, then fetching. The file arrives while the unit
		// still refreshes and starts bluefin-sysext-activate.service.
		stderr, calls, err := run(t, "inactive activating activating activating active", 4)
		if err != nil {
			t.Fatalf("%v: %s", err, stderr)
		}
		if want := repeat(4); !slices.Equal(calls, want) {
			t.Errorf("calls:\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("fetched on an earlier boot", func(t *testing.T) {
		// ConditionPathExists=! skips the unit, which stays inactive.
		stderr, calls, err := run(t, "inactive", 1)
		if err != nil {
			t.Fatalf("%v: %s", err, stderr)
		}
		if want := repeat(0); !slices.Equal(calls, want) {
			t.Errorf("calls = %q, want %q", calls, want)
		}
	})
	for _, tt := range []struct{ name, states string }{
		{"the fetch keeps failing", "activating"}, // Restart=on-failure: activating auto-restart
		{"the unit never starts", "inactive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stderr, calls, err := run(t, tt.states, 0)
			if exitCode(err) != 1 || !strings.Contains(stderr, "within 10 minutes: ActiveState="+tt.states) || !strings.Contains(stderr, "zfs_*.raw") {
				t.Errorf("err %v, stderr %q; want exit status 1 naming the state and the missing file", err, stderr)
			}
			if want := slices.Repeat([]string{show, "sleep 2"}, 300); !slices.Equal(calls, want) {
				t.Errorf("made %d calls, want 300 polls 2 s apart (10 minutes)", len(calls))
			}
		})
	}
}

func TestCheckResolve(t *testing.T) {
	if err := CheckResolve("10.77.0.200     x.lab.booty.test\n", labenv.GatewayIP); err != nil {
		t.Error(err)
	}
	for _, out := range []string{"", "10.77.0.1 x.lab.booty.test"} {
		if err := CheckResolve(out, labenv.GatewayIP); err == nil {
			t.Errorf("CheckResolve(%q) = nil", out)
		}
	}
}
