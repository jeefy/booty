package vm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/login"
	"github.com/jeefy/booty/pkg/platform"
)

// fakeSSH logs the target and script of each call to $FAKE/ssh.log and
// exits with the status in $FAKE/ssh.status, or 0.
const fakeSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
echo "$1 $5" >> "$FAKE/ssh.log"
exit $(cat "$FAKE/ssh.status" 2>/dev/null || echo 0)
`

// TestWaitReadySkipsNonLabDomains: WaitReady waits for root SSH on the lab
// machines in man.Running only. scratch is no lab machine and gets no
// call, and without node1 there is no k0s or Booty check.
func TestWaitReadySkipsNonLabDomains(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ssh"), []byte(fakeSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	man := Manifest{Running: []string{"booty-lab-scratch", "booty-lab-ws1", "booty-lab-ws2"}}

	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(fake, "ssh.log"))), "\n")
	want := []string{"root@" + labenv.WS1.IP + " true", "root@" + labenv.WS2.IP + " true"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ssh calls = %q, want %q", got, want)
	}

	// A lab machine that never answers fails WaitReady, naming its domain.
	if err := os.WriteFile(filepath.Join(fake, "ssh.status"), []byte("255"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := WaitReady(context.Background(), env, man, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "booty-lab-ws1") {
		t.Errorf("WaitReady with ws1 unreachable = %v", err)
	}
}

// fakeNode1SSH answers WaitReady's node1 checks like a cold-booted node1
// whose API server is back: /readyz ok, node Ready, no booty.service. The
// Gitea Deployment lookup prints $FAKE/gitea (empty: not installed), and
// the Gitea probe exits with the status in $FAKE/curl.status, or 0. The
// Dex Deployment lookup prints $FAKE/dex (empty: not installed), and the
// probe of Dex's discovery document exits with the status in
// $FAKE/dex.status, or 0. The flightctl-api Deployment lookup prints
// $FAKE/flightctl (empty: not installed), and the probe of Flight Control's
// API exits with the status in $FAKE/fleet.status, or 0.
const fakeNode1SSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
echo "$1 $5" >> "$FAKE/ssh.log"
case "$5" in
*readyz*) echo ok ;;
*conditions*) echo True ;;
*deployment*gitea*) cat "$FAKE/gitea" 2>/dev/null ;;
*deployment*dex*) cat "$FAKE/dex" 2>/dev/null ;;
*deployment*flightctl-api*) cat "$FAKE/flightctl" 2>/dev/null ;;
*curl*openid-configuration*) exit $(cat "$FAKE/dex.status" 2>/dev/null || echo 0) ;;
*curl*api.fleet*) exit $(cat "$FAKE/fleet.status" 2>/dev/null || echo 0) ;;
*curl*) exit $(cat "$FAKE/curl.status" 2>/dev/null || echo 0) ;;
*systemctl*) exit 1 ;;
esac
exit 0
`

// TestWaitReadyWaitsForGitea: after a checkpoint restore cold-boots the
// VMs, the API server and node1 are Ready before the platform's pods are
// back. Booty commits to Gitea on node1's NodePort, so WaitReady also
// waits for Gitea's /api/healthz there whenever Gitea is installed, and
// skips the probe when it is not (checkpoint 0).
func TestWaitReadyWaitsForGitea(t *testing.T) {
	saved := readyPoll
	readyPoll = 10 * time.Millisecond
	t.Cleanup(func() { readyPoll = saved })
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ssh"), []byte(fakeNode1SSH), 0o755); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	man := Manifest{Running: []string{labenv.Node1.Domain()}}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	probes := func() int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fake, "ssh.log"))
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(fake, "ssh.log"))
		return strings.Count(string(data), nodeGiteaHealthz)
	}

	// Gitea is not installed: no probe.
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady without Gitea = %v", err)
	}
	if n := probes(); n != 0 {
		t.Errorf("Gitea probed %d times without a Gitea Deployment", n)
	}

	// Gitea is installed but not serving yet: WaitReady times out naming it.
	write("gitea", "deployment.apps/gitea\n")
	write("curl.status", "7")
	err := WaitReady(context.Background(), env, man, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), nodeGiteaHealthz) {
		t.Errorf("WaitReady with Gitea down = %v, want an error naming %s", err, nodeGiteaHealthz)
	}
	if n := probes(); n == 0 {
		t.Error("Gitea was never probed")
	}

	// Gitea serves: WaitReady returns.
	write("curl.status", "0")
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady with Gitea up = %v", err)
	}
	if n := probes(); n != 1 {
		t.Errorf("Gitea probed %d times, want 1", n)
	}
}

func TestGiteaHealthzMatchesPlatform(t *testing.T) {
	if want := platform.DefaultGiteaHostURL + "/api/healthz"; nodeGiteaHealthz != want {
		t.Errorf("nodeGiteaHealthz = %q, pkg/platform's Gitea health URL is %q", nodeGiteaHealthz, want)
	}
}

// TestWaitReadyWaitsForDex: after a cold boot, Dex is Ready before the
// Envoy gateway serves its route, and node1's Booty discovers its OIDC
// issuer on first use through that gateway. Until then every bearer token
// gets 401 (run 20261224T045158Z, phase3/list-devices). So WaitReady also
// waits for the issuer's discovery document, fetched from node1, whenever
// the cluster has the dex Deployment, and skips the probe when it has none
// (checkpoints 0 and 1).
func TestWaitReadyWaitsForDex(t *testing.T) {
	saved := readyPoll
	readyPoll = 10 * time.Millisecond
	t.Cleanup(func() { readyPoll = saved })
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ssh"), []byte(fakeNode1SSH), 0o755); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	man := Manifest{Running: []string{labenv.Node1.Domain()}}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	probes := func() int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fake, "ssh.log"))
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(fake, "ssh.log"))
		return strings.Count(string(data), nodeDexDiscovery)
	}

	// Dex is not installed: no probe.
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady without Dex = %v", err)
	}
	if n := probes(); n != 0 {
		t.Errorf("Dex probed %d times without a Dex Deployment", n)
	}

	// Dex is installed but its route does not serve yet: WaitReady times
	// out naming the discovery URL.
	write("dex", "deployment.apps/dex\n")
	write("dex.status", "22")
	err := WaitReady(context.Background(), env, man, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), nodeDexDiscovery) {
		t.Errorf("WaitReady with Dex unreachable = %v, want an error naming %s", err, nodeDexDiscovery)
	}
	if n := probes(); n == 0 {
		t.Error("Dex was never probed")
	}

	// The discovery document is served: WaitReady returns.
	write("dex.status", "0")
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady with Dex up = %v", err)
	}
	if n := probes(); n != 1 {
		t.Errorf("Dex probed %d times, want 1", n)
	}
}

// TestDexDiscoveryMatchesLogin: the probe fetches the discovery document
// of the issuer the lab gives node1's Booty (BOOTY_OIDCISSUER, phase 2),
// at the path go-oidc's discovery appends.
func TestDexDiscoveryMatchesLogin(t *testing.T) {
	if want := login.Issuer + "/.well-known/openid-configuration"; nodeDexDiscovery != want {
		t.Errorf("nodeDexDiscovery = %q, the lab's issuer discovery URL is %q", nodeDexDiscovery, want)
	}
}

// TestWaitReadyWaitsForFlightControl: after a cold boot, Booty answers
// /healthz before flightctl-api serves again, and until then the gateway
// resets Booty's connections to Flight Control's API: phase8/baseline's
// first `bootyctl fleet fleets list` got 503 two seconds before the kubelet
// marked flightctl-api ready (run 20261224T201130Z). So WaitReady also waits
// for that API, fetched from node1 through the gateway as Booty does,
// whenever the cluster has the flightctl-api Deployment, and skips the probe
// when it has none (checkpoints 0 to 5).
func TestWaitReadyWaitsForFlightControl(t *testing.T) {
	saved := readyPoll
	readyPoll = 10 * time.Millisecond
	t.Cleanup(func() { readyPoll = saved })
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ssh"), []byte(fakeNode1SSH), 0o755); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	man := Manifest{Running: []string{labenv.Node1.Domain()}}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	probes := func() int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fake, "ssh.log"))
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(fake, "ssh.log"))
		return strings.Count(string(data), nodeFleetAPI)
	}

	// Flight Control is not installed: no probe.
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady without Flight Control = %v", err)
	}
	if n := probes(); n != 0 {
		t.Errorf("Flight Control probed %d times without a flightctl-api Deployment", n)
	}

	// flightctl-api is installed but does not serve yet: WaitReady times
	// out naming the API URL.
	write("flightctl", "deployment.apps/flightctl-api\n")
	write("fleet.status", "1")
	err := WaitReady(context.Background(), env, man, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), nodeFleetAPI) {
		t.Errorf("WaitReady with Flight Control unreachable = %v, want an error naming %s", err, nodeFleetAPI)
	}
	if n := probes(); n == 0 {
		t.Error("Flight Control was never probed")
	}

	// The API answers: WaitReady returns.
	write("fleet.status", "0")
	if err := WaitReady(context.Background(), env, man, time.Minute); err != nil {
		t.Fatalf("WaitReady with Flight Control up = %v", err)
	}
	if n := probes(); n != 1 {
		t.Errorf("Flight Control probed %d times, want 1", n)
	}
}

// fakeCurl logs its arguments to $FAKE/args, one per line, prints
// $FAKE/code as its -w output and exits with the status in $FAKE/rc.
const fakeCurl = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE/args"
cat "$FAKE/code"
exit $(cat "$FAKE/rc")
`

// TestFleetAPIProbe runs the Flight Control probe with bash, as Remote.Run
// does on node1, against a fake curl. Any HTTP answer below 500 means the
// gateway routes to a serving flightctl-api: without a token Flight Control
// answers 400 ("failed to get auth token"). A reset connection (curl exits
// non-zero and prints 000) or a 5xx fails the probe, naming the status.
func TestFleetAPIProbe(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "curl"), []byte(fakeCurl), 0o755); err != nil {
		t.Fatal(err)
	}
	const url = "https://api.fleet.example.test/api/v1/fleets"
	for _, tc := range []struct {
		code, rc string
		ok       bool
		stderr   string
	}{
		{code: "400", rc: "0", ok: true},
		{code: "200", rc: "0", ok: true},
		{code: "401", rc: "0", ok: true},
		{code: "503", rc: "0", stderr: "HTTP 503"},
		{code: "500", rc: "0", stderr: "HTTP 500"},
		{code: "000", rc: "56", stderr: "HTTP 000"}, // connection reset by peer
		{code: "", rc: "7", stderr: "HTTP 000"},
	} {
		for name, content := range map[string]string{"code": tc.code, "rc": tc.rc} {
			if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-c", fleetAPIProbe(url))
		cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "FAKE="+fake)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("code %q rc %s: run probe: %v", tc.code, tc.rc, err)
		}
		if ok := err == nil; ok != tc.ok {
			t.Errorf("code %q rc %s: probe succeeded = %v, want %v (stderr %q)", tc.code, tc.rc, ok, tc.ok, stderr.String())
		}
		if tc.stderr != "" && !strings.Contains(stderr.String(), tc.stderr) {
			t.Errorf("code %q rc %s: stderr = %q, want it to contain %q", tc.code, tc.rc, stderr.String(), tc.stderr)
		}
		if tc.ok && stderr.Len() != 0 {
			t.Errorf("code %q rc %s: stderr = %q, want none", tc.code, tc.rc, stderr.String())
		}
		args := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(fake, "args"))), "\n")
		want := []string{"-ksS", "-m", "5", "-o", "/dev/null", "-w", "%{http_code}", url}
		if !reflect.DeepEqual(args, want) {
			t.Errorf("curl args = %q, want %q", args, want)
		}
	}
}

// TestFleetAPIMatchesPlatform: the probe fetches the fleet list Booty's
// fleet client lists (pkg/fleet ListFleets) at the API URL pkg/platform
// gives Flight Control for the domain phase 6 enables it with.
func TestFleetAPIMatchesPlatform(t *testing.T) {
	var st platform.State
	st.Addons.Fleet.Domain = "fleet." + labenv.LabDomain
	if want := st.FleetAPIURL() + "/api/v1/fleets"; nodeFleetAPI != want {
		t.Errorf("nodeFleetAPI = %q, pkg/platform's fleet list URL is %q", nodeFleetAPI, want)
	}
	if platform.FleetNamespace != "flightctl" {
		t.Errorf("platform.FleetNamespace = %q, WaitReady looks for flightctl-api in flightctl", platform.FleetNamespace)
	}
}

// fakeBootSSH answers like node1 and ws1 after a checkpoint boot with
// Flight Control enabled: node1 has k0s, no booty.service and, of the
// Deployments WaitReady asks for, only flightctl-api. Flight Control's
// database is on zfs-dataset, so its API answers only once tank is
// imported: the probe fails, as the gateway's reset does, until the fake
// zpool (fakeZpool) has logged `zpool import -d /dev/disk/by-id/ tank`, or
// always while $FAKE/fleet.down exists. importPoolsScript runs with bash
// against that fake zpool and the fake wait (fakeWait). A target with a $FAKE/down.<target> file never
// answers. Every call is logged to $FAKE/ssh.log.
const fakeBootSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
echo "$1 $5" >> "$FAKE/ssh.log"
[ -e "$FAKE/down.$1" ] && exit 255
case "$5" in
*"zpool import"*) eval "bash -c $5"; exit ;;
*readyz*) echo ok ;;
*conditions*) echo True ;;
*deployment*flightctl-api*) echo deployment.apps/flightctl-api ;;
*curl*api.fleet*)
	[ ! -e "$FAKE/fleet.down" ] && grep -qx "import -d ` + poolDevDir + ` tank" "$FAKE/zpool.log" 2>/dev/null ||
		{ echo "HTTP 000" >&2; exit 1; } ;;
*systemctl*) exit 1 ;;
esac
exit 0
`

// tankListing is `zpool import -d /dev/disk/by-id/` on node1 after a boot
// that did not import tank (Z15): tank is importable, not imported.
const tankListing = `   pool: tank
     id: 11086964320339106158
  state: ONLINE
`

// bootFake writes fakeBootSSH, fakeZpool and the fake wait (fakeWait) to a
// new directory and returns it, with an Env whose ssh, zpool, systemctl and
// timeout are those fakes.
func bootFake(t *testing.T) (string, labenv.Env) {
	t.Helper()
	saved := readyPoll
	readyPoll = 10 * time.Millisecond
	t.Cleanup(func() { readyPoll = saved })
	fake := t.TempDir()
	for name, script := range map[string]string{"ssh": fakeBootSSH, "zpool": fakeZpool} {
		if err := os.WriteFile(filepath.Join(fake, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fakeWait(t, fake)
	if err := os.WriteFile(filepath.Join(fake, "listing"), []byte(tankListing), 0o644); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	return fake, env
}

// TestWaitBootedImportsPoolsFirst: node1 did not import tank at boot (Z15),
// and Flight Control's database is on zfs-dataset, so after the checkpoint
// boot its API cannot answer until tank is imported. WaitReady alone times
// out here: so did the checkpoint hook and `run --from` when they called it
// before ImportPools. WaitBooted imports the pools once SSH answers, before
// the cluster checks, and returns the import's note.
func TestWaitBootedImportsPoolsFirst(t *testing.T) {
	fake, env := bootFake(t)
	man := Manifest{Phase: 6, Running: []string{labenv.Node1.Domain(), labenv.WS1.Domain()}}

	if err := WaitReady(context.Background(), env, man, 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), nodeFleetAPI) {
		t.Fatalf("WaitReady before the import = %v, want an error naming %s", err, nodeFleetAPI)
	}
	_ = os.Remove(filepath.Join(fake, "ssh.log"))

	notes, err := WaitBooted(context.Background(), env, man, time.Minute)
	if err != nil {
		t.Fatalf("WaitBooted = %v", err)
	}
	wantNote := "node1 did not import ZFS pool tank when it booted after checkpoint phase 6 (Z15: its boot import failed or was never enabled), so the lab imported it from the host: zpool import -d /dev/disk/by-id/ tank"
	if !reflect.DeepEqual(notes, []string{wantNote}) {
		t.Errorf("notes = %q, want %q", notes, []string{wantNote})
	}
	log := readFile(t, filepath.Join(fake, "ssh.log"))
	ssh := strings.Index(log, "root@"+labenv.WS1.IP+" true")
	imp := strings.Index(log, "zpool import")
	ready := strings.Index(log, "/readyz")
	if ssh < 0 || imp < ssh || ready < imp {
		t.Errorf("ssh log has ws1's SSH check at %d, the import at %d and /readyz at %d, want them in that order:\n%s", ssh, imp, ready, log)
	}
	if calls := strings.SplitN(readFile(t, filepath.Join(fake, "zpool.log")), "\n", 3); len(calls) < 3 || calls[0] != "timeout 600" || calls[1] != "systemctl is-system-running --wait" {
		t.Errorf("node1's first calls = %q, want the fake wait for the end of the boot before any zpool call", calls)
	}

	// Flight Control's API does not answer even with tank imported:
	// WaitBooted fails naming it, and still returns the import's note for
	// the report.
	if err := os.WriteFile(filepath.Join(fake, "fleet.down"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	notes, err = WaitBooted(context.Background(), env, man, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), nodeFleetAPI) {
		t.Errorf("WaitBooted with Flight Control down = %v, want an error naming %s", err, nodeFleetAPI)
	}
	if !reflect.DeepEqual(notes, []string{wantNote}) {
		t.Errorf("notes with Flight Control down = %q, want %q", notes, []string{wantNote})
	}
}

// TestWaitBootedWaitsForSSH: WaitBooted imports no pool until every lab
// machine in man.Running answers SSH. A machine that never answers fails
// it, naming its domain, and no zpool command runs on any node.
func TestWaitBootedWaitsForSSH(t *testing.T) {
	fake, env := bootFake(t)
	man := Manifest{Phase: 6, Running: []string{labenv.Node1.Domain(), labenv.WS1.Domain()}}
	if err := os.WriteFile(filepath.Join(fake, "down.root@"+labenv.WS1.IP), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	notes, err := WaitBooted(context.Background(), env, man, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), labenv.WS1.Domain()) {
		t.Errorf("WaitBooted with ws1 unreachable = %v, want an error naming %s", err, labenv.WS1.Domain())
	}
	if len(notes) != 0 {
		t.Errorf("WaitBooted with ws1 unreachable returned notes %q", notes)
	}
	if log := readFile(t, filepath.Join(fake, "ssh.log")); strings.Contains(log, "zpool") {
		t.Errorf("WaitBooted ran zpool before ws1 answered SSH:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(fake, "zpool.log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("zpool ran: %v", err)
	}
}
