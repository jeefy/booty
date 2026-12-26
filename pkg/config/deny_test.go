package config

import "testing"

// The files and trees a data dir can hold that must never be served over
// /data/ or TFTP. auth/, platform/, bin/, libexec/ and local-path/ are
// written by the homelab platform release; denying them here keeps a data
// dir that release used safe after a rollback onto 1.1.x.
func TestDeniedDataPathForPrivateTrees(t *testing.T) {
	for _, tc := range []struct {
		path   string
		denied bool
	}{
		{"", true},
		{"/", true},
		{"hardware.json", true},
		{"/config/../hardware.json", true},
		{"flatcar_pin.txt", true},
		{"x.tmp", true},
		{"flatcar/stable/x.tmp", true},
		{"registry", true},
		{"registry/blobs/x", true},
		{"cluster", true},
		{"cluster/pki/ca.key", true},
		{"auth", true},
		{"auth/session.key", true},
		{"/auth/../auth/notify.token", true},
		{"platform", true},
		{"platform/gitea.token", true},
		{"bin/k0s", true},
		{"libexec/node-health.sh", true},
		{"local-path", true},
		{"local-path/pvc-1/data.db", true},
		{"authors.txt", false},
		{"platforms/x", false},
		{"clusters/x", false},
		{"binaries/x", false},
		{"local-paths/x", false},
		{"config/ignition.yaml", false},
		{"flatcar/stable/flatcar_production_pxe.vmlinuz", false},
	} {
		if got := DeniedDataPathFor(tc.path, "hardware.json"); got != tc.denied {
			t.Errorf("DeniedDataPathFor(%q) = %v, want %v", tc.path, got, tc.denied)
		}
	}
}

// config.DataPath joins an absolute --hardwareMap onto DataDir like a
// relative one, so the map must be denied by its DataDir-relative path.
func TestDeniedDataPathForAbsoluteHardwareMap(t *testing.T) {
	for _, tc := range []struct{ path, hardwareMap string }{
		{"hardware.json", "/hardware.json"},
		{"maps/hardware.json", "/maps/hardware.json"},
		{"/maps/hardware.json", "/maps/hardware.json"},
		{"maps/x/../hardware.json", "/maps/./hardware.json"},
		{"maps/hardware.json", "maps/hardware.json"},
	} {
		if !DeniedDataPathFor(tc.path, tc.hardwareMap) {
			t.Errorf("DeniedDataPathFor(%q, %q) = false, want true", tc.path, tc.hardwareMap)
		}
	}
	if DeniedDataPathFor("maps/other.json", "/maps/hardware.json") {
		t.Error("only the hardware map itself is denied, not its directory")
	}
}
