package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeniedDataPathForInstallDirs(t *testing.T) {
	for _, tc := range []struct {
		path   string
		denied bool
	}{
		{"bin", true},
		{"bin/k0s", true},
		{"/bin/../bin/booty", true},
		{"libexec", true},
		{"libexec/node-health.sh", true},
		{"binaries/x", false},
		{"flatcar/bin/x", false},
	} {
		if got := DeniedDataPathFor(tc.path, "hardware.json"); got != tc.denied {
			t.Errorf("DeniedDataPathFor(%q) = %v, want %v", tc.path, got, tc.denied)
		}
	}
}

// TestDeniedDataPathForLocalPathVolumes covers the local-path tree, where
// homelab hosts bootstrapped with /var/lib/booty/local-path as their storage
// dir keep their PersistentVolumes: no serving channel may read them (S7).
func TestDeniedDataPathForLocalPathVolumes(t *testing.T) {
	for _, tc := range []struct {
		path   string
		denied bool
	}{
		{"local-path", true},
		{"local-path/", true},
		{"local-path/pvc-0b1c_gitea_gitea-data/gitea/conf/app.ini", true},
		{"/local-path/../local-path/pvc-1_ns_claim/data", true},
		{"config/../local-path/pvc-1_ns_claim/config.yaml", true},
		{"local-pathx/y", false},
		{"config/local-path/x.yaml", false},
	} {
		if got := DeniedDataPathFor(tc.path, "hardware.json"); got != tc.denied {
			t.Errorf("DeniedDataPathFor(%q) = %v, want %v", tc.path, got, tc.denied)
		}
	}
}

// TestDeniedDataPathForAbsoluteHardwareMap covers S8: the hardware map is
// read from <dataDir>/<hardwareMap> (DataPath joins even an absolute value
// under the data dir), so an absolute value must deny that same file.
func TestDeniedDataPathForAbsoluteHardwareMap(t *testing.T) {
	for _, tc := range []struct {
		path, hardwareMap string
		denied            bool
	}{
		{"hardware.json", "/hardware.json", true},
		{"/hardware.json", "/hardware.json", true},
		{"etc/booty/hw.json", "/etc/booty/hw.json", true},
		{"hw.json", "./hw.json", true},
		{"hw.json", "/etc/booty/hw.json", false},
		{"etc/booty/other.json", "/etc/booty/hw.json", false},
	} {
		if got := DeniedDataPathFor(tc.path, tc.hardwareMap); got != tc.denied {
			t.Errorf("DeniedDataPathFor(%q, %q) = %v, want %v", tc.path, tc.hardwareMap, got, tc.denied)
		}
	}
}

// TestDeniedDataPathForFoldsCase covers A14: on a data dir on a
// case-insensitive filesystem (vfat, exFAT, a ZFS dataset with
// casesensitivity=insensitive, ext4 or f2fs with casefold, a bind
// mount from macOS), a name in other letter case opens the same file. The
// names also match with U+017F (ſ) for s, U+212A (Kelvin sign) for k and
// U+0130 (İ) or U+0131 (ı) for i, as such filesystems may fold them.
func TestDeniedDataPathForFoldsCase(t *testing.T) {
	for _, tc := range []struct {
		path, hardwareMap string
		denied            bool
	}{
		{"AUTH/session.key", "hardware.json", true},
		{"Auth/session.key", "hardware.json", true},
		{"/aUtH/../AUTH/notify.token", "hardware.json", true},
		{"CLUSTER/pki/ca.key", "hardware.json", true},
		{"clu\u017Fter/pki/ca.key", "hardware.json", true},
		{"Regi\u017Ftry/blobs/x", "hardware.json", true},
		{"Platform/gitea.token", "hardware.json", true},
		{"BIN/k0s", "hardware.json", true},
		{"b\u0131n/k0s", "hardware.json", true},
		{"REG\u0130STRY/blobs/x", "hardware.json", true},
		{"flatcar_p\u0131n.txt", "hardware.json", true},
		{"LibExec/node-health.sh", "hardware.json", true},
		{"LOCAL-PATH/pvc-1/data.db", "hardware.json", true},
		{"HARDWARE.JSON", "hardware.json", true},
		{"Hardware.Json", "/hardware.json", true},
		{"ETC/booty/HW.json", "/etc/booty/hw.json", true},
		{"hosts/\u212Avm.json", "hosts/kvm.json", true},
		{"FLATCAR_PIN.TXT", "hardware.json", true},
		{"x.TMP", "hardware.json", true},
		{"flatcar/stable/x.Tmp", "hardware.json", true},
		{"AUTHORS.txt", "hardware.json", false},
		{"Clusters/x", "hardware.json", false},
		{"config/AUTH/x.yaml", "hardware.json", false},
		{"x.TMPL", "hardware.json", false},
		{"HARDWARE.JSON.bak", "hardware.json", false},
	} {
		if got := DeniedDataPathFor(tc.path, tc.hardwareMap); got != tc.denied {
			t.Errorf("DeniedDataPathFor(%q, %q) = %v, want %v", tc.path, tc.hardwareMap, got, tc.denied)
		}
	}
}

// TestDeniedDataPathInFollowsAliases covers A14 beyond the name: a path
// that reaches a denied file or tree under another name is denied in the
// data dir as it is. A symlink stands in for the alias a case-insensitive
// or normalizing filesystem makes of a directory, a hard link for that of
// a file. A denied tree that is itself a symlink stands in for the alias
// that only file identity catches: platform -> secrets, then secrets/x.
// Missing files, Booty's release links, symlink loops and links that
// leave the root keep their usual answer from the caller's open. On a
// filesystem that ignores letter case the test is skipped.
func TestDeniedDataPathInFollowsAliases(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	for _, name := range []string{
		"auth/session.key", "auth/sub/keep", "cluster/pki/ca.key", "secrets/gitea.token",
		"hardware.json", "flatcar_pin.txt", "plain.txt", "sub/inner.txt", "releases/v1/kernel", "upload.tmp",
	} {
		p := filepath.Join(data, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(data, "AUTH")); err == nil {
		t.Skip("the temp dir's filesystem ignores letter case")
	}
	for link, target := range map[string]string{
		"AUTH":                     "auth",
		"\uff41\uff55\uff54\uff48": "auth",
		"pki":                      "cluster/pki",
		"ca.pem":                   "cluster/pki/ca.key",
		"up":                       "auth/sub",
		"hwlink":                   "hardware.json",
		"upload.bin":               "upload.tmp",
		"platform":                 "secrets",
		"releases/current":         "v1",
		"sub/rel":                  "../sub",
		"loop":                     "loop",
		"out":                      "../outside",
	} {
		if err := os.Symlink(target, filepath.Join(data, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"hw-alias.json": "hardware.json", "pin-alias.txt": "flatcar_pin.txt"} {
		if err := os.Link(filepath.Join(data, target), filepath.Join(data, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	for _, tc := range []struct {
		path, hardwareMap string
		denied            bool
	}{
		{"AUTH/session.key", "hardware.json", true},
		{"\uff41\uff55\uff54\uff48/session.key", "hardware.json", true},
		{"\uff41\uff55\uff54\uff48/new.yaml", "hardware.json", true},
		{"\uff41\uff55\uff54\uff48", "hardware.json", true},
		{"pki/ca.key", "hardware.json", true},
		{"pki/missing.key", "hardware.json", true},
		{"ca.pem", "hardware.json", true},
		{"up/../session.key", "hardware.json", true},
		{"sub/rel/../auth/session.key", "hardware.json", true},
		{"hwlink", "hardware.json", true},
		{"upload.bin", "hardware.json", true},
		{"hw-alias.json", "hardware.json", true},
		{"hw-alias.json", "/hardware.json", true},
		{"pin-alias.txt", "hardware.json", true},
		{"secrets/gitea.token", "hardware.json", true},
		{"secrets/new.yaml", "hardware.json", true},
		{"secrets", "hardware.json", true},
		{"hw-alias.json", "other.json", false},
		{"plain.txt", "hardware.json", false},
		{"sub/inner.txt", "hardware.json", false},
		{"sub/../plain.txt", "hardware.json", false},
		{"missing.txt", "hardware.json", false},
		{"newdir/new.yaml", "hardware.json", false},
		{"releases/current/kernel", "hardware.json", false},
		{"loop", "hardware.json", false},
		{"loop/x", "hardware.json", false},
		{"out/x", "hardware.json", false},
	} {
		if got := DeniedDataPathIn(root, tc.path, tc.hardwareMap); got != tc.denied {
			t.Errorf("DeniedDataPathIn(%q, %q) = %v, want %v", tc.path, tc.hardwareMap, got, tc.denied)
		}
	}
	// Without a root only the name is checked.
	if !DeniedDataPathIn(nil, "AUTH/session.key", "hardware.json") || DeniedDataPathIn(nil, "pki/ca.key", "hardware.json") {
		t.Error("DeniedDataPathIn(nil, ...) must check the name, and only the name")
	}
}
