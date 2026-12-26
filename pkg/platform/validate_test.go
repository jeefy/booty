package platform

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateRepo(t *testing.T) {
	for _, ok := range []string{"homelab/homelab", "me/my-repo.x", "A_b/c"} {
		if err := ValidateRepo(ok); err != nil {
			t.Errorf("ValidateRepo(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "nope", "/x", "x/", "a/b/c", "a/b\nmetadata: x", "a/b c", "a/b.git", "a/../b", "-a/b"} {
		if err := ValidateRepo(bad); err == nil {
			t.Errorf("ValidateRepo(%q) = nil, want error", bad)
		}
	}
}

func TestValidateImageRef(t *testing.T) {
	for _, ok := range []string{DefaultBootyContainerImage, "ghcr.io/jeefy/booty:v1.2.3", "localhost:5000/booty", "booty@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"} {
		if err := ValidateImageRef(ok); err != nil {
			t.Errorf("ValidateImageRef(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "x\n      command: [sh]", "a b", "img:\"x\"", "UPPER/case"} {
		if err := ValidateImageRef(bad); err == nil {
			t.Errorf("ValidateImageRef(%q) = nil, want error", bad)
		}
	}
}

func TestRenderGitOpsRepoRejectsInjection(t *testing.T) {
	if _, err := RenderGitOpsRepo(TemplateOptions{Repo: "a/b\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected repo")
	}
	if _, err := RenderGitOpsRepo(TemplateOptions{BootyImage: "x\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected image")
	}
	if _, err := RenderGitOpsRepo(TemplateOptions{BootyURL: "http://x\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected booty URL")
	}
}

func TestCascadeFinalizerOnlyOnOptionalApps(t *testing.T) {
	st := DefaultState(ModeSolo, "10.0.0.1")
	st.Monitoring = MonitoringPrometheus
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	has := func(p string) bool { return strings.Contains(string(files[p]), cascadeFinalizer) }
	if !has("argocd-apps/monitoring.yaml") {
		t.Error("monitoring Application lacks cascade finalizer")
	}
	for _, p := range []string{"argocd-apps/bootstrap.yaml", "argocd-apps/argocd.yaml", "argocd-apps/gitea.yaml"} {
		if _, ok := files[p]; !ok {
			t.Fatalf("%s not rendered", p)
		}
		if has(p) {
			t.Errorf("%s must not cascade-delete", p)
		}
	}
	if _, err := yamlDecode(files["argocd-apps/monitoring.yaml"]); err != nil {
		t.Errorf("monitoring Application invalid YAML: %v", err)
	}
}

func yamlDecode(b []byte) (map[string]any, error) {
	var out map[string]any
	err := yaml.Unmarshal(b, &out)
	return out, err
}

// Only metallb ignores differences (E2). Every other Application applies its
// desired state as-is, so the shared renderers must not carry these options.
func TestOnlyMetalLBIgnoresDifferences(t *testing.T) {
	st := fleetState()
	st.Networking.MetalLBPool = "10.0.0.200-10.0.0.210"
	st.Monitoring = MonitoringPrometheus
	st.GiteaDB = GiteaDBPostgres
	st.Addons.Fleet.Telemetry, st.Addons.Fleet.ImageChecks.Enabled = true, true
	st.Addons.Backups.Enabled = true
	st.Addons.Storage = StorageConfig{Enabled: true, ParentDataset: "tank/k8s", DefaultClass: StorageDefaultDataset, Zvol: true}
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["argocd-apps/metallb.yaml"]; !ok {
		t.Fatal("metallb Application not rendered")
	}
	n := 0
	for p, b := range files {
		if !strings.HasPrefix(p, "argocd-apps/") || p == "argocd-apps/metallb.yaml" {
			continue
		}
		n++
		if strings.Contains(string(b), "ignoreDifferences") || strings.Contains(string(b), "RespectIgnoreDifferences") {
			t.Errorf("%s ignores differences", p)
		}
	}
	if n < 20 {
		t.Fatalf("checked only %d other Applications, want at least 20", n)
	}
}
