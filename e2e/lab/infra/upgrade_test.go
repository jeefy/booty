package infra

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestUpgradeScript(t *testing.T) {
	got := upgradeScript("/var/lib/booty/bin/booty", "/var/lib/booty/bin/booty.lab-upgrade")
	want := "if test -e /var/lib/booty/bin/booty; then mv -f /var/lib/booty/bin/booty.lab-upgrade /var/lib/booty/bin/booty; else rm -f /var/lib/booty/bin/booty.lab-upgrade; fi"
	if got != want {
		t.Errorf("upgradeScript =\n%s\nwant\n%s", got, want)
	}

	// Run it: an existing binary is replaced, a missing one is not created.
	dir := t.TempDir()
	present, absent := filepath.Join(dir, "booty"), filepath.Join(dir, "bootyctl")
	writeFile(t, present, "old")
	writeFile(t, present+".new", "new")
	writeFile(t, absent+".new", "new")
	for _, p := range []string{present, absent} {
		if out, err := exec.Command("bash", "-c", upgradeScript(p, p+".new")).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if got := readFile(t, present); got != "new" {
		t.Errorf("present binary = %q", got)
	}
	for _, p := range []string{absent, absent + ".new", present + ".new"} {
		if fileExists(p) {
			t.Errorf("%s exists", p)
		}
	}
}

func TestNodeBinaries(t *testing.T) {
	got := nodeBinaries(Build{Booty: "/s/bin/booty", Bootyctl: "/s/bin/bootyctl"})
	want := map[string]string{"/var/lib/booty/bin/booty": "/s/bin/booty", "/var/lib/booty/bin/bootyctl": "/s/bin/bootyctl"}
	if len(got) != len(want) || got["/var/lib/booty/bin/booty"] != want["/var/lib/booty/bin/booty"] || got["/var/lib/booty/bin/bootyctl"] != want["/var/lib/booty/bin/bootyctl"] {
		t.Errorf("nodeBinaries = %v", got)
	}
}

func TestGoneNodes(t *testing.T) {
	for _, tc := range []struct {
		running, want []string
	}{
		{running: []string{"booty-lab-node1", "booty-lab-node2", "booty-lab-ws1"}},
		{running: []string{"booty-lab-node1", "booty-lab-ws1", "booty-lab-ws2"}, want: []string{"node2"}},
		{running: []string{"booty-lab-scratch"}, want: []string{"node1", "node2"}},
	} {
		if got := goneNodes(tc.running); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("goneNodes(%q) = %q, want %q", tc.running, got, tc.want)
		}
	}
}

func TestUpgradeInPlaceSkipsNonNodes(t *testing.T) {
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": "/nonexistent"} // any ssh would fail
	notes, err := UpgradeInPlace(context.Background(), env, Build{}, []string{"booty-lab-ws1", "booty-lab-scratch"})
	if err != nil || len(notes) != 0 {
		t.Errorf("UpgradeInPlace(ws1, scratch) = %v, %v", notes, err)
	}
}

// fakeNodeSSH stands in for ssh to the lab machines. It logs each script
// as "ssh <target> <script>" to $FAKE/log and prints "restarted" for the
// booty.service restart script on a target with a $FAKE/unit-<target>
// file. Its n-th `kubectl get` prints $FAKE/workloads-<n>.json, or
// $FAKE/workloads.json when that does not exist; any other kubectl, such
// as `kubectl delete pod`, prints nothing. fakeNodeSCP logs "scp
// <destination>".
const (
	fakeNodeSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
target=$1
shift 2 # <target> --, then bash -c <script>
echo "ssh $target $3" >> "$FAKE/log"
case "$3" in
*"systemctl cat booty.service"*) [ ! -e "$FAKE/unit-$target" ] || echo restarted ;;
*" kubectl get "*)
	n=$(( $(cat "$FAKE/kubectl-calls" 2>/dev/null || echo 0) + 1 ))
	echo "$n" > "$FAKE/kubectl-calls"
	f="$FAKE/workloads-$n.json"
	[ -e "$f" ] || f="$FAKE/workloads.json"
	cat "$f"
	;;
esac
`
	fakeNodeSCP = `#!/bin/sh
for a; do last=$a; done
echo "scp $last" >> "$FAKE/log"
`
)

// TestUpgradeInPlaceResyncsOnceNode1BootyAnswers drives UpgradeInPlace
// against fake ssh and scp and a stand-in for node1's /healthz, which logs
// to the same file. booty.service is Type=simple, so `systemctl restart`
// returns before Booty listens: the re-sync must wait for /healthz. Before
// phase 1's `bootyctl up` node1 has no booty.service and nothing listens
// on :8080, so there is nothing to re-sync and phase 1's own bootstrap
// passes the new image. The bootstrap only commits to the GitOps repo,
// which Argo CD applies on its own poll, so UpgradeInPlace then waits until
// the in-cluster workloads on Booty's repository run the new image. A
// DaemonSet that targets a shut-off node never replaces its old pod on
// node1, so the wait deletes it, once, after the DaemonSet controller has
// observed the new template.
func TestUpgradeInPlaceResyncsOnceNode1BootyAnswers(t *testing.T) {
	defer func(url string, timeout, poll, imageTimeout, imagePoll time.Duration) {
		node1BootyURL, node1BootyTimeout, node1BootyPoll = url, timeout, poll
		inClusterImageTimeout, inClusterImagePoll = imageTimeout, imagePoll
	}(node1BootyURL, node1BootyTimeout, node1BootyPoll, inClusterImageTimeout, inClusterImagePoll)
	node1BootyPoll, inClusterImagePoll = 10*time.Millisecond, 10*time.Millisecond
	b := Build{Booty: "/s/bin/booty", Bootyctl: "/s/bin/bootyctl", Image: rolloutNew, Version: "v2", PRSHA: "pr2"}
	node1, node2 := "root@"+labenv.Node1.IP, "root@"+labenv.Node2.IP
	const never = 1 << 30

	// The cluster as the checkpoint left it; once Argo CD has applied the
	// bootstrap's commit, with the agent mid-rollout; and rolled out.
	zfs := map[string]string{zfsSelector: "true"}
	clusterAt := func(generation int, image string, agent map[string]any, pods ...testWorkload) []byte {
		return testList(t, append([]testWorkload{labNode("node1", zfs), labNode("node2", zfs), zfsAgentAt(generation, image, agent), renovate(image), prGate(image)}, pods...)...)
	}
	cluster := func(image string, agent map[string]any, pods ...testWorkload) []byte {
		return clusterAt(1, image, agent, pods...)
	}
	midRollout := map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}
	n1old, n2old := agentPod("n1old", "node1", rolloutOld, true, false), agentPod("n2old", "node2", rolloutOld, true, false)
	before := cluster(rolloutOld, nil, n1old, n2old)
	synced := cluster(rolloutNew, midRollout, agentPod("n1new", "node1", rolloutNew, true, false), n2old)
	after := cluster(rolloutNew, nil, agentPod("n1new", "node1", rolloutNew, true, false), agentPod("n2new", "node2", rolloutNew, true, false))
	const rolledOut = "upgrade-in-place: in-cluster workloads run 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent (3 workloads: cronjob renovate/renovate, cronjob renovate/renovate-pr-gate, daemonset booty-zfs/booty-zfs-agent)"

	// Phase 6's wave B shut node2 off for good, and its Node stays until
	// phase 7, so its old pod is not ready. Argo CD's apply of the
	// bootstrap's commit raises the agent's generation to 2, and the lab
	// deletes nothing until the controller has observed it. The controller
	// then deletes node2's unavailable old pod, which stays terminating
	// with node2's kubelet gone and uses up the default maxUnavailable of
	// 1, so the controller never replaces node1's available old pod: the
	// lab deletes it, the controller recreates it from the new template,
	// and the new pod becomes ready.
	n2dead := agentPod("n2old", "node2", rolloutOld, false, false)
	n2terminating := agentPod("n2old", "node2", rolloutOld, false, true)
	goneBefore := cluster(rolloutOld, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 1}, n1old, n2dead)
	goneApplied := clusterAt(2, rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 1}, n1old, n2dead)
	stuck := map[string]any{"observedGeneration": 2, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 1}
	goneStuck := clusterAt(2, rolloutNew, stuck, n1old, n2terminating)
	goneTerminating := clusterAt(2, rolloutNew, stuck, agentPod("n1old", "node1", rolloutOld, true, true), n2terminating)
	goneStarting := clusterAt(2, rolloutNew, map[string]any{"observedGeneration": 2, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 0},
		agentPod("n1new", "node1", rolloutNew, false, false), n2terminating)
	goneRolled := clusterAt(2, rolloutNew, map[string]any{"observedGeneration": 2, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1},
		agentPod("n1new", "node1", rolloutNew, true, false), n2terminating)
	// What the fake logs: ssh quotes the script once more.
	deleteN1Old := labenv.ShellQuote("/var/lib/booty/bin/k0s kubectl -n booty-zfs delete pod booty-zfs-agent-n1old '--wait=false'")

	for name, tc := range map[string]struct {
		running      []string
		units        []string // targets with booty.service
		unhealthy    int      // /healthz answers 503 this many times, then 200
		timeout      time.Duration
		workloads    [][]byte      // what each `kubectl get` prints; the last one repeats
		imageTimeout time.Duration // inClusterImageTimeout; default 5s
		wantKubectl  int           // `kubectl get` calls; -1: polls until the timeout
		wantDeletes  []string      // the `kubectl delete` scripts run on node1, in order
		wantDeleteAt []int         // for each delete, the `kubectl get` calls before it
		wantNotes    []string
		wantErr      []string
	}{
		"phase 0 checkpoint: no booty.service yet": {
			running: []string{"booty-lab-node1", "booty-lab-node2"},
			timeout: time.Second,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
			},
		},
		"booty restarted on node1": {
			running:   []string{"booty-lab-node1", "booty-lab-node2", "booty-lab-ws1", "booty-lab-scratch"},
			units:     []string{node1},
			unhealthy: 2,
			timeout:   5 * time.Second,
			// The first answer is no JSON at all: the wait goes on.
			workloads:   [][]byte{nil, before, synced, after},
			wantKubectl: 4,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
				rolledOut,
			},
		},
		"node2 shut off since wave B": {
			running:     []string{"booty-lab-node1", "booty-lab-ws1", "booty-lab-ws2"},
			units:       []string{node1},
			timeout:     5 * time.Second,
			workloads:   [][]byte{goneBefore, goneApplied, goneStuck, goneTerminating, goneStarting, goneRolled},
			wantKubectl: 6,
			// On goneStuck's poll, the third: on goneApplied's the
			// controller has not observed generation 2 yet.
			wantDeletes:  []string{deleteN1Old},
			wantDeleteAt: []int{3},
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
				"upgrade-in-place: in-cluster workloads run 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent (3 workloads: cronjob renovate/renovate, cronjob renovate/renovate-pr-gate, daemonset booty-zfs/booty-zfs-agent (rolled by the lab on node1; node2 is shut off))",
			},
		},
		"node2 shut off, node1's new agent never becomes ready": {
			running:      []string{"booty-lab-node1", "booty-lab-ws1", "booty-lab-ws2"},
			units:        []string{node1},
			timeout:      5 * time.Second,
			workloads:    [][]byte{goneStuck, goneStarting},
			imageTimeout: 200 * time.Millisecond,
			wantKubectl:  -1,
			wantDeletes:  []string{deleteN1Old},
			wantDeleteAt: []int{1},
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
			},
			wantErr: []string{
				"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1new on node1 not ready (node2 is shut off)",
				"the lab deleted stale pod booty-zfs/booty-zfs-agent-n1old on node1",
				"`/var/lib/booty/bin/k0s kubectl -n booty-zfs get pods -o wide` on node1",
			},
		},
		// The last poll fails on ssh, kubectl or JSON: the error still
		// names what lagged last, and the last poll's error.
		"the cluster stops answering": {
			running:      []string{"booty-lab-node1", "booty-lab-node2"},
			units:        []string{node1},
			timeout:      5 * time.Second,
			workloads:    [][]byte{before, synced, []byte("Unable to connect to the server")},
			imageTimeout: 300 * time.Millisecond,
			wantKubectl:  -1,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
			},
			wantErr: []string{
				"decode the workload list",
				"Unable to connect to the server",
				"last seen lagging: daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2",
			},
		},
		"no in-cluster workload on Booty's repository": {
			running:     []string{"booty-lab-node1"},
			units:       []string{node1},
			timeout:     5 * time.Second,
			workloads:   [][]byte{testList(t, labNode("node1", zfs))},
			wantKubectl: 1,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
				"upgrade-in-place: no in-cluster workload uses 10.77.0.1:5000/booty",
			},
		},
		"Argo CD never applies the bootstrap's commit": {
			running:      []string{"booty-lab-node1", "booty-lab-node2"},
			units:        []string{node1},
			timeout:      5 * time.Second,
			workloads:    [][]byte{before},
			imageTimeout: 200 * time.Millisecond,
			wantKubectl:  -1,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
			},
			wantErr: []string{
				"timed out after 200ms",
				"daemonset booty-zfs/booty-zfs-agent runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
				"cronjob renovate/renovate-pr-gate runs 10.77.0.1:5000/booty:old",
				"`/var/lib/booty/bin/k0s kubectl -n argocd get applications` on node1",
				"`/var/lib/booty/bin/k0s kubectl -n booty-zfs get pods -o wide` on node1",
				"`BOOTY_TOKEN_CACHE=/root/.config/booty-lab/tokens.json /var/lib/booty/bin/bootyctl --server http://10.77.0.11:8080 platform status` on node1",
				"`lab run --fresh`",
			},
		},
		"the agent never finishes rolling out": {
			running:      []string{"booty-lab-node1", "booty-lab-node2"},
			units:        []string{node1},
			timeout:      5 * time.Second,
			workloads:    [][]byte{synced},
			imageTimeout: 200 * time.Millisecond,
			wantKubectl:  -1,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
			},
			wantErr: []string{"daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2", "argocd", "run --fresh"},
		},
		"only a CronJob lags": {
			running:      []string{"booty-lab-node1", "booty-lab-node2"},
			units:        []string{node1},
			timeout:      5 * time.Second,
			workloads:    [][]byte{testList(t, labNode("node1", zfs), prGate(rolloutOld))},
			imageTimeout: 200 * time.Millisecond,
			wantKubectl:  -1,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: node2 got booty and bootyctl v2 (PR pr2)",
				"upgrade-in-place: platform bootstrap started with --booty-image 10.77.0.1:5000/booty:new",
			},
			wantErr: []string{"cronjob renovate/renovate-pr-gate runs 10.77.0.1:5000/booty:old", "`/var/lib/booty/bin/k0s kubectl -n <namespace> get pods -o wide` on node1"},
		},
		"booty on node1 never answers": {
			running:   []string{"booty-lab-node1"},
			units:     []string{node1},
			unhealthy: never,
			timeout:   100 * time.Millisecond,
			wantNotes: []string{"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted"},
			wantErr:   []string{"/healthz"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := t.TempDir()
			writeFile(t, filepath.Join(fake, "ssh"), fakeNodeSSH)
			writeFile(t, filepath.Join(fake, "scp"), fakeNodeSCP)
			for _, u := range tc.units {
				writeFile(t, filepath.Join(fake, "unit-"+u), "")
			}
			for i, w := range tc.workloads {
				f := fmt.Sprintf("workloads-%d.json", i+1)
				if i == len(tc.workloads)-1 {
					f = "workloads.json"
				}
				writeFile(t, filepath.Join(fake, f), string(w))
			}
			logPath := filepath.Join(fake, "log")
			var mu sync.Mutex
			healthz := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				code := http.StatusOK
				if r.URL.Path != "/healthz" {
					code = http.StatusNotFound
				} else if healthz++; healthz <= tc.unhealthy {
					code = http.StatusServiceUnavailable
				}
				f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
				if err == nil {
					_, _ = f.WriteString("GET " + r.URL.Path + " " + http.StatusText(code) + "\n")
					_ = f.Close()
				}
				w.WriteHeader(code)
			}))
			defer srv.Close()
			node1BootyURL, node1BootyTimeout = srv.URL, tc.timeout
			inClusterImageTimeout = tc.imageTimeout
			if inClusterImageTimeout == 0 {
				inClusterImageTimeout = 5 * time.Second
			}

			env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
			env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
			notes, err := UpgradeInPlace(context.Background(), env, b, tc.running)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Errorf("err = nil, want one naming %q", tc.wantErr)
				}
				for _, w := range tc.wantErr {
					if err != nil && !strings.Contains(err.Error(), w) {
						t.Errorf("err = %v, want one naming %s", err, w)
					}
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(notes, tc.wantNotes) {
				t.Errorf("notes = %q, want %q", notes, tc.wantNotes)
			}

			var lines []string
			if data, err := os.ReadFile(logPath); err == nil {
				lines = strings.Split(strings.TrimSpace(string(data)), "\n")
			}
			restart, firstHealthz, lastOK, bootstrap, firstKubectl, kubectl := -1, -1, -1, -1, -1, 0
			var deletes []string
			var deleteAt []int
			for i, l := range lines {
				switch {
				case strings.HasPrefix(l, "ssh "+node1+" ") && strings.Contains(l, "systemctl restart"):
					restart = i
				case strings.HasPrefix(l, "GET /healthz "):
					if firstHealthz < 0 {
						firstHealthz = i
					}
					if strings.HasSuffix(l, " OK") {
						lastOK = i
					}
				case strings.Contains(l, "platform bootstrap --booty-image 10.77.0.1:5000/booty:new"):
					if bootstrap >= 0 || !strings.HasPrefix(l, "ssh "+node1+" ") {
						t.Errorf("unexpected bootstrap call: %s", l)
					}
					bootstrap = i
				case strings.Contains(l, " kubectl -n ") && strings.Contains(l, " delete "):
					if !strings.HasPrefix(l, "ssh "+node1+" ") || firstKubectl < 0 {
						t.Errorf("unexpected delete: %s", l)
					}
					deletes = append(deletes, strings.TrimPrefix(l, "ssh "+node1+" "))
					deleteAt = append(deleteAt, kubectl)
				case strings.Contains(l, " kubectl get "):
					if !strings.HasPrefix(l, "ssh "+node1+" ") || !strings.Contains(l, " '/var/lib/booty/bin/k0s kubectl get nodes,daemonsets,deployments,statefulsets,cronjobs,pods -A -o json'") {
						t.Errorf("unexpected kubectl call: %s", l)
					}
					if firstKubectl < 0 {
						firstKubectl = i
					}
					kubectl++
				}
			}
			log := strings.Join(lines, "\n")
			if !reflect.DeepEqual(deletes, tc.wantDeletes) {
				t.Errorf("deletes = %q, want %q:\n%s", deletes, tc.wantDeletes, log)
			}
			if !reflect.DeepEqual(deleteAt, tc.wantDeleteAt) {
				t.Errorf("deletes ran after %v `kubectl get` calls, want %v:\n%s", deleteAt, tc.wantDeleteAt, log)
			}
			switch {
			case len(tc.units) == 0:
				if firstHealthz >= 0 || bootstrap >= 0 || kubectl > 0 {
					t.Errorf("node1 has no booty.service, yet /healthz, bootstrap or kubectl was called:\n%s", log)
				}
				if !strings.Contains(log, "ssh "+node2+" ") {
					t.Errorf("node2 was not upgraded:\n%s", log)
				}
			case tc.unhealthy == never:
				if bootstrap >= 0 || kubectl > 0 {
					t.Errorf("bootstrap or kubectl ran although node1's Booty never answered:\n%s", log)
				}
			default:
				if restart < 0 || firstHealthz < restart || lastOK < 0 || bootstrap < lastOK || firstKubectl < bootstrap {
					t.Errorf("want restart, then /healthz until OK, then bootstrap, then kubectl; got:\n%s", log)
				}
				if tc.wantKubectl >= 0 && kubectl != tc.wantKubectl || tc.wantKubectl < 0 && kubectl < 2 {
					t.Errorf("kubectl get ran %d times, want %d (-1: until the timeout):\n%s", kubectl, tc.wantKubectl, log)
				}
			}
		})
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
