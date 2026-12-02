package platform

import (
	"strings"
	"testing"
)

func TestRenderZFSFiles(t *testing.T) {
	f := RenderZFSFiles("http://g/r.git", "ghcr.io/x/booty:1", State{Monitoring: MonitoringPrometheus})
	for _, k := range []string{"argocd-apps/zfs.yaml", "zfs/agent.yaml", "zfs/monitoring.yaml", "zfs/crds/storage.bluefin.io_zfspools.yaml"} {
		if len(f[k]) == 0 {
			t.Errorf("missing %s", k)
		}
	}
	if app := string(f["argocd-apps/zfs.yaml"]); !strings.Contains(app, "    path: zfs\n    directory:\n      recurse: true\n") {
		t.Errorf("zfs app does not recurse into zfs/crds and zfs/resources:\n%s", app)
	}
	a := string(f["zfs/agent.yaml"])
	for _, w := range []string{"hostPID: true", "privileged: true", `booty.dev/zfs: "true"`, "image: ghcr.io/x/booty:1", "/booty-zfs-agent"} {
		if !strings.Contains(a, w) {
			t.Errorf("agent.yaml missing %q", w)
		}
	}
	m := string(f["zfs/monitoring.yaml"])
	for _, w := range []string{"ZFSPoolDegraded", "> 80", "ZFSDiskSMARTFailing", "ZFSScrubOverdue", "}}% full"} {
		if !strings.Contains(m, w) {
			t.Errorf("monitoring missing %q", w)
		}
	}
	if _, ok := RenderZFSFiles("u", "i", State{})["zfs/monitoring.yaml"]; ok {
		t.Error("monitoring rendered without prometheus")
	}
}
