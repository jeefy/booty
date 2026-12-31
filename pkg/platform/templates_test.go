package platform

import (
	"encoding/json"
	"fmt"
	"github.com/jeefy/booty/pkg/imagecheck"
	"gopkg.in/yaml.v3"
	"reflect"
	"regexp"
	"slices"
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
	if err := ValidateMetalLBPool("10.0.0.5-10.0.0.3"); err == nil {
		t.Errorf("ValidateMetalLBPool should reject an inverted range")
	}
}

func TestAutomationJobsReadNotifyToken(t *testing.T) {
	for name, out := range map[string]string{"pr-gate": renderPRGateCronJob(TemplateOptions{}), "watchdog": renderDeployWatchdogCronJob(TemplateOptions{})} {
		if !strings.Contains(out, "BOOTY_NOTIFY_TOKEN") || !strings.Contains(out, "name: booty-notify-token") {
			t.Errorf("%s does not mount the notify token:\n%s", name, out)
		}
	}
}

// The in-cluster Renovate bumps Argo CD by rewriting the version in
// argocd/kustomization.yaml. Its regex manager must still find the version
// that ArgoCDInstallVersion renders there.
func TestRenovateTracksArgoCDInstallVersion(t *testing.T) {
	files, err := RenderGitOpsRepo(TemplateOptions{State: DefaultState(ModeSolo, "10.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		CustomManagers []struct {
			CustomType         string   `json:"customType"`
			FileMatch          []string `json:"fileMatch"`
			MatchStrings       []string `json:"matchStrings"`
			DepNameTemplate    string   `json:"depNameTemplate"`
			DatasourceTemplate string   `json:"datasourceTemplate"`
		} `json:"customManagers"`
	}
	if err := json.Unmarshal(files["renovate.json"], &cfg); err != nil {
		t.Fatalf("renovate.json: %v", err)
	}
	const path = "argocd/kustomization.yaml"
	for _, m := range cfg.CustomManagers {
		if m.DepNameTemplate != "argoproj/argo-cd" {
			continue
		}
		if m.CustomType != "regex" || m.DatasourceTemplate != "github-releases" {
			t.Errorf("argo-cd manager is %s/%s, want regex/github-releases", m.CustomType, m.DatasourceTemplate)
		}
		matched := false
		for _, fm := range m.FileMatch {
			re, err := regexp.Compile(fm)
			if err != nil {
				t.Fatalf("fileMatch %q: %v", fm, err)
			}
			matched = matched || re.MatchString(path)
		}
		if !matched {
			t.Errorf("fileMatch %v does not match %s", m.FileMatch, path)
		}
		if len(m.MatchStrings) == 0 {
			t.Fatal("argo-cd manager has no matchStrings")
		}
		re, err := regexp.Compile(m.MatchStrings[0])
		if err != nil {
			t.Fatalf("matchStrings[0] %q: %v", m.MatchStrings[0], err)
		}
		i := re.SubexpIndex("currentValue")
		if i < 0 {
			t.Fatalf("matchStrings[0] %q has no currentValue group", m.MatchStrings[0])
		}
		sm := re.FindSubmatch(files[path])
		if sm == nil {
			t.Fatalf("matchStrings[0] %q finds nothing in %s:\n%s", m.MatchStrings[0], path, files[path])
		}
		if got := string(sm[i]); got != ArgoCDInstallVersion {
			t.Errorf("Renovate reads currentValue %s from %s, want %s", got, path, ArgoCDInstallVersion)
		}
		return
	}
	t.Fatal("renovate.json has no customManagers entry for argoproj/argo-cd")
}

// Booty renders its own image into the in-cluster jobs and the ZFS agent,
// and a bootstrap or config sync moves it. renovate.json must turn
// Renovate's updates off for that image's repository, the agent's
// -zfs-agent tags included, and for Booty's release repository, but not for
// Renovate's own image.
func TestRenovateNeverBumpsBootyImage(t *testing.T) {
	type rule struct {
		Description       string   `json:"description"`
		MatchDatasources  []string `json:"matchDatasources"`
		MatchPackageNames []string `json:"matchPackageNames"`
		MatchFileNames    []string `json:"matchFileNames"`
		MatchUpdateTypes  []string `json:"matchUpdateTypes"`
		Enabled           *bool    `json:"enabled"`
	}
	imageRe := regexp.MustCompile(`(?m)^\s*(?:-\s*)?image:\s*"?([^"\s]+)"?\s*$`)
	for _, tc := range []struct {
		name, image string
		want        []string
	}{
		{"release image", BootyImageRepo + ":v1.2.0", []string{BootyImageRepo}},
		{"floating latest", DefaultBootyContainerImage, []string{BootyImageRepo}},
		{"another repository", "registry.example:5000/mirror/booty:v1.2.0", []string{BootyImageRepo, "registry.example:5000/mirror/booty"}},
		{"pinned by digest", "registry.example/booty@sha256:" + strings.Repeat("a", 64), []string{BootyImageRepo, "registry.example/booty"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := RenderGitOpsRepo(TemplateOptions{State: DefaultState(ModeSolo, "10.0.0.1"), BootyImage: tc.image})
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				PackageRules []rule `json:"packageRules"`
			}
			if err := json.Unmarshal(files["renovate.json"], &cfg); err != nil {
				t.Fatalf("renovate.json: %v", err)
			}
			var off []rule
			for _, r := range cfg.PackageRules {
				if r.Enabled != nil {
					off = append(off, r)
				}
			}
			if len(off) != 1 || *off[0].Enabled {
				t.Fatalf("renovate.json has %d rules that set enabled, want one with enabled: false: %+v", len(off), off)
			}
			r := off[0]
			if !slices.Equal(r.MatchDatasources, []string{"docker"}) || !slices.Equal(r.MatchPackageNames, tc.want) {
				t.Errorf("the disabled rule matches datasources %v, packages %v; want [docker], %v", r.MatchDatasources, r.MatchPackageNames, tc.want)
			}
			if len(r.MatchFileNames) > 0 || len(r.MatchUpdateTypes) > 0 {
				t.Errorf("the disabled rule is limited to files %v, update types %v; want every file and update", r.MatchFileNames, r.MatchUpdateTypes)
			}
			if slices.Contains(r.MatchPackageNames, imagecheck.Repository(RenovateImage)) {
				t.Errorf("the disabled rule matches Renovate's own image %s", RenovateImage)
			}
			agent := ZFSAgentImage(tc.image)
			var sawAgent bool
			for _, f := range []string{"renovate/renovate.yaml", "renovate/pr-gate-cronjob.yaml", "renovate/deploy-watchdog-cronjob.yaml", "zfs/agent.yaml"} {
				var booty int
				for _, m := range imageRe.FindAllStringSubmatch(string(files[f]), -1) {
					img := m[1]
					if img == RenovateImage {
						continue
					}
					booty++
					sawAgent = sawAgent || img == agent
					if !slices.Contains(r.MatchPackageNames, imagecheck.Repository(img)) {
						t.Errorf("%s runs %s, and the disabled rule (%v) lets Renovate bump it", f, img, r.MatchPackageNames)
					}
				}
				if booty == 0 {
					t.Errorf("%s runs no Booty image:\n%s", f, files[f])
				}
			}
			if !sawAgent {
				t.Errorf("no rendered file runs the ZFS agent image %s", agent)
			}
		})
	}
}

// argoAppSpec is the part of a rendered Application that the E2 tests read.
type argoAppSpec struct {
	Spec struct {
		SyncPolicy struct {
			Automated struct {
				Prune    bool `yaml:"prune"`
				SelfHeal bool `yaml:"selfHeal"`
			} `yaml:"automated"`
			SyncOptions []string `yaml:"syncOptions"`
		} `yaml:"syncPolicy"`
		IgnoreDifferences []ignoreDifference `yaml:"ignoreDifferences"`
	} `yaml:"spec"`
}

type ignoreDifference struct {
	Group                 string   `yaml:"group"`
	Kind                  string   `yaml:"kind"`
	Name                  string   `yaml:"name"`
	Namespace             string   `yaml:"namespace"`
	JSONPointers          []string `yaml:"jsonPointers"`
	JQPathExpressions     []string `yaml:"jqPathExpressions"`
	ManagedFieldsManagers []string `yaml:"managedFieldsManagers"`
}

func renderMetalLBFiles(t *testing.T) (map[string][]byte, argoAppSpec) {
	t.Helper()
	st := DefaultState(ModeSolo, "10.0.0.1")
	st.Networking.MetalLBPool = "10.0.0.200-10.0.0.210"
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	var app argoAppSpec
	if err := yaml.Unmarshal(files["argocd-apps/metallb.yaml"], &app); err != nil {
		t.Fatalf("metallb Application invalid YAML: %v", err)
	}
	return files, app
}

// E2: MetalLB's controller replaces the chart's placeholder CA in the bgppeers
// CRD. Argo CD must neither report that field as drift nor apply the
// placeholder again on a later sync.
func TestMetalLBAppIgnoresInjectedCABundle(t *testing.T) {
	_, app := renderMetalLBFiles(t)
	wantOpts := []string{"CreateNamespace=true", "ServerSideApply=true", "RespectIgnoreDifferences=true"}
	if got := app.Spec.SyncPolicy.SyncOptions; !slices.Equal(got, wantOpts) {
		t.Errorf("metallb syncOptions = %v, want %v", got, wantOpts)
	}
	if a := app.Spec.SyncPolicy.Automated; !a.Prune || !a.SelfHeal {
		t.Errorf("metallb automated = %+v, want prune and selfHeal", a)
	}
	want := []ignoreDifference{{
		Group:        "apiextensions.k8s.io",
		Kind:         "CustomResourceDefinition",
		Name:         "bgppeers.metallb.io",
		JSONPointers: []string{"/spec/conversion/webhook/clientConfig/caBundle"},
	}}
	if got := app.Spec.IgnoreDifferences; !reflect.DeepEqual(got, want) {
		t.Errorf("metallb ignoreDifferences = %+v, want %+v", got, want)
	}
}

// TestMetalLBChartCABundlesAreIgnored renders the pinned chart and checks that
// every ignored pointer still exists in it, and that every chart object
// carrying a caBundle is covered by an ignoreDifferences entry.
func TestMetalLBChartCABundlesAreIgnored(t *testing.T) {
	files, app := renderMetalLBFiles(t)
	// Argo CD uses the Application name as the release name, and it renders
	// the chart with --include-crds.
	docs := helmTemplate(t, "metallb", "metallb-system", "metallb", "https://metallb.github.io/metallb", MetalLBChartVersion, string(files["metallb/values.yaml"]), "--include-crds")
	covered := map[string]bool{}
	for _, ig := range app.Spec.IgnoreDifferences {
		obj := findObject(docs, ig.Kind, ig.Name)
		if obj == nil {
			t.Errorf("chart %s renders no %s %s", MetalLBChartVersion, ig.Kind, ig.Name)
			continue
		}
		covered[ig.Kind+"/"+ig.Name] = true
		for _, p := range ig.JSONPointers {
			v, ok := jsonPointerGet(obj, p)
			if s, _ := v.(string); !ok || s == "" {
				t.Errorf("%s %s has no %s in chart %s", ig.Kind, ig.Name, p, MetalLBChartVersion)
			}
		}
	}
	for _, d := range docs {
		md, _ := d["metadata"].(map[string]any)
		key := fmt.Sprintf("%v/%v", d["kind"], md["name"])
		if hasKey(d, "caBundle") && !covered[key] {
			t.Errorf("chart object %s sets a caBundle that the metallb Application does not ignore", key)
		}
	}
}

// jsonPointerGet resolves an RFC 6901 pointer through nested maps only.
func jsonPointerGet(doc any, ptr string) (any, bool) {
	cur := doc
	for _, tok := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[tok]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// hasKey reports whether key occurs at any depth of a decoded YAML document.
func hasKey(v any, key string) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			if k == key || hasKey(c, key) {
				return true
			}
		}
	case []any:
		for _, c := range x {
			if hasKey(c, key) {
				return true
			}
		}
	}
	return false
}
