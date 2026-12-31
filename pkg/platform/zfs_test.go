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
	for _, w := range []string{
		"hostPID: true", "privileged: true", `booty.dev/zfs: "true"`, "/booty-zfs-agent",
		// The agent image ships smartctl and reads the host's devices,
		// by-id links included, through /dev.
		"image: ghcr.io/x/booty:1-zfs-agent\n",
		"- name: dev\n              mountPath: /dev\n",
		"- name: dev\n          hostPath: {path: /dev, type: Directory}\n",
		// Not the default /dev/termination-log, which would be a file on
		// the host's /dev.
		"terminationMessagePath: /tmp/termination-log\n",
	} {
		if !strings.Contains(a, w) {
			t.Errorf("agent.yaml missing %q", w)
		}
	}
	// A digest-pinned or :latest Booty image derives no agent tag: the
	// agent runs the Booty image itself, with the host's smartctl.
	for _, img := range []string{"ghcr.io/x/booty@sha256:" + strings.Repeat("b", 64), "ghcr.io/x/booty:latest"} {
		if a := string(RenderZFSFiles("u", img, State{})["zfs/agent.yaml"]); !strings.Contains(a, "image: "+img+"\n") {
			t.Errorf("agent.yaml for %s does not run it:\n%s", img, a)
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

func TestZFSAgentImage(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	fits, tooLong := strings.Repeat("t", 128-len(ZFSAgentSuffix)), strings.Repeat("t", 129-len(ZFSAgentSuffix))
	longRef := "r.example/" + strings.Repeat("a", 499) + ":v1" // 512 characters
	for _, tc := range []struct{ in, want string }{
		{"ghcr.io/jeefy/booty:v1.2.0", "ghcr.io/jeefy/booty:v1.2.0-zfs-agent"},
		{"ghcr.io/jeefy/booty:main", "ghcr.io/jeefy/booty:main-zfs-agent"},
		{"10.77.0.1:5000/booty:0123abc-dirty", "10.77.0.1:5000/booty:0123abc-dirty-zfs-agent"},
		{"ghcr.io/jeefy/booty:" + fits, "ghcr.io/jeefy/booty:" + fits + "-zfs-agent"},
		// Kept: only stable releases publish latest-zfs-agent, so main and
		// dev builds, whose default is :latest, would get an image that
		// may not exist. A registry port is not a tag.
		{"ghcr.io/jeefy/booty:latest", "ghcr.io/jeefy/booty:latest"},
		{"ghcr.io/jeefy/booty", "ghcr.io/jeefy/booty"},
		{"10.77.0.1:5000/booty", "10.77.0.1:5000/booty"},
		// Kept: the variant's digest cannot be derived, a tag may not
		// exceed 128 characters, and a ref may not exceed 512.
		{"ghcr.io/jeefy/booty:v1.2.0" + digest, "ghcr.io/jeefy/booty:v1.2.0" + digest},
		{"ghcr.io/jeefy/booty" + digest, "ghcr.io/jeefy/booty" + digest},
		{"ghcr.io/jeefy/booty:" + tooLong, "ghcr.io/jeefy/booty:" + tooLong},
		{longRef, longRef},
	} {
		got := ZFSAgentImage(tc.in)
		if got != tc.want {
			t.Errorf("ZFSAgentImage(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if err := ValidateImageRef(got); err != nil {
			t.Errorf("ZFSAgentImage(%q): %v", tc.in, err)
		}
	}
}
