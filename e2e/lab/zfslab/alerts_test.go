package zfslab

import (
	"testing"

	"github.com/jeefy/booty/e2e/lab/labtest"
)

func TestAlerts(t *testing.T) {
	alerts := []labtest.PromAlert{
		{Name: "ZFSPoolDegraded", State: "pending", Labels: map[string]string{"node": "node1", "pool": "tank"}},
		{Name: "ZFSPoolDegraded", State: "firing", Labels: map[string]string{"node": "node2", "pool": "backup"}},
		{Name: "Watchdog", State: "firing", Labels: map[string]string{}},
	}
	tank := map[string]string{"node": "node1", "pool": "tank"}
	if FiringAlert(alerts, "ZFSPoolDegraded", tank) {
		t.Error("pending tank alert counted as firing")
	}
	if !AlertPresent(alerts, "ZFSPoolDegraded", tank) {
		t.Error("pending tank alert not present")
	}
	if !FiringAlert(alerts, "ZFSPoolDegraded", map[string]string{"pool": "backup"}) {
		t.Error("firing backup alert not found")
	}
	if AlertPresent(alerts, "ZFSPoolDegraded", map[string]string{"pool": "tank", "node": "node2"}) {
		t.Error("label mismatch matched")
	}
	if !FiringAlert(alerts, "Watchdog", nil) || AlertPresent(nil, "Watchdog", nil) {
		t.Error("nil label set or nil alert list mishandled")
	}
}
