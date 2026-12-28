package config

import "testing"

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
