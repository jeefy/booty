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
		"/etc/k0s/containerd.d",
		"/etc/sysctl.d",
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
		{platform.UsrLocal, []string{"/usr/local/bin", "/etc/k0s", "/etc/k0s/containerd.d", "/etc/sysctl.d", "/etc/systemd/system", "/usr/local/lib/booty"}},
		{platform.VarLib, []string{"/var/lib/booty/bin", "/etc/k0s", "/etc/k0s/containerd.d", "/etc/sysctl.d", "/etc/systemd/system", "/var/lib/booty/libexec"}},
	} {
		if got := joinDestinations(tc.l.K0sBin(), tc.l); !slices.Equal(got, tc.want) {
			t.Errorf("joinDestinations(%s) = %q, want %q", tc.l.Name, got, tc.want)
		}
	}
}

func TestExecLabelErrors(t *testing.T) {
	msg := func(p, flag, example string) string {
		return p + " is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass " + flag + " with a bin_t path such as " + example + "."
	}
	bins := []binFlag{
		{"--k0s-bin", "/var/lib/booty/bin/k0s"},
		{"--booty-bin", "/usr/local/bin/booty"},
		{"--k0s-bin", "/var/libexec/k0s"},                // not under /var/lib/
		{"--booty-bin", "/var/lib/booty/x/../bin/booty"}, // cleaned before the check
	}
	enforcing := []string{
		msg("/var/lib/booty/bin/k0s", "--k0s-bin", "/usr/local/bin/k0s"),
		msg("/var/lib/booty/bin/booty", "--booty-bin", "/usr/local/bin/booty"),
	}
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

func TestCheckWritableSymlinks(t *testing.T) {
	root := t.TempDir()
	symlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	// /var/lib/booty pointing at storage that is not mounted.
	dangling := filepath.Join(root, "dangling")
	symlink(filepath.Join(root, "unmounted", "booty"), dangling)
	loop := filepath.Join(root, "loop")
	symlink("loop", loop)
	// Fedora CoreOS's /usr/local -> ../var/usrlocal.
	if err := os.Mkdir(filepath.Join(root, "usrlocal"), 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "linked")
	symlink("usrlocal", linked)

	msg := func(dir, link string) string {
		return "cannot create " + dir + ": " + link + " is a symlink that does not resolve to a directory"
	}
	bin, libexec := filepath.Join(dangling, "bin"), filepath.Join(dangling, "libexec")
	loopBin := filepath.Join(loop, "bin")
	got := checkWritable(
		bin,
		libexec,
		bin+"/", // the same directory after filepath.Clean: reported once
		dangling,
		loopBin,
		linked, // the symlink itself resolves to a directory: no error
		filepath.Join(linked, "bin"),
		filepath.Join(linked, "lib", "booty"),
	)
	want := []string{
		msg(bin, dangling),
		msg(libexec, dangling),
		msg(dangling, dangling),
		msg(loopBin, loop),
	}
	if !slices.Equal(got, want) {
		t.Errorf("checkWritable =\n%q\nwant\n%q", got, want)
	}
	for _, p := range []string{
		filepath.Join(root, "unmounted"),
		filepath.Join(root, "usrlocal", "bin"),
		filepath.Join(root, "usrlocal", "lib"),
	} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("checkWritable created %s (stat err %v)", p, err)
		}
	}
}
