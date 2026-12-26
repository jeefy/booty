package platform

import (
	"strings"
	"testing"
)

func TestSoloControllerUnitLabels(t *testing.T) {
	unit := SoloControllerUnit("/usr/local/bin/k0s", []string{ZFSNodeLabel + "=true"})
	want := "ExecStart=/usr/local/bin/k0s controller -c /etc/k0s/k0s.yaml --enable-worker --no-taints --disable-components=helm,autopilot --labels=booty.dev/zfs=true\n"
	if !strings.Contains(unit, want) {
		t.Errorf("SoloControllerUnit with the ZFS label lacks %q:\n%s", want, unit)
	}
	if unit := SoloControllerUnit("/usr/local/bin/k0s", nil); strings.Contains(unit, "--labels") {
		t.Errorf("SoloControllerUnit without labels passes --labels:\n%s", unit)
	}
}

func TestWorkerUnitLabels(t *testing.T) {
	unit := WorkerUnit("/usr/local/bin/k0s", []string{ZFSNodeLabel + "=true"})
	want := "ExecStart=/usr/local/bin/k0s worker --token-file /etc/k0s/token --labels=booty.dev/zfs=true\n"
	if !strings.Contains(unit, want) {
		t.Errorf("WorkerUnit with the ZFS label lacks %q:\n%s", want, unit)
	}
	if unit := WorkerUnit("/usr/local/bin/k0s", nil); strings.Contains(unit, "--labels") {
		t.Errorf("WorkerUnit without labels passes --labels:\n%s", unit)
	}
}
