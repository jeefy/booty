package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	osexec "os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/platform"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/spf13/pflag"
)

func TestNsenterUsageHasNoPlaceholder(t *testing.T) {
	if name, _ := pflag.UnquoteUsage(newRootCmd().Flags().Lookup("nsenter")); name != "" {
		t.Errorf("--nsenter usage has a value placeholder %q", name)
	}
}

func TestHealthAndReady(t *testing.T) {
	f := zexec.NewFakeRunner()
	srv := httptest.NewServer(newMux(f, time.Second))
	defer srv.Close()

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d", code)
	}
	f.Set("zfs version", nil, errors.New("nsenter: no such file"))
	if code, body := get("/readyz"); code != http.StatusServiceUnavailable || !strings.Contains(body, "nsenter") {
		t.Errorf("readyz unavailable = %d %q", code, body)
	}
	f.Set("zfs version", []byte("zfs-2.3.4-1\nzfs-kmod-2.3.4-1\n"), nil)
	if code, body := get("/readyz"); code != http.StatusOK || !strings.Contains(body, "zfs-2.3") {
		t.Errorf("readyz = %d %q", code, body)
	}
}

func TestNodeNameRequired(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--listen", "127.0.0.1:0"})
	cmd.SetErr(new(strings.Builder))
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "node-name") {
		t.Errorf("err = %v", err)
	}
}

// TestHostRunnerKeepsNsenterWithHostRoot checks that --host-root no longer
// drops --nsenter: the DaemonSet passes --host-root=/proc/1/root and leaves
// --nsenter at its default (true), so host tools must run chrooted there
// and in the host mount namespace (Z11).
func TestHostRunnerKeepsNsenterWithHostRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    options
		want zexec.HostRunner
	}{
		{"daemonset", options{hostRoot: "/proc/1/root", nsenter: true}, zexec.HostRunner{Chroot: "/proc/1/root", Nsenter: true}},
		{"chroot only", options{hostRoot: "/proc/1/root", nsenter: false}, zexec.HostRunner{Chroot: "/proc/1/root"}},
		{"nsenter only", options{hostRoot: "/", nsenter: true}, zexec.HostRunner{Nsenter: true}},
		{"plain", options{hostRoot: "", nsenter: false}, zexec.HostRunner{}},
	} {
		if got := hostRunner(tc.o); got != tc.want {
			t.Errorf("%s: hostRunner = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// TestHostRunnerFlagDefaults parses the args Booty renders into the agent
// DaemonSet (pkg/platform/zfs.go) and checks the runner they give: the
// DaemonSet passes --host-root and leaves --nsenter at its default.
func TestHostRunnerFlagDefaults(t *testing.T) {
	ds := string(platform.RenderZFSFiles("", "", platform.State{})["zfs/agent.yaml"])
	m := regexp.MustCompile(`args: (\[.*\])`).FindStringSubmatch(ds)
	if m == nil {
		t.Fatalf("no args in the rendered DaemonSet:\n%s", ds)
	}
	var args []string
	if err := json.Unmarshal([]byte(m[1]), &args); err != nil {
		t.Fatalf("DaemonSet args %s: %v", m[1], err)
	}
	cmd := newRootCmd()
	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatal(err)
	}
	nsenter, err := cmd.Flags().GetBool("nsenter")
	if err != nil {
		t.Fatal(err)
	}
	root, err := cmd.Flags().GetString("host-root")
	if err != nil {
		t.Fatal(err)
	}
	want := zexec.HostRunner{Chroot: "/proc/1/root", Nsenter: true}
	if got := hostRunner(options{hostRoot: root, nsenter: nsenter}); got != want {
		t.Errorf("hostRunner(%q) = %+v, want %+v", args, got, want)
	}
}

func TestAgentRunnerUsesTheImageSmartctl(t *testing.T) {
	o := options{hostRoot: "/proc/1/root", nsenter: true}
	host := hostRunner(o)
	look := func(path string, err error) func(string) (string, error) {
		return func(name string) (string, error) {
			if name != "smartctl" {
				t.Errorf("lookPath(%q), want smartctl", name)
			}
			return path, err
		}
	}

	r, where := agentRunner(o, look("/usr/sbin/smartctl", nil))
	s, ok := r.(zexec.SplitRunner)
	if !ok {
		t.Fatalf("runner = %T, want zexec.SplitRunner when the image ships smartctl", r)
	}
	if where != "/usr/sbin/smartctl" || s.Paths["smartctl"] != "/usr/sbin/smartctl" || len(s.Paths) != 1 {
		t.Errorf("smartctl = %q, paths %v; want only /usr/sbin/smartctl", where, s.Paths)
	}
	if s.Local != zexec.Runner(zexec.HostRunner{}) {
		t.Errorf("image runner = %+v, want no chroot and no nsenter", s.Local)
	}
	if s.Host != zexec.Runner(host) {
		t.Errorf("host runner = %+v, want %+v", s.Host, host)
	}

	r, where = agentRunner(o, look("", osexec.ErrNotFound))
	if r != zexec.Runner(host) || where != "host" {
		t.Errorf("without smartctl in the image: runner %+v (%q), want the host runner", r, where)
	}

	r, where = agentRunner(o, look("smartctl", nil))
	if r != zexec.Runner(host) || where != "host" {
		t.Errorf("relative smartctl: runner %+v (%q), want the host runner", r, where)
	}
}
