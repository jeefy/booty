package shadow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestSpecArgs(t *testing.T) {
	v110 := Spec{Name: "v1.1.0", Binary: "/b/booty-v1.1.0", DataDir: "/w/v1.1.0"}
	got := v110.Args()
	want := []string{
		"--dataDir=/w/v1.1.0",
		"--serverIP=192.168.1.10", "--serverHttpPort=80", "--profile=kubeadm-worker",
		"--k8sVersion=v1.34.3", "--cniVersion=v1.1.1", "--containerdDisk=/dev/sda",
		"--flatcarChannel=stable", "--coreOSChannel=none",
		"--sshAuthorizedKeysFile=/w/v1.1.0/config/authorized_keys",
		"--httpPort=18080", "--tftpPort=16969", "--autopilot=off", "--proxyDHCP=false",
		"--githubAPIURL=http://127.0.0.1:9", "--githubDownloadURL=http://127.0.0.1:9",
		"--updateSchedule=0 0 1 1 *", "--kubeadmJoin=static",
		"--joinString=kubeadm join 192.0.2.1:6443 --token shadow.0123456789abcdef --discovery-token-ca-cert-hash sha256:0000000000000000000000000000000000000000000000000000000000000000",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Args =\n%q\nwant\n%q", got, want)
	}
	pr := Spec{Name: "pr", Binary: "/b/booty", DataDir: "/w/pr", PlatformOff: true, Kubeconfig: "/w/rec/kubeconfig"}
	args := pr.Args()
	if !slices.Contains(args, "--platform=off") || !slices.Contains(args, "--kubeconfig=/w/rec/kubeconfig") {
		t.Fatalf("pr args = %q", args)
	}
	if slices.ContainsFunc(got, func(a string) bool { return strings.HasPrefix(a, "--platform") || strings.HasPrefix(a, "--kubeconfig") }) {
		t.Fatal("v1.1.0 gets a flag it does not have")
	}
	if env := pr.Environ(); !slices.Equal(env, []string{"BOOTY_FLATCARURL=http://127.0.0.1:9/%s/%s/%s"}) {
		t.Fatalf("Environ = %q", env)
	}
}

func TestScopeArgs(t *testing.T) {
	got := ScopeArgs("booty-lab-shadow-pr-42", 4242, []string{"A=b"}, []string{"/b/booty", "--x"})
	want := []string{
		"--user", "--scope", "--quiet", "--collect", "--unit=booty-lab-shadow-pr-42",
		"-p", "MemoryMax=128M", "-p", "MemorySwapMax=0", "--",
		"nsenter", "--target", "4242", "--user", "--net", "--preserve-credentials", "--",
		"env", "-i", "A=b", "/b/booty", "--x",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScopeArgs =\n%q\nwant\n%q", got, want)
	}
	if u := Unit("v1.1.0"); !strings.HasPrefix(u, "booty-lab-shadow-v1-1-0-") {
		t.Fatalf("Unit = %s", u)
	}
}

// TestIsolatedStart runs NewNetns, StartBooty and Stop with fake unshare,
// nsenter and systemd-run first on PATH and checks the exact commands they
// get (spec §6.2): the holder owns its own user and network namespace,
// loopback comes up inside it, and Booty starts under the MemoryMax scope
// in that namespace with only spec.Environ() and all of spec.Args().
func TestIsolatedStart(t *testing.T) {
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	record := `printf '%s\n' "${0##*/}" "$@" @@ >> "$SHADOW_FAKE_CALLS"` + "\n"
	for name, body := range map[string]string{
		"unshare":     record + "exec sleep 7200\n",
		"nsenter":     record,
		"systemd-run": record + "echo booty started\nexec sleep 60\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := labenv.Env{Extra: map[string]string{
		"PATH":              bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"SHADOW_FAKE_CALLS": calls,
	}}
	ctx := context.Background()
	ns, err := NewNetns(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	spec := Spec{Name: "pr", Binary: "/b/booty", DataDir: "/w/pr", PlatformOff: true, Kubeconfig: "/w/rec/kubeconfig"}
	logPath := filepath.Join(t.TempDir(), "pr.log")
	b, err := StartBooty(env, ns, spec, logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Stop(time.Second) }()
	if err := labenv.Eventually(ctx, 10*time.Second, 10*time.Millisecond, func(context.Context) error {
		if data, _ := os.ReadFile(logPath); string(data) != "booty started\n" {
			return errors.New("the fake systemd-run has not logged yet")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(5 * time.Second); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if err := b.Stop(time.Second); err == nil || !strings.Contains(err.Error(), "had already exited") {
		t.Fatalf("second Stop = %v", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	var call []string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "@@" {
			got, call = append(got, call), nil
			continue
		}
		call = append(call, line)
	}
	pid := strconv.Itoa(ns.PID())
	want := [][]string{
		{"unshare", "--map-root-user", "--net", "sleep", "7200"},
		{"nsenter", "--target", pid, "--user", "--net", "--preserve-credentials", "--", "ip", "link", "set", "lo", "up"},
		append([]string{"systemd-run"}, ScopeArgs(Unit("pr"), ns.PID(), spec.Environ(), append([]string{spec.Binary}, spec.Args()...))...),
	}
	if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("calls =\n%q\nwant\n%q", got, want)
	}
}

func TestParseCurlWrite(t *testing.T) {
	code, ct, err := parseCurlWrite("200 text/plain; charset=utf-8")
	if err != nil || code != 200 || ct != "text/plain; charset=utf-8" {
		t.Fatalf("got %d %q %v", code, ct, err)
	}
	if code, ct, err := parseCurlWrite("404 "); err != nil || code != 404 || ct != "" {
		t.Fatalf("got %d %q %v", code, ct, err)
	}
	for _, bad := range []string{"", "000 ", "abc text/plain"} {
		if _, _, err := parseCurlWrite(bad); err == nil {
			t.Errorf("parseCurlWrite(%q) accepted", bad)
		}
	}
}

func TestTFTPServed(t *testing.T) {
	if ok, err := tftpServed(0); !ok || err != nil {
		t.Fatalf("exit 0: %v %v", ok, err)
	}
	if ok, err := tftpServed(68); ok || err != nil {
		t.Fatalf("exit 68: %v %v", ok, err)
	}
	if _, err := tftpServed(28); err == nil {
		t.Fatal("exit 28 (timeout) counted as an answer")
	}
}

func TestParseVmHWM(t *testing.T) {
	status := "Name:\tbooty\nVmPeak:\t 1300000 kB\nVmHWM:\t   31780 kB\nVmRSS:\t   30000 kB\n"
	n, err := parseVmHWM([]byte(status))
	if err != nil || n != 31780*1024 {
		t.Fatalf("parseVmHWM = %d, %v", n, err)
	}
	if _, err := parseVmHWM([]byte("Name:\tbooty\n")); err == nil {
		t.Fatal("no VmHWM accepted")
	}
}
