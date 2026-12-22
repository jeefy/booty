package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

func TestUpDestinations(t *testing.T) {
	base := []string{
		"/var/lib/booty/bin",
		"/etc/k0s",
		"/var/lib/k0s/pki",
		"/var/lib/k0s/manifests/booty",
		"/etc/booty",
		"/etc/systemd/system",
		"/srv/booty",
	}
	withCNI := append(slices.Clone(base), "/opt/booty")
	for _, tc := range []struct {
		cni  string
		want []string
	}{
		{"cilium", withCNI},
		{"flannel", withCNI},
		{"calico", base},
		{"none", base},
	} {
		if got := upDestinations("/var/lib/booty/bin/k0s", "/srv/booty", tc.cni); !slices.Equal(got, tc.want) {
			t.Errorf("upDestinations(cni=%s) =\n%q\nwant\n%q", tc.cni, got, tc.want)
		}
	}
}

func TestJoinDestinations(t *testing.T) {
	for _, tc := range []struct {
		l    platform.Layout
		want []string
	}{
		{platform.UsrLocal, []string{"/usr/local/bin", "/etc/k0s", "/etc/systemd/system", "/usr/local/lib/booty"}},
		{platform.VarLib, []string{"/var/lib/booty/bin", "/etc/k0s", "/etc/systemd/system", "/var/lib/booty/libexec"}},
	} {
		if got := joinDestinations(tc.l.K0sBin(), tc.l); !slices.Equal(got, tc.want) {
			t.Errorf("joinDestinations(%s) = %q, want %q", tc.l.Name, got, tc.want)
		}
	}
}

func TestExecLabelErrors(t *testing.T) {
	msg := func(p string) string {
		return p + " is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass --k0s-bin/--booty-bin with a bin_t path such as /usr/local/bin."
	}
	bins := []string{
		"/var/lib/booty/bin/k0s",
		"/usr/local/bin/booty",
		"/var/libexec/k0s",              // not under /var/lib/
		"/var/lib/booty/x/../bin/booty", // cleaned before the check
	}
	enforcing := []string{msg("/var/lib/booty/bin/k0s"), msg("/var/lib/booty/bin/booty")}
	for _, tc := range []struct {
		name    string
		content string // "" leaves the enforce file missing
		want    []string
	}{
		{"missing", "", nil},
		{"permissive", "0", nil},
		{"enforcing", "1", enforcing},
		{"enforcing with newline", "1\n", enforcing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "enforce")
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := execLabelErrors(path, bins...); !slices.Equal(got, tc.want) {
				t.Errorf("execLabelErrors =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}
