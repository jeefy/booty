package platform

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/kubeadm"
)

// setBuildVersion sets the build version for one test.
func setBuildVersion(t *testing.T, v string) {
	t.Helper()
	old := buildVersion
	t.Cleanup(func() { buildVersion = old })
	SetBuildVersion(v)
}

func TestDefaultBootyImageVersion(t *testing.T) {
	t.Setenv(config.BootyImageEnv, "")
	for _, tc := range []struct{ version, want string }{
		{"v1.1.0", "ghcr.io/jeefy/booty:v1.1.0"},
		{"v1.2.0-rc.1", "ghcr.io/jeefy/booty:v1.2.0-rc.1"},
		{"v1.1.0-3-gabc1234", "ghcr.io/jeefy/booty:latest"},
		{"v1.1.0-3-gabc1234-dirty", "ghcr.io/jeefy/booty:latest"},
		{"v1.1.0-dirty", "ghcr.io/jeefy/booty:latest"},
		{"main", "ghcr.io/jeefy/booty:latest"},
		{"dev", "ghcr.io/jeefy/booty:latest"},
		{"", "ghcr.io/jeefy/booty:latest"},
	} {
		setBuildVersion(t, tc.version)
		if got := DefaultBootyImage(); got != tc.want {
			t.Errorf("version %q: DefaultBootyImage = %q, want %q", tc.version, got, tc.want)
		}
	}
	t.Setenv(config.BootyImageEnv, "registry.example/booty:abc")
	setBuildVersion(t, "v1.1.0")
	if got := DefaultBootyImage(); got != "registry.example/booty:abc" {
		t.Errorf("with $%s set: DefaultBootyImage = %q, want it", config.BootyImageEnv, got)
	}
}

// bootstrapRecord runs RunBootstrap with image (empty: none) against a
// Kubernetes client with no API server, on a solo state with a MetalLB pool
// and the bootstrap record prev, and returns the record the run leaves.
// The run fails its first step, after it has recorded its inputs.
func bootstrapRecord(t *testing.T, prev BootstrapState, image string) BootstrapState {
	t.Helper()
	m, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	st := m.State()
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	st.Bootstrap = prev
	if err := m.Save(st); err != nil {
		t.Fatal(err)
	}
	err = RunBootstrap(context.Background(), BootstrapConfig{
		Manager:      m,
		K8s:          k8s.FromConfig(kubeadm.KubeConfig{}),
		BootyImage:   image,
		WaitTimeout:  time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err == nil {
		t.Fatal("a bootstrap without an API server succeeded")
	}
	rec := m.State().Bootstrap
	if rec.StartedAt == "" {
		t.Fatalf("bootstrap stopped before it recorded a run: %v", err)
	}
	return rec
}

func TestRunBootstrapRecordsBootyImageEnv(t *testing.T) {
	t.Setenv(config.BootyImageEnv, "registry.example/booty:abc")
	rec := bootstrapRecord(t, BootstrapState{}, "")
	if rec.BootyImage != "registry.example/booty:abc" || rec.BootyImageSource != BootyImageDefault {
		t.Errorf("recorded Booty image %q (source %q), want %q (source %q)", rec.BootyImage, rec.BootyImageSource, "registry.example/booty:abc", BootyImageDefault)
	}
}

func TestRunBootstrapRederivesDefaultImage(t *testing.T) {
	t.Setenv(config.BootyImageEnv, "")
	setBuildVersion(t, "v1.1.0")
	for _, tc := range []struct {
		name       string
		prev       BootstrapState
		image      string
		want, from string
	}{
		{"default moves with the release", BootstrapState{BootyImage: "ghcr.io/jeefy/booty:v1.0.0", BootyImageSource: BootyImageDefault}, "", "ghcr.io/jeefy/booty:v1.1.0", BootyImageDefault},
		{"given image stays", BootstrapState{BootyImage: "registry.example/booty:pinned", BootyImageSource: BootyImageGiven}, "", "registry.example/booty:pinned", BootyImageGiven},
		{"recorded before sources were", BootstrapState{BootyImage: "registry.example/booty:pinned"}, "", "registry.example/booty:pinned", BootyImageGiven},
		{"flag wins", BootstrapState{BootyImage: "registry.example/booty:pinned"}, "registry.example/booty:new", "registry.example/booty:new", BootyImageGiven},
	} {
		rec := bootstrapRecord(t, tc.prev, tc.image)
		if rec.BootyImage != tc.want || rec.BootyImageSource != tc.from {
			t.Errorf("%s: recorded %q (source %q), want %q (source %q)", tc.name, rec.BootyImage, rec.BootyImageSource, tc.want, tc.from)
		}
	}
}

func TestRenderGitOpsRepoImageFromEnv(t *testing.T) {
	t.Setenv(config.BootyImageEnv, "registry.example/booty:abc")
	files, err := RenderGitOpsRepo(TemplateOptions{State: DefaultState(ModeSolo, "192.168.50.10")})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if strings.Contains(string(data), DefaultBootyContainerImage) {
			t.Errorf("%s renders %s although $%s is set", name, DefaultBootyContainerImage, config.BootyImageEnv)
		}
	}
	// The agent runs the ZFS agent image of $BOOTY_IMAGE (ZFSAgentImage).
	if !strings.Contains(string(files["zfs/agent.yaml"]), "image: registry.example/booty:abc-zfs-agent\n") {
		t.Errorf("zfs/agent.yaml does not run the ZFS agent image of $%s:\n%s", config.BootyImageEnv, files["zfs/agent.yaml"])
	}
}

// TestSyncConfigToGitOpsFollowsDefaultImage: after an upgrade, a config
// sync derives the default image again, so the jobs run the new release's
// image and not the one the last bootstrap recorded.
func TestSyncConfigToGitOpsFollowsDefaultImage(t *testing.T) {
	t.Setenv(config.BootyImageEnv, "")
	setBuildVersion(t, "v1.1.0")
	repo, giteaURL := newGitOpsRepo(t)
	pm, err := Open(t.TempDir(), ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("pat"); err != nil {
		t.Fatal(err)
	}
	st := pm.State()
	st.Bootstrap = BootstrapState{BootyImage: BootyImageRepo + ":v1.0.0", BootyImageSource: BootyImageDefault}
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := SyncConfigToGitOps(context.Background(), BootstrapConfig{Manager: pm, GiteaExternalURL: giteaURL}, "upgrade"); err != nil {
		t.Fatal(err)
	}
	const cronJob = "renovate/pr-gate-cronjob.yaml"
	got, ok := repo.content(cronJob)
	if !ok {
		t.Fatalf("the sync did not commit %s", cronJob)
	}
	if !strings.Contains(got, BootyImageRepo+":v1.1.0") || strings.Contains(got, ":v1.0.0") {
		t.Errorf("%s does not run %s:v1.1.0 after the upgrade:\n%s", cronJob, BootyImageRepo, got)
	}
}
