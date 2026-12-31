package platform

import (
	"slices"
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

// fullyEnabledRepo renders a GitOps repo with every optional Application
// enabled, for the tests that check a property across all Applications.
func fullyEnabledRepo(t *testing.T) map[string][]byte {
	t.Helper()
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
	return files
}

// Only metallb ignores differences (E2). Every other Application applies its
// desired state as-is, so the shared renderers must not carry these options.
func TestOnlyMetalLBIgnoresDifferences(t *testing.T) {
	files := fullyEnabledRepo(t)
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

// TestOnlyDemocraticCSIAppsSkipServerSideDiff keeps the Server-Side Diff
// opt-out of defect Z5 to the two democratic-csi Applications. Every other
// Application of a fully enabled repo keeps Argo CD's default, the
// Server-Side Diff (B14), and every Application, the two included, still
// applies with ServerSideApply=true.
func TestOnlyDemocraticCSIAppsSkipServerSideDiff(t *testing.T) {
	files := fullyEnabledRepo(t)
	optOut := map[string]bool{"argocd-apps/democratic-csi-dataset.yaml": true, "argocd-apps/democratic-csi-zvol.yaml": true}
	for p := range optOut {
		if _, ok := files[p]; !ok {
			t.Fatalf("%s not rendered", p)
		}
	}
	n := 0
	for p, b := range files {
		if !strings.HasPrefix(p, "argocd-apps/") {
			continue
		}
		n++
		var app argoAppMeta
		if err := yaml.Unmarshal(b, &app); err != nil {
			t.Fatalf("%s: %v\n%s", p, err, b)
		}
		got, has := app.Metadata.Annotations[compareOptionsAnnotation]
		if want := optOut[p]; has != want {
			t.Errorf("%s: has annotation %s %v (%q), want %v", p, compareOptionsAnnotation, has, got, want)
		}
		if !slices.Contains(app.Spec.SyncPolicy.SyncOptions, "ServerSideApply=true") {
			t.Errorf("%s: syncOptions %q lack ServerSideApply=true", p, app.Spec.SyncPolicy.SyncOptions)
		}
	}
	if n < 20 {
		t.Fatalf("checked only %d Applications, want at least 20", n)
	}
}
