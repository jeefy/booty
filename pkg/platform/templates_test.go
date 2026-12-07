package platform

import (
	"encoding/json"
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
)

func TestRenderGitOpsRepoModes(t *testing.T) {
	// Default solo mode: simple ingress, lite monitoring, sqlite gitea.
	soloState := State{
		Mode:                 ModeSolo,
		ControlPlaneEndpoint: "192.168.50.10",
		Networking: NetworkingConfig{
			Exposure: ExposureSimple,
			TLS:      TLSLocalCA,
		},
		Monitoring: MonitoringLite,
		GiteaDB:    GiteaDBSQLite,
	}
	files, err := RenderGitOpsRepo(TemplateOptions{
		State:      soloState,
		BootyURL:   "http://192.168.50.10:8080",
		BootyImage: "ghcr.io/jeefy/booty:latest",
	})
	if err != nil {
		t.Fatalf("RenderGitOpsRepo(solo): %v", err)
	}

	// renovate.json must parse as valid JSON.
	var ren map[string]any
	if err := json.Unmarshal(files["renovate.json"], &ren); err != nil {
		t.Fatalf("renovate.json invalid JSON: %v", err)
	}

	// Simple mode uses NodePort and omits MetalLB & kube-prometheus-stack.
	if _, ok := files["argocd-apps/metallb.yaml"]; ok {
		t.Fatalf("metallb.yaml should not be rendered in simple ingress mode")
	}
	if _, ok := files["argocd-apps/monitoring.yaml"]; ok {
		t.Fatalf("monitoring.yaml should not be rendered in lite monitoring mode")
	}
	if !strings.Contains(string(files["envoy-gateway/gateway.yaml"]), "type: LoadBalancer") {
		t.Fatalf("gateway must always be a LoadBalancer Service")
	}
	if !strings.Contains(string(files["renovate/deploy-watchdog-cronjob.yaml"]), "BOOTY_URL") {
		t.Fatalf("deploy-watchdog cronjob should reference BOOTY_URL")
	}

	// Fleet + custom ingress + MetalLB + Prometheus + CNPG.
	fleetState := State{
		Mode:                 ModeFleet,
		ControlPlaneEndpoint: "192.168.50.10",
		Networking: NetworkingConfig{
			Exposure:    ExposureCustom,
			Domain:      "home.example.com",
			MetalLBPool: "192.168.50.200-192.168.50.250",
			TLS:         TLSLocalCA,
		},
		Monitoring: MonitoringPrometheus,
		GiteaDB:    GiteaDBPostgres,
	}
	fleetFiles, err := RenderGitOpsRepo(TemplateOptions{
		State:    fleetState,
		BootyURL: "http://192.168.50.10:8080",
	})
	if err != nil {
		t.Fatalf("RenderGitOpsRepo(fleet): %v", err)
	}
	for _, want := range []string{
		"argocd-apps/metallb.yaml",
		"metallb/crs/pool.yaml",
		"argocd-apps/monitoring.yaml",
		"monitoring/values.yaml",
		"monitoring/rules/core-cluster.yaml",
		"monitoring/rules/gitops.yaml",
		"monitoring/rules/workloads.yaml",
		"argocd-apps/cloudnative-pg.yaml",
	} {
		if _, ok := fleetFiles[want]; !ok {
			t.Errorf("fleet repo missing expected file %q", want)
		}
	}
	if !strings.Contains(string(fleetFiles["envoy-gateway/gateway.yaml"]), "type: LoadBalancer") {
		t.Fatalf("custom mode gateway should use LoadBalancer")
	}
	if !strings.Contains(string(fleetFiles["monitoring/values.yaml"]), "booty.homelab/managed") {
		t.Fatalf("monitoring values must select booty.homelab/managed AlertmanagerConfig")
	}
	if !strings.Contains(string(fleetFiles["renovate/deploy-watchdog-cronjob.yaml"]), "PROMETHEUS_URL") {
		t.Fatalf("prometheus mode deploy-watchdog should set PROMETHEUS_URL")
	}

	// Verify Argo CD OCI & recursive multi-source wiring for critical platform manifests.
	egApp := string(fleetFiles["argocd-apps/envoy-gateway.yaml"])
	if !strings.Contains(egApp, "repoURL: docker.io/envoyproxy") || !strings.Contains(egApp, "chart: gateway-helm") || !strings.Contains(egApp, "recurse: true") {
		t.Fatalf("envoy-gateway Application must use OCI repoURL without oci:// prefix and recurse routes:\n%s", egApp)
	}
	if !strings.Contains(string(fleetFiles["argocd-apps/cert-manager.yaml"]), "clusterissuers.yaml") {
		t.Fatalf("cert-manager Application must sync cert-manager/clusterissuers.yaml")
	}
	if !strings.Contains(string(fleetFiles["argocd-apps/metallb.yaml"]), "path: metallb/crs") {
		t.Fatalf("metallb Application must sync metallb/crs")
	}
	if !strings.Contains(string(fleetFiles["argocd-apps/monitoring.yaml"]), "alertmanager-config.yaml") {
		t.Fatalf("monitoring Application must sync rules and alertmanager-config.yaml")
	}
	if _, ok := fleetFiles["gitea/db-cluster.yaml"]; !ok {
		t.Fatalf("postgres gitea mode must render gitea/db-cluster.yaml CNPG Cluster")
	}
	if !strings.Contains(string(fleetFiles["argocd-apps/gitea.yaml"]), "path: gitea") {
		t.Fatalf("gitea Application must sync the gitea/ directory (manifest + db-cluster.yaml)")
	}
	if !strings.Contains(string(fleetFiles["gitea/gitea.yaml"]), "gitea-db-app") {
		t.Fatalf("postgres gitea manifest must read CNPG credentials")
	}
}

// K7: Argo CD adopts the Day-0 objects, so the GitOps renders must be the
// same manifests Booty applies (no Helm releases for argocd/gitea).
func TestCoreAppsAdoptDayZeroManifests(t *testing.T) {
	st := DefaultState(ModeSolo, "10.0.0.1")
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	if string(files["gitea/gitea.yaml"]) != string(RenderGiteaManifest(dayZeroGiteaState(st))) {
		t.Fatal("gitea/gitea.yaml differs from the Day-0 Gitea manifest")
	}
	k := string(files["argocd/kustomization.yaml"])
	if !strings.Contains(k, DefaultArgoCDInstallURL) || !strings.Contains(k, "server.insecure") {
		t.Fatalf("argocd kustomization must wrap the Day-0 install manifest:\n%s", k)
	}
	for _, p := range []string{"argocd-apps/argocd.yaml", "argocd-apps/gitea.yaml"} {
		if strings.Contains(string(files[p]), "chart:") {
			t.Fatalf("%s must not be a Helm release", p)
		}
	}
	for p := range files {
		if strings.HasSuffix(p, "values.yaml") && (strings.HasPrefix(p, "argocd/") || strings.HasPrefix(p, "gitea/")) {
			t.Fatalf("stale Helm values rendered: %s", p)
		}
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(k), &doc); err != nil {
		t.Fatalf("kustomization invalid YAML: %v", err)
	}
}

func TestShellQuotingAndValidationHardening(t *testing.T) {
	joinScript := RenderJoinScript("http://192.168.50.10:8080$(id)")
	if strings.Contains(joinScript, `BOOTY_URL="http://`) {
		t.Fatalf("RenderJoinScript must single-quote BOOTY_URL to prevent command substitution:\n%s", joinScript)
	}
	healthScript := RenderNodeHealthScript("http://192.168.50.10:8080", "aa:bb:cc:dd:ee:01", "node`id`")
	if strings.Contains(healthScript, `HOSTNAME="`) {
		t.Fatalf("RenderNodeHealthScript must single-quote HOSTNAME to prevent command substitution:\n%s", healthScript)
	}

	if err := ValidateDomain("good.example.com"); err != nil {
		t.Fatalf("ValidateDomain(good): %v", err)
	}
	for _, bad := range []string{"bad\ninject: true", "space domain.com", "evil;rm -rf /", "-leading.com"} {
		if err := ValidateDomain(bad); err == nil {
			t.Errorf("ValidateDomain(%q) unexpectedly succeeded", bad)
		}
	}
	if err := ValidateMetalLBPool("192.168.50.200-192.168.50.250"); err != nil {
		t.Fatalf("ValidateMetalLBPool(range): %v", err)
	}
	if err := ValidateMetalLBPool("192.168.50.200/28"); err != nil {
		t.Fatalf("ValidateMetalLBPool(cidr): %v", err)
	}
	if err := ValidateMetalLBPool("not-an-ip\nevil"); err == nil {
		t.Errorf("ValidateMetalLBPool should reject invalid range")
	}
}

func TestAutomationJobsReadNotifyToken(t *testing.T) {
	for name, out := range map[string]string{"pr-gate": renderPRGateCronJob(TemplateOptions{}), "watchdog": renderDeployWatchdogCronJob(TemplateOptions{})} {
		if !strings.Contains(out, "BOOTY_NOTIFY_TOKEN") || !strings.Contains(out, "name: booty-notify-token") {
			t.Errorf("%s does not mount the notify token:\n%s", name, out)
		}
	}
}
