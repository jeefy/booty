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
