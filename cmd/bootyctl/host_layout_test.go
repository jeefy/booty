package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// stubHostChecks fakes the host for one test. Preflight reports a root
// Linux host with no problems, the detected layout is l, no ZFS is
// detected (zfsHostRoot is an empty directory; fakeZFSRoot after it
// changes that), the SELinux enforce file reads 1 when enforcing is true,
// and checkDestinations returns errs. It returns the directories
// checkDestinations was asked about. Tests using it must not run in
// parallel.
func stubHostChecks(t *testing.T, l platform.Layout, enforcing bool, errs []string) *[]string {
	t.Helper()
	oldPreflight, oldCheck, oldLayout, oldEnforce, oldZFS := preflightHost, checkDestinations, hostLayout, selinuxEnforcePath, zfsHostRoot
	t.Cleanup(func() {
		preflightHost, checkDestinations, hostLayout, selinuxEnforcePath, zfsHostRoot = oldPreflight, oldCheck, oldLayout, oldEnforce, oldZFS
	})
	zfsHostRoot = t.TempDir()
	preflightHost = func(string) preflightReport {
		return preflightReport{OS: "linux", Arch: runtime.GOARCH, Hostname: "node2", IsRoot: true, HasSystem: true, CgroupsV2: true, FreeGB: 100}
	}
	checked := new([]string)
	checkDestinations = func(dirs ...string) []string {
		*checked = append(*checked, dirs...)
		return errs
	}
	hostLayout = func() platform.Layout { return l }
	stubUpEnvFile(t, "")
	selinuxEnforcePath = filepath.Join(t.TempDir(), "enforce")
	if enforcing {
		if err := os.WriteFile(selinuxEnforcePath, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return checked
}

// enrollCounter stands in for Booty. It counts POST /fleet/enroll and
// refuses every request with 403, so a join that gets as far as enrolling
// stops there without touching the host.
func enrollCounter(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	t.Setenv("BOOTY_TOKEN", "")
	t.Setenv("BOOTY_TOKEN_CACHE", filepath.Join(t.TempDir(), "tokens.json"))
	var enrolls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/fleet/enroll" {
			enrolls.Add(1)
		}
		http.Error(w, `{"error":"invalid enrollment token"}`, http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	return srv, &enrolls
}

func runJoin(t *testing.T, url string, extra ...string) (string, error) {
	t.Helper()
	args := []string{"join", url, "--token", "test-token", "--mac", "aa:bb:cc:dd:ee:02", "--hostname", "node2"}
	return runCLI(t, "", append(args, extra...)...)
}

func TestJoinChecksDestinationsBeforeEnrolling(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	stubHostChecks(t, platform.VarLib, false, []string{"cannot write /var/lib/booty/libexec: /var/lib: read-only file system"})
	out, err := runJoin(t, srv.URL)
	if err == nil {
		t.Fatalf("join passed preflight with an unwritable destination:\n%s", out)
	}
	if !strings.Contains(out, "FAIL: cannot write /var/lib/booty/libexec: /var/lib: read-only file system") {
		t.Errorf("join output lacks the destination FAIL line:\n%s", out)
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("join enrolled %d time(s) before failing preflight; the token must stay unused", n)
	}
}

func TestJoinEnrollsOnceDestinationsPass(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	checked := stubHostChecks(t, platform.VarLib, false, nil)
	out, err := runJoin(t, srv.URL)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("join error = %v, want the stub's 403:\n%s", err, out)
	}
	if n := enrolls.Load(); n != 1 {
		t.Errorf("enroll calls = %d, want 1", n)
	}
	if want := joinDestinations(platform.VarLib.K0sBin(), platform.VarLib); !slices.Equal(*checked, want) {
		t.Errorf("join checked %q, want %q", *checked, want)
	}
	if !strings.Contains(out, "Install layout: var-lib (/var/lib/booty/bin; /usr is read-only)\n") {
		t.Errorf("join output lacks the layout line:\n%s", out)
	}
}

func TestJoinRefusesVarLibK0sUnderSELinux(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	stubHostChecks(t, platform.VarLib, true, nil)
	out, err := runJoin(t, srv.URL)
	if err == nil {
		t.Fatalf("join passed preflight with k0s under /var/lib and SELinux enforcing:\n%s", out)
	}
	want := "FAIL: /var/lib/booty/bin/k0s is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass --k0s-bin with a bin_t path such as /usr/local/bin/k0s.\n"
	if !strings.Contains(out, want) {
		t.Errorf("join output lacks %q:\n%s", want, out)
	}
	// join has no --booty-bin flag, so it must not tell the user to pass one.
	if strings.Contains(out, "--booty-bin") {
		t.Errorf("join output names --booty-bin, which join does not have:\n%s", out)
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("enroll calls = %d, want 0", n)
	}
}

func TestJoinSkipsDestinationCheckWhenNotRoot(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	checked := stubHostChecks(t, platform.UsrLocal, false, []string{"must not be reported"})
	preflightHost = func(string) preflightReport {
		return preflightReport{OS: "linux", Arch: runtime.GOARCH, Errors: []string{"must run as root (re-run with sudo)"}}
	}
	out, err := runJoin(t, srv.URL)
	if err == nil || !strings.Contains(out, "FAIL: must run as root") {
		t.Fatalf("join as non-root: err=%v\n%s", err, out)
	}
	if len(*checked) != 0 || strings.Contains(out, "must not be reported") {
		t.Errorf("destination check ran without root: checked %q\n%s", *checked, out)
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("enroll calls = %d, want 0", n)
	}
}

func TestJoinDryRunNamesDetectedK0sPath(t *testing.T) {
	srv, enrolls := enrollCounter(t)
	stubHostChecks(t, platform.VarLib, false, nil)
	out, err := runJoin(t, srv.URL, "--dry-run")
	if err != nil {
		t.Fatalf("join --dry-run: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Install layout: var-lib (/var/lib/booty/bin; /usr is read-only)\n",
		"install k0s to /var/lib/booty/bin/k0s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("join --dry-run lacks %q:\n%s", want, out)
		}
	}
	if n := enrolls.Load(); n != 0 {
		t.Errorf("dry run enrolled %d time(s)", n)
	}
}

func TestUpDryRunUsesDetectedLayout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		layout platform.Layout
		args   []string
		want   []string
	}{
		{"usr-local", platform.UsrLocal, nil, []string{
			"Install layout: usr-local (/usr/local/bin)\n",
			"ExecStart=/usr/local/bin/k0s controller ",
			"ExecStart=/usr/local/bin/booty\n",
		}},
		{"var-lib", platform.VarLib, nil, []string{
			"Install layout: var-lib (/var/lib/booty/bin; /usr is read-only)\n",
			"ExecStart=/var/lib/booty/bin/k0s controller ",
			"ExecStart=/var/lib/booty/bin/booty\n",
		}},
		{"flags win", platform.VarLib, []string{"--k0s-bin", "/opt/bin/k0s", "--booty-bin", "/opt/bin/booty"}, []string{
			"Install layout: var-lib (/var/lib/booty/bin; /usr is read-only)\n",
			"ExecStart=/opt/bin/k0s controller ",
			"ExecStart=/opt/bin/booty\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHostChecks(t, tc.layout, false, nil)
			out, err := runCLI(t, "", append([]string{"up", "--dry-run", "--endpoint", "192.168.50.10"}, tc.args...)...)
			if err != nil {
				t.Fatalf("up --dry-run: %v\n%s", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("up --dry-run lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestUpChecksDestinationsAndSELinux(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs up without --dry-run; never as root, where a gate bug would install k0s on this host")
	}
	dataDir := t.TempDir()
	checked := stubHostChecks(t, platform.VarLib, true, []string{"cannot write /etc/k0s: /etc: read-only file system"})
	out, err := runCLI(t, "", "up", "--data-dir", dataDir, "--endpoint", "192.168.50.10")
	if err == nil {
		t.Fatalf("up passed preflight:\n%s", out)
	}
	const selinux = " is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass "
	for _, want := range []string{
		"FAIL: /var/lib/booty/bin/k0s" + selinux + "--k0s-bin with a bin_t path such as /usr/local/bin/k0s.\n",
		"FAIL: /var/lib/booty/bin/booty" + selinux + "--booty-bin with a bin_t path such as /usr/local/bin/booty.\n",
		"FAIL: cannot write /etc/k0s: /etc: read-only file system",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("up output lacks %q:\n%s", want, out)
		}
	}
	if want := upDestinations(platform.VarLib.K0sBin(), dataDir, "cilium"); !slices.Equal(*checked, want) {
		t.Errorf("up checked %q, want %q", *checked, want)
	}
	// The gate runs before platform state, PKI or k0s are touched.
	if entries, err := os.ReadDir(dataDir); err != nil || len(entries) != 0 {
		t.Errorf("up wrote into %s before failing preflight: %v %v", dataDir, entries, err)
	}
}
