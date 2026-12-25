package infra

import (
	"context"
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
// file. fakeNodeSCP logs "scp <destination>".
const (
	fakeNodeSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
target=$1
shift 2 # <target> --, then bash -c <script>
echo "ssh $target $3" >> "$FAKE/log"
case "$3" in
*"systemctl cat booty.service"*) [ ! -e "$FAKE/unit-$target" ] || echo restarted ;;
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
// passes the new image.
func TestUpgradeInPlaceResyncsOnceNode1BootyAnswers(t *testing.T) {
	defer func(url string, timeout, poll time.Duration) {
		node1BootyURL, node1BootyTimeout, node1BootyPoll = url, timeout, poll
	}(node1BootyURL, node1BootyTimeout, node1BootyPoll)
	node1BootyPoll = 10 * time.Millisecond
	b := Build{Booty: "/s/bin/booty", Bootyctl: "/s/bin/bootyctl", Image: "10.77.0.1:5000/booty:new", Version: "v2", PRSHA: "pr2"}
	node1, node2 := "root@"+labenv.Node1.IP, "root@"+labenv.Node2.IP

	for name, tc := range map[string]struct {
		running   []string
		units     []string // targets with booty.service
		unhealthy int      // /healthz answers 503 this many times, then 200
		timeout   time.Duration
		wantNotes []string
		wantErr   string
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
			running:   []string{"booty-lab-node1", "booty-lab-ws1", "booty-lab-scratch"},
			units:     []string{node1},
			unhealthy: 2,
			timeout:   5 * time.Second,
			wantNotes: []string{
				"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted",
				"upgrade-in-place: platform bootstrap re-synced --booty-image 10.77.0.1:5000/booty:new",
			},
		},
		"booty on node1 never answers": {
			running:   []string{"booty-lab-node1"},
			units:     []string{node1},
			unhealthy: 1 << 30,
			timeout:   100 * time.Millisecond,
			wantNotes: []string{"upgrade-in-place: node1 got booty and bootyctl v2 (PR pr2), booty.service restarted"},
			wantErr:   "/healthz",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := t.TempDir()
			writeFile(t, filepath.Join(fake, "ssh"), fakeNodeSSH)
			writeFile(t, filepath.Join(fake, "scp"), fakeNodeSCP)
			for _, u := range tc.units {
				writeFile(t, filepath.Join(fake, "unit-"+u), "")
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

			env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
			env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
			notes, err := UpgradeInPlace(context.Background(), env, b, tc.running)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want one naming %s", err, tc.wantErr)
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
			restart, firstHealthz, lastOK, bootstrap := -1, -1, -1, -1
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
				}
			}
			log := strings.Join(lines, "\n")
			switch {
			case len(tc.units) == 0:
				if firstHealthz >= 0 || bootstrap >= 0 {
					t.Errorf("node1 has no booty.service, yet /healthz or bootstrap was called:\n%s", log)
				}
				if !strings.Contains(log, "ssh "+node2+" ") {
					t.Errorf("node2 was not upgraded:\n%s", log)
				}
			case tc.wantErr != "":
				if bootstrap >= 0 {
					t.Errorf("bootstrap ran although node1's Booty never answered:\n%s", log)
				}
			default:
				if restart < 0 || firstHealthz < restart || lastOK < 0 || bootstrap < lastOK {
					t.Errorf("want restart, then /healthz until OK, then bootstrap; got:\n%s", log)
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
