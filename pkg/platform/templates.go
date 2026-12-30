package platform

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/imagecheck"
)

var (
	repoSegmentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	// imageRefRe accepts registry/path[:tag][@digest] with no whitespace or
	// YAML-significant characters.
	imageRefRe = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?(@sha256:[a-f0-9]{64})?$`)
)

// ValidateRepo checks that repo is "owner/name" with safe path segments.
func ValidateRepo(repo string) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !repoSegmentRe.MatchString(owner) || !repoSegmentRe.MatchString(name) || strings.HasSuffix(name, ".git") {
		return fmt.Errorf("invalid repo %q (expected owner/name using [A-Za-z0-9._-])", repo)
	}
	return nil
}

// ValidateImageRef checks that ref is a plain OCI image reference.
func ValidateImageRef(ref string) error {
	if ref == "" || len(ref) > 512 || !imageRefRe.MatchString(ref) {
		return fmt.Errorf("invalid container image reference %q", ref)
	}
	return nil
}

// ValidateHTTPURL checks that u is an absolute http(s) URL without whitespace.
func ValidateHTTPURL(u string) error {
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || strings.ContainsAny(u, " \t\r\n\"'") {
		return fmt.Errorf("invalid http(s) URL %q", u)
	}
	return nil
}

// Pinned platform Helm chart versions and images seeded into homelab/homelab.
const (
	EnvoyGatewayChartVersion    = "v1.3.2"
	CertManagerChartVersion     = "v1.17.1"
	MetalLBChartVersion         = "0.14.9"
	KubePromStackChartVersion   = "70.4.2"
	CloudNativePGChartVersion   = "0.23.2"
	RenovateImage               = "renovate/renovate:39.264.0"
	DefaultBootyContainerImage  = BootyImageRepo + ":latest"
	DefaultGiteaInternalURL     = "http://gitea-http.gitea.svc.cluster.local:3000"
	DefaultGiteaRepo            = "homelab/homelab"
	DefaultPrometheusServiceURL = "http://monitoring-kube-prometheus-prometheus.monitoring.svc.cluster.local:9090"
)

// TemplateOptions parametrizes the seeded homelab/homelab GitOps repository.
type TemplateOptions struct {
	State          State
	GiteaInternal  string // e.g. http://gitea-http.gitea.svc.cluster.local:3000
	Repo           string // e.g. homelab/homelab
	BootyURL       string // e.g. http://192.168.50.10:8080
	BootyImage     string // image running `booty pr-gate` and `booty deploy-watchdog`
	StatefulApps   []string
	ManualOnlyApps []string
}

// BaseDomain resolves the effective base domain for service HTTPRoutes:
// custom domain if ExposureCustom + Domain set; else the nip.io domain
// recorded once the platform was bootstrapped (Networking.SimpleDomain);
// else "<ingress VIP>.nip.io" for an IPv4 VIP, which resolves to the gateway
// (B8); else "<endpoint>.nip.io" (nip.io has no IPv6 names).
func (st State) BaseDomain() string {
	if !usesNipDomain(st) {
		return strings.TrimSpace(st.Networking.Domain)
	}
	if d := strings.TrimSpace(st.Networking.SimpleDomain); d != "" {
		return d
	}
	if vip, _, ok := splitIngressPool(st.Networking.MetalLBPool); ok && vip.Is4() {
		// nip.io has no IPv6 names.
		return vip.String() + ".nip.io"
	}
	return endpointNipDomain(st.ControlPlaneEndpoint)
}

// ServiceHost returns "<sublabel>.<BaseDomain>".
func (st State) ServiceHost(sub string) string {
	return strings.Trim(sub, ".") + "." + st.BaseDomain()
}

// RenderGitOpsRepo renders the complete initial file map for homelab/homelab.
func RenderGitOpsRepo(opts TemplateOptions) (map[string][]byte, error) {
	if opts.GiteaInternal == "" {
		opts.GiteaInternal = DefaultGiteaInternalURL
	}
	if opts.Repo == "" {
		opts.Repo = DefaultGiteaRepo
	}
	if opts.BootyImage == "" {
		opts.BootyImage = DefaultBootyImage()
	}
	if opts.BootyURL == "" {
		ep := nonEmptyOr(opts.State.ControlPlaneEndpoint, "127.0.0.1")
		opts.BootyURL = fmt.Sprintf("http://%s:8080", ep)
	}
	if err := ValidateRepo(opts.Repo); err != nil {
		return nil, err
	}
	if err := ValidateImageRef(opts.BootyImage); err != nil {
		return nil, fmt.Errorf("booty image (--booty-image, else $%s, else the release image): %w", config.BootyImageEnv, err)
	}
	if err := ValidateHTTPURL(opts.BootyURL); err != nil {
		return nil, fmt.Errorf("booty URL: %w", err)
	}
	if err := ValidateHTTPURL(opts.GiteaInternal); err != nil {
		return nil, fmt.Errorf("gitea internal URL: %w", err)
	}
	repoURL := strings.TrimRight(opts.GiteaInternal, "/") + "/" + opts.Repo + ".git"

	renovateJSON, err := RenderRenovateJSON(opts.BootyImage, opts.StatefulApps, opts.ManualOnlyApps)
	if err != nil {
		return nil, err
	}

	files := map[string][]byte{
		"renovate.json":              renovateJSON,
		"argocd-apps/bootstrap.yaml": []byte(renderArgoBootstrapApp(repoURL)),
		// Argo CD and Gitea are rendered from the very manifests Booty applies
		// on Day-0, so Argo CD adopts the running objects instead of
		// colliding with a Helm release (immutable selectors, Service type).
		"argocd-apps/argocd.yaml":               []byte(renderDirectoryApp("argocd", "argocd", repoURL, "argocd")),
		"argocd-apps/gitea.yaml":                []byte(renderDirectoryApp("gitea", "gitea", repoURL, "gitea")),
		"argocd-apps/envoy-gateway.yaml":        []byte(renderEnvoyGatewayApp(repoURL)),
		"argocd-apps/cert-manager.yaml":         []byte(renderMultiSourceWithDirApp("cert-manager", "cert-manager", "https://charts.jetstack.io", "cert-manager", CertManagerChartVersion, repoURL, "cert-manager/values.yaml", "cert-manager", "clusterissuers.yaml", false)),
		"argocd-apps/renovate.yaml":             []byte(renderDirectoryApp("renovate", "renovate", repoURL, "renovate")),
		"argocd/kustomization.yaml":             []byte(renderArgoCDKustomization(opts.State)),
		"gitea/gitea.yaml":                      RenderGiteaManifest(opts.State),
		"envoy-gateway/values.yaml":             []byte(renderEnvoyGatewayValues(opts.State)),
		"envoy-gateway/gateway.yaml":            []byte(renderGatewayManifest(opts.State)),
		"envoy-gateway/routes/argocd.yaml":      []byte(RenderHTTPRoute("argocd", "argocd", "argocd-server", 80, opts.State.ServiceHost("argocd"))),
		"envoy-gateway/routes/gitea.yaml":       []byte(RenderHTTPRoute("gitea", "gitea", "gitea-http", 3000, opts.State.ServiceHost("gitea"))),
		"cert-manager/values.yaml":              []byte("crds:\n  enabled: true\n"),
		"cert-manager/clusterissuers.yaml":      []byte(renderClusterIssuers(opts.State)),
		"renovate/renovate.yaml":                []byte(renderRenovateCronJob(opts)),
		"renovate/pr-gate-cronjob.yaml":         []byte(renderPRGateCronJob(opts)),
		"renovate/deploy-watchdog-cronjob.yaml": []byte(renderDeployWatchdogCronJob(opts)),
	}

	if opts.State.Networking.MetalLBPool != "" {
		files["argocd-apps/metallb.yaml"] = []byte(renderMetalLBApp(repoURL))
		files["metallb/values.yaml"] = []byte("speaker:\n  tolerateMaster: true\n")
		files["metallb/crs/pool.yaml"] = []byte(renderMetalLBPool(opts.State.Networking.MetalLBPool))
	}

	if opts.State.Monitoring == MonitoringPrometheus {
		files["argocd/servicemonitors.yaml"] = []byte(renderArgoCDServiceMonitors())
	}

	if opts.State.GiteaDB == GiteaDBPostgres {
		files["argocd-apps/cloudnative-pg.yaml"] = []byte(renderMultiSourceApp("cloudnative-pg", "cnpg-system", "https://cloudnative-pg.github.io/charts", "cloudnative-pg", CloudNativePGChartVersion, repoURL, "cloudnative-pg/values.yaml"))
		files["cloudnative-pg/values.yaml"] = []byte("monitoring:\n  podMonitorEnabled: false\n")
		files["gitea/db-cluster.yaml"] = []byte(renderGiteaCNPGCluster(opts.State))
	}

	if opts.State.Monitoring == MonitoringPrometheus {
		for k, v := range RenderMonitoringFiles(repoURL, opts.State) {
			files[k] = v
		}
	}

	for k, v := range RenderZFSFiles(repoURL, opts.BootyImage, opts.State) {
		files[k] = v
	}

	for k, v := range RenderAddonFiles(repoURL, opts.State) {
		files[k] = v
	}

	return files, nil
}

// RenderMonitoringFiles renders the Argo CD Application, de-noised values.yaml,
// and default homelab PrometheusRule packs for kube-prometheus-stack.
func RenderMonitoringFiles(repoURL string, st State) map[string][]byte {
	return map[string][]byte{
		"argocd-apps/monitoring.yaml":        withCascadeDelete(renderMultiSourceWithDirApp("monitoring", "monitoring", "https://prometheus-community.github.io/helm-charts", "kube-prometheus-stack", KubePromStackChartVersion, repoURL, "monitoring/values.yaml", "monitoring", "{rules/*.yaml,alertmanager-config.yaml}", true)),
		"monitoring/values.yaml":             []byte(renderPrometheusValues(st)),
		"envoy-gateway/routes/grafana.yaml":  []byte(RenderHTTPRoute("grafana", "monitoring", "monitoring-grafana", 80, st.ServiceHost("grafana"))),
		"monitoring/rules/core-cluster.yaml": []byte(renderCoreClusterRules()),
		"monitoring/rules/gitops.yaml":       []byte(renderGitOpsRules()),
		"monitoring/rules/workloads.yaml":    []byte(renderWorkloadsRules()),
	}
}

// RenderRulePackManifest returns the PrometheusRule YAML for one built-in rule pack ID.
func RenderRulePackManifest(id string) (path string, content []byte, ok bool) {
	switch id {
	case "core-cluster":
		return "monitoring/rules/core-cluster.yaml", []byte(renderCoreClusterRules()), true
	case "gitops":
		return "monitoring/rules/gitops.yaml", []byte(renderGitOpsRules()), true
	case "workloads":
		return "monitoring/rules/workloads.yaml", []byte(renderWorkloadsRules()), true
	default:
		return "", nil, false
	}
}

// RenderHTTPRoute renders an Envoy Gateway HTTPRoute exposing a Kubernetes
// Service on hostname.
func RenderHTTPRoute(name, namespace, serviceName string, port int, hostname string) string {
	return fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: %s
  namespace: %s
spec:
  parentRefs:
    - name: homelab-gateway
      namespace: envoy-gateway-system
  hostnames:
    - %q
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /
      backendRefs:
        - name: %s
          port: %d
`, name, namespace, hostname, serviceName, port)
}

// RenderRenovateJSON builds a clean homelab renovate.json with 3-day soak,
// non-Docker-Hub soak gate (pr-gate/soak), major hold rules, no-auto-revert
// labels matching Booty's stateful/infra apps, and no updates for Booty's
// own image: bootyImage's repository and BootyImageRepo (bootyImageRepos).
func RenderRenovateJSON(bootyImage string, extraStateful, manualOnly []string) ([]byte, error) {
	noAutoRevert := []string{
		"gitea/**", "argocd-apps/gitea.yaml",
		"argocd/**", "argocd-apps/argocd.yaml",
		"argocd-apps/cilium.yaml",
		"argocd-apps/metallb.yaml", "metallb/**",
		"argocd-apps/monitoring.yaml", "monitoring/**",
		"renovate/**", "argocd-apps/renovate.yaml",
		"argocd-apps/cert-manager.yaml", "cert-manager/**",
		"argocd-apps/cloudnative-pg.yaml",
		"argocd-apps/velero.yaml", "velero/**",
		"argocd-apps/adguard.yaml", "adguard/**",
		"argocd-apps/coredns.yaml", "coredns/**",
		"argocd-apps/democratic-csi-dataset.yaml", "argocd-apps/democratic-csi-zvol.yaml", "storage/**",
		"argocd-apps/snapshot-controller.yaml", "snapshot-controller/**",
		"argocd-apps/flightctl.yaml", "flightctl/**",
		"argocd-apps/fleet-telemetry.yaml", "fleet-telemetry/**",
		"argocd-apps/trivy.yaml", "trivy/**",
	}
	for _, app := range extraStateful {
		app = strings.TrimSpace(app)
		if app == "" {
			continue
		}
		noAutoRevert = append(noAutoRevert, app+"/**", "argocd-apps/"+app+".yaml")
	}

	rules := []map[string]any{
		{
			"description":      "Automerge minor/patch/digest updates once 3 days old during weekday window.",
			"matchUpdateTypes": []string{"minor", "patch", "digest", "pin", "pinDigest"},
			"automerge":        true,
		},
		{
			"description":       "3-day branch soak for registries without release timestamps (timed by `booty pr-gate --soak-only`).",
			"matchDatasources":  []string{"docker"},
			"matchPackageNames": []string{"/^[^/]*[.:][^/]*\\//", "!/^docker\\.io\\//"},
			"matchUpdateTypes":  []string{"major", "minor", "patch"},
			"rebaseWhen":        "conflicted",
			"prBodyNotes": []string{
				"No release timestamp on this registry: the 3-day soak runs from this branch's last commit, and the `pr-gate/soak` status turns green when it is over.",
			},
		},
		{
			"description":       "linuxserver.io tag ordering.",
			"matchDatasources":  []string{"docker"},
			"matchPackageNames": []string{"/^(lscr\\.io/)?linuxserver\\//"},
			"versioning":        `regex:^v?(?<major>\d+)\.(?<minor>\d+)(?:\.(?<patch>\d+))?(?:\.(?<build>\d+))?(?:_v[\d.]+)?(?:-[0-9a-f]{7,})?-ls(?<revision>\d+)$`,
		},
		{
			"description":       "Core infrastructure charts stay hands-on.",
			"matchDatasources":  []string{"helm", "github-releases"},
			"matchPackageNames": []string{"argoproj/argo-cd", "cilium", "metallb", "cloudnative-pg"},
			"addLabels":         []string{"needs-plan"},
			"prPriority":        -10,
			"automerge":         false,
		},
		{
			"description":      "Majors: PR + label only, never automerged.",
			"matchDatasources": []string{"docker", "helm"},
			"matchUpdateTypes": []string{"major"},
			"addLabels":        []string{"major"},
			"automerge":        false,
		},
		{
			"description":    "Stateful and core infra apps excluded from deploy-watchdog auto-revert.",
			"matchFileNames": noAutoRevert,
			"addLabels":      []string{"no-auto-revert"},
		},
	}

	if len(manualOnly) > 0 {
		var files []string
		for _, app := range manualOnly {
			if a := strings.TrimSpace(app); a != "" {
				files = append(files, a+"/**", "argocd-apps/"+a+".yaml")
			}
		}
		if len(files) > 0 {
			rules = append(rules, map[string]any{
				"description":    "Apps configured for manual-PR updates in Booty.",
				"matchFileNames": files,
				"automerge":      false,
			})
		}
	}
	// Booty renders its own image into the in-cluster jobs and, with
	// ZFSAgentSuffix, the ZFS agent; a bootstrap or config sync sets it. A
	// Renovate bump would run them ahead of the server, and the GitOps sync
	// would skip the bumped files until Booty renders the same content.
	// Last, so that no later rule turns the updates back on.
	rules = append(rules, map[string]any{
		"description":       "Booty's own image, -zfs-agent tags included: Booty's bootstrap and config sync set it, Renovate never bumps it.",
		"matchDatasources":  []string{"docker"},
		"matchPackageNames": bootyImageRepos(bootyImage),
		"enabled":           false,
	})

	doc := map[string]any{
		"$schema":                  "https://docs.renovatebot.com/renovate-schema.json",
		"extends":                  []string{"config:recommended"},
		"dependencyDashboard":      true,
		"dependencyDashboardTitle": "Renovate: dependency dashboard",
		"prHourlyLimit":            0,
		"prConcurrentLimit":        30,
		"branchPrefix":             "renovate/",
		"labels":                   []string{"renovate"},
		"enabledManagers":          []string{"kubernetes", "argocd", "helm-values", "dockerfile", "github-actions", "regex"},
		"customManagers": []map[string]any{{
			"customType":         "regex",
			"description":        "Argo CD install manifest version (argocd/kustomization.yaml).",
			"fileMatch":          []string{`^argocd/kustomization\.yaml$`},
			"matchStrings":       []string{`argoproj/argo-cd/(?<currentValue>v[^/]+)/manifests/install\.yaml`},
			"depNameTemplate":    "argoproj/argo-cd",
			"datasourceTemplate": "github-releases",
		}},
		"kubernetes":        map[string]any{"fileMatch": []string{`\.ya?ml$`}},
		"argocd":            map[string]any{"fileMatch": []string{`^argocd-apps/.+\.ya?ml$`}},
		"helm-values":       map[string]any{"fileMatch": []string{`^[^/]+/values[^/]*\.ya?ml$`}},
		"packageRules":      rules,
		"minimumReleaseAge": "3 days",
		"automerge":         false,
		"automergeType":     "pr",
		"automergeStrategy": "squash",
		"platformAutomerge": false,
		// Statuses gate automerge: pr-gate/hold (every PR) and pr-gate/soak.
		"ignoreTests":       false,
		"automergeSchedule": []string{"after 7am and before 3pm every weekday"},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// bootyImageRepos returns BootyImageRepo and, when it differs, the
// repository of image, the Booty image a render runs (--booty-image or
// $BOOTY_IMAGE). The ZFS agent's tags are in the same repository.
func bootyImageRepos(image string) []string {
	repos := []string{BootyImageRepo}
	if r := imagecheck.Repository(strings.TrimSpace(image)); r != "" && r != BootyImageRepo {
		repos = append(repos, r)
	}
	return repos
}

func renderArgoBootstrapApp(repoURL string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: homelab-apps
  namespace: argocd
spec:
  project: default
  source:
    repoURL: %s
    targetRevision: main
    path: argocd-apps
    directory:
      exclude: bootstrap.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: argocd
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - ServerSideApply=true
`, repoURL)
}

func renderMultiSourceApp(name, namespace, chartRepo, chartName, targetRevision, gitRepo, valuesPath string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %s
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: %s
      chart: %s
      targetRevision: %s
      helm:
        valueFiles:
          - $values/%s
    - repoURL: %s
      targetRevision: main
      ref: values
  destination:
    server: https://kubernetes.default.svc
    namespace: %s
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, name, chartRepo, chartName, targetRevision, valuesPath, gitRepo, namespace)
}

func renderMultiSourceWithDirApp(name, namespace, chartRepo, chartName, targetRevision, gitRepo, valuesPath, dirPath, includeGlob string, recurse bool) string {
	var dirBlock strings.Builder
	if recurse || includeGlob != "" {
		dirBlock.WriteString("      directory:\n")
		if recurse {
			dirBlock.WriteString("        recurse: true\n")
		}
		if includeGlob != "" {
			fmt.Fprintf(&dirBlock, "        include: '%s'\n", includeGlob)
		}
	}
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %s
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: %s
      chart: %s
      targetRevision: %s
      helm:
        valueFiles:
          - $values/%s
    - repoURL: %s
      targetRevision: main
      ref: values
    - repoURL: %s
      targetRevision: main
      path: %s
%s  destination:
    server: https://kubernetes.default.svc
    namespace: %s
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, name, chartRepo, chartName, targetRevision, valuesPath, gitRepo, gitRepo, dirPath, dirBlock.String(), namespace)
}

// renderMetalLBApp renders the metallb Application. The chart ships a
// placeholder CA in the bgppeers CRD's conversion webhook, and MetalLB's
// controller (field manager "MetalLB") replaces it with its own CA at
// runtime. ignoreDifferences keeps that field out of the diff, so self-heal
// stops writing the placeholder back; RespectIgnoreDifferences makes every
// later sync apply the live CA instead. Only the CRD's first create applies
// the placeholder, which MetalLB then replaces.
func renderMetalLBApp(repoURL string) string {
	app := renderMultiSourceWithDirApp("metallb", "metallb-system", "https://metallb.github.io/metallb", "metallb", MetalLBChartVersion, repoURL, "metallb/values.yaml", "metallb/crs", "", false)
	app = strings.Replace(app, "      - ServerSideApply=true\n",
		"      - ServerSideApply=true\n      - RespectIgnoreDifferences=true\n"+metalLBSyncRetry, 1)
	return app + `  ignoreDifferences:
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
      name: bgppeers.metallb.io
      jsonPointers:
        - /spec/conversion/webhook/clientConfig/caBundle
`
}

// metalLBSyncRetry makes Argo CD retry a metallb sync that MetalLB's webhook
// refused. The webhook refuses a pool that overlaps another, and on an
// install from before the VIP had a pool of its own (D-B7) homelab-ingress
// can be applied while homelab-pool still holds the VIP; the retry applies it
// once homelab-pool has shrunk.
const metalLBSyncRetry = `    retry:
      limit: 5
      backoff:
        duration: 5s
        factor: 2
        maxDuration: 3m
`

func renderGiteaCNPGCluster(st State) string {
	instances := 1
	if st.Mode == ModeFleet {
		instances = 2
	}
	return fmt.Sprintf(`apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: gitea-db
  namespace: gitea
spec:
  instances: %d
  bootstrap:
    initdb:
      database: gitea
      owner: gitea
  storage:
    size: 10Gi
`, instances)
}

func renderEnvoyGatewayApp(repoURL string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: envoy-gateway
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: docker.io/envoyproxy
      chart: gateway-helm
      targetRevision: %s
      helm:
        valueFiles:
          - $values/envoy-gateway/values.yaml
    - repoURL: %s
      targetRevision: main
      ref: values
    - repoURL: %s
      targetRevision: main
      path: envoy-gateway
      directory:
        recurse: true
        include: '{gateway.yaml,routes/*.yaml}'
  destination:
    server: https://kubernetes.default.svc
    namespace: envoy-gateway-system
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, EnvoyGatewayChartVersion, repoURL, repoURL)
}

func renderDirectoryApp(name, namespace, repoURL, dir string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %s
  namespace: argocd
spec:
  project: default
  source:
    repoURL: %s
    targetRevision: main
    path: %s
  destination:
    server: https://kubernetes.default.svc
    namespace: %s
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, name, repoURL, dir, namespace)
}

func renderEnvoyGatewayValues(st State) string {
	if st.Networking.MetalLBPool != "" {
		return "deployment:\n  replicas: 1\n"
	}
	return `deployment:
  replicas: 1
`
}

func renderGatewayManifest(st State) string {
	// Always a LoadBalancer: bootstrap requires a MetalLB pool (K10).
	serviceType := "LoadBalancer"
	// Ask MetalLB for the ingress VIP by name: DNS points every host at it
	// (B7).
	pin := ""
	if vip, _, ok := splitIngressPool(st.Networking.MetalLBPool); ok {
		pin = fmt.Sprintf("\n        annotations:\n          metallb.universe.tf/loadBalancerIPs: %q", vip.String())
	}
	return fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: eg
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata:
  name: homelab-proxy
  namespace: envoy-gateway-system
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyService:
        type: %s%s
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: homelab-gateway
  namespace: envoy-gateway-system
spec:
  gatewayClassName: eg
  infrastructure:
    parametersRef:
      group: gateway.envoyproxy.io
      kind: EnvoyProxy
      name: homelab-proxy
  listeners:
    - name: http
      protocol: HTTP
      port: 80
      allowedRoutes:
        namespaces:
          from: All
    - name: https
      protocol: HTTPS
      port: 443
      allowedRoutes:
        namespaces:
          from: All
      tls:
        mode: Terminate
        certificateRefs:
          - kind: Secret
            name: homelab-wildcard-tls
`, serviceType, pin) + fleetListener(st)
}

func fleetListener(st State) string {
	a := st.Addons
	if !a.Initialized || !a.Fleet.Enabled {
		return ""
	}
	return renderFleetGatewayListener(st)
}

func renderClusterIssuers(st State) string {
	return fmt.Sprintf(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: booty-selfsigned-issuer
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: booty-local-ca
  namespace: cert-manager
spec:
  isCA: true
  commonName: booty-homelab-ca
  secretName: booty-local-ca-secret
  issuerRef:
    name: booty-selfsigned-issuer
    kind: ClusterIssuer
---
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: booty-local-ca
spec:
  ca:
    secretName: booty-local-ca-secret
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: homelab-wildcard-tls
  namespace: envoy-gateway-system
spec:
  secretName: homelab-wildcard-tls
  issuerRef:
    name: booty-local-ca
    kind: ClusterIssuer
  dnsNames:
    - "*.%s"
    - "%s"
`, st.BaseDomain(), st.BaseDomain())
}

// renderMetalLBPool reserves the ingress VIP in homelab-ingress, which only
// a Service that names the address (Envoy) can draw from, and leaves the rest
// of the pool to homelab-pool (D-B7). MetalLB refuses a pool that overlaps
// another, and on an older install homelab-pool still holds the VIP.
// homelab-pool comes first only for an applier that applies the documents in
// order, such as kubectl. Argo CD applies the two pools together, in the
// same wave, ordered by kind and then name, so homelab-ingress goes first.
// What gets an older install through there is the metallb Application's
// retry of the refused sync (metalLBSyncRetry).
func renderMetalLBPool(poolRange string) string {
	vip, rest, ok := splitIngressPool(poolRange)
	if !ok {
		return renderMetalLBSinglePool(poolRange)
	}
	var b strings.Builder
	pools := "    - homelab-ingress\n"
	if len(rest) > 0 {
		b.WriteString(`apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: homelab-pool
  namespace: metallb-system
spec:
  addresses:
`)
		for _, r := range rest {
			fmt.Fprintf(&b, "    - %s\n", r)
		}
		b.WriteString("---\n")
		pools += "    - homelab-pool\n"
	}
	fmt.Fprintf(&b, `apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: homelab-ingress
  namespace: metallb-system
spec:
  addresses:
    - %s
  autoAssign: false
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: homelab-l2
  namespace: metallb-system
spec:
  ipAddressPools:
%s`, addressEntry(vip, vip), pools)
	return b.String()
}

// renderMetalLBSinglePool is the pool as written, for a pool
// splitIngressPool cannot split.
func renderMetalLBSinglePool(poolRange string) string {
	return fmt.Sprintf(`apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: homelab-pool
  namespace: metallb-system
spec:
  addresses:
    - %s
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: homelab-l2
  namespace: metallb-system
spec:
  ipAddressPools:
    - homelab-pool
`, poolRange)
}

func renderRenovateCronJob(opts TemplateOptions) string {
	return fmt.Sprintf(`apiVersion: batch/v1
kind: CronJob
metadata:
  name: renovate
  namespace: renovate
spec:
  schedule: "0 6 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: OnFailure
          initContainers:
            - name: pr-gate-soak
              image: %s
              args: ["pr-gate", "--soak-only"]
              env:
                - name: GITEA_URL
                  value: %q
                - name: GITEA_REPO
                  value: %q
                - name: GITEA_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: renovate-token
                      key: token
          containers:
            - name: renovate
              image: %s
              env:
                - name: RENOVATE_PLATFORM
                  value: gitea
                - name: RENOVATE_ENDPOINT
                  value: %q
                - name: RENOVATE_REPOSITORIES
                  value: %q
                - name: RENOVATE_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: renovate-token
                      key: token
                - name: RENOVATE_GIT_AUTHOR
                  value: "Renovate Bot <renovate@homelab.local>"
`, opts.BootyImage, opts.GiteaInternal, opts.Repo, RenovateImage, opts.GiteaInternal+"/api/v1", opts.Repo)
}

func renderPRGateCronJob(opts TemplateOptions) string {
	return fmt.Sprintf(`apiVersion: batch/v1
kind: CronJob
metadata:
  name: renovate-pr-gate
  namespace: renovate
spec:
  schedule: "15 7 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: OnFailure
          containers:
            - name: pr-gate
              image: %s
              args: ["pr-gate"]
              env:
                - name: GITEA_URL
                  value: %q
                - name: GITEA_REPO
                  value: %q
                - name: BOOTY_NOTIFY_URL
                  value: %q
                - name: BOOTY_NOTIFY_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: booty-notify-token
                      key: token
                      optional: true
                - name: GITEA_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: renovate-token
                      key: token
`, opts.BootyImage, opts.GiteaInternal, opts.Repo, strings.TrimRight(opts.BootyURL, "/")+"/alerts/notify")
}

func renderDeployWatchdogCronJob(opts TemplateOptions) string {
	promURL := ""
	if opts.State.Monitoring == MonitoringPrometheus {
		promURL = DefaultPrometheusServiceURL
	}
	return fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: deploy-watchdog
  namespace: renovate
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: deploy-watchdog-app-reader
  namespace: argocd
rules:
  - apiGroups: ["argoproj.io"]
    resources: ["applications"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: deploy-watchdog-app-reader
  namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: deploy-watchdog-app-reader
subjects:
  - kind: ServiceAccount
    name: deploy-watchdog
    namespace: renovate
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: deploy-watchdog
  namespace: renovate
spec:
  schedule: "*/10 * * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          serviceAccountName: deploy-watchdog
          restartPolicy: OnFailure
          containers:
            - name: deploy-watchdog
              image: %s
              args: ["deploy-watchdog"]
              env:
                - name: GITEA_URL
                  value: %q
                - name: GITEA_REPO
                  value: %q
                - name: BOOTY_URL
                  value: %q
                - name: BOOTY_NOTIFY_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: booty-notify-token
                      key: token
                      optional: true
                - name: PROMETHEUS_URL
                  value: %q
                - name: ARGOCD_NAMESPACE
                  value: argocd
                - name: GITEA_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: renovate-token
                      key: token
`, opts.BootyImage, opts.GiteaInternal, opts.Repo, strings.TrimRight(opts.BootyURL, "/"), promURL)
}

func renderPrometheusValues(st State) string {
	values := fmt.Sprintf(`defaultRules:
  disabled:
    NodeMemoryMajorPagesFaults: true
    CPUThrottlingHigh: true
    KubeNodeEviction: true
    KubeJobFailed: true
    KubeVersionMismatch: true
alertmanager:
  alertmanagerSpec:
    alertmanagerConfigMatcherStrategy:
      type: None
    alertmanagerConfigSelector:
      matchLabels:
        booty.homelab/managed: "true"
  config:
    global:
      resolve_timeout: 5m
    inhibit_rules:
      - equal: [namespace, alertname]
        source_matchers: [severity = critical]
        target_matchers: [severity =~ "warning|info"]
      - equal: [namespace, alertname]
        source_matchers: [severity = warning]
        target_matchers: [severity = info]
      - source_matchers:
          - alertname =~ "KubeNodeNotReady|KubeNodeUnreachable"
        target_matchers:
          - alertname =~ "KubeDaemonSetRolloutStuck|KubeDaemonSetMisScheduled|KubeDaemonSetNotScheduled|KubePodNotReady|KubeDeploymentReplicasMismatch|KubeStatefulSetReplicasMismatch|TargetDown|KubeletDown"
    route:
      group_by: [alertname, severity, namespace]
      group_wait: 2m
      group_interval: 30m
      repeat_interval: 12h
      receiver: "null"
      routes:
        - matchers: [alertname =~ "InfoInhibitor|Watchdog"]
          receiver: "null"
    receivers:
      - name: "null"
prometheus:
  prometheusSpec:
    # Select rules/monitors from every release, not just ones labelled
    # release=monitoring: Booty's PrometheusRules and the Argo CD
    # ServiceMonitors carry no such label.
    ruleSelectorNilUsesHelmValues: false
    serviceMonitorSelectorNilUsesHelmValues: false
    podMonitorSelectorNilUsesHelmValues: false
    probeSelectorNilUsesHelmValues: false
    retention: 15d
    storageSpec:
      volumeClaimTemplate:
        spec:
          accessModes: ["ReadWriteOnce"]
          resources:
            requests:
              storage: 20Gi
grafana:
  grafana.ini:
    server:
      root_url: https://%s/
`, st.ServiceHost("grafana"))
	if st.onK0s() {
		// k0s runs the scheduler, the controller-manager and etcd as host
		// processes that `k0s controller` supervises, not as pods, so the
		// chart's Services select nothing, their ServiceMonitors find
		// nothing, and KubeSchedulerDown and KubeControllerManagerDown
		// fire forever.
		values += `kubeScheduler:
  enabled: false
kubeControllerManager:
  enabled: false
kubeEtcd:
  enabled: false
`
	}
	return values
}

func renderCoreClusterRules() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: booty-core-cluster
  namespace: monitoring
  labels:
    booty.homelab/rule-pack: core-cluster
spec:
  groups:
    - name: booty.core-cluster
      rules:
        - alert: KubeNodeEviction
          expr: sum by (node, namespace, pod) (increase(kube_pod_status_reason{reason="Evicted"}[15m])) > 0
          for: 2m
          labels:
            severity: warning
          annotations:
            summary: "Pod evicted on node {{ $labels.node }}"
        - alert: KubeVersionMismatch
          expr: count(count by (git_version) (label_replace(kubernetes_build_info{job!~"kube-dns|coredns"}, "git_version", "$1", "git_version", "(v[0-9]*.[0-9]*).*"))) > 1
          for: 7d
          labels:
            severity: warning
          annotations:
            summary: "Kubernetes minor version skew persisted > 7d"
`
}

func renderGitOpsRules() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: booty-gitops
  namespace: monitoring
  labels:
    booty.homelab/rule-pack: gitops
spec:
  groups:
    - name: booty.gitops
      rules:
        - alert: ArgoAppDegraded
          expr: argocd_app_info{health_status=~"Degraded|Missing"} == 1
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Argo CD app {{ $labels.name }} is {{ $labels.health_status }}"
        - alert: ArgoAppOutOfSync
          expr: argocd_app_info{sync_status="OutOfSync"} == 1
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "Argo CD app {{ $labels.name }} has been OutOfSync > 30m"
        - alert: CronJobFailedNoRecovery
          # The second arm is a CronJob that has run but never succeeded:
          # it has no last_successful_time series for the first to compare.
          # It has no kube_cronjob_status_active guard: a failing Job stays
          # active through its retries, past the next schedule, so the
          # guard would hide it. Nor does it repeat the first arm's 300s
          # guard: on a CronJob scheduled every 10 minutes that guard holds
          # for only half of each interval, so the rule's for: 15m would
          # never be met.
          expr: (kube_cronjob_status_last_schedule_time > kube_cronjob_status_last_successful_time and (time() - kube_cronjob_status_last_schedule_time) > 300) or (kube_cronjob_status_last_schedule_time unless on(namespace, cronjob) kube_cronjob_status_last_successful_time)
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "CronJob {{ $labels.namespace }}/{{ $labels.cronjob }} failed without recovery"
`
}

func renderWorkloadsRules() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: booty-workloads
  namespace: monitoring
  labels:
    booty.homelab/rule-pack: workloads
spec:
  groups:
    - name: booty.workloads
      rules:
        - alert: PodCrashLooping
          expr: increase(kube_pod_container_status_restarts_total[15m]) > 3
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "Pod {{ $labels.namespace }}/{{ $labels.pod }} is crash-looping"
        - alert: PodOOMKilled
          expr: kube_pod_container_status_last_terminated_reason{reason="OOMKilled"} == 1
          for: 5m
          labels:
            severity: warning
          annotations:
            summary: "Pod {{ $labels.namespace }}/{{ $labels.pod }} was OOMKilled"
`
}

// cascadeFinalizer makes Argo CD delete an Application's workloads when the
// Application itself is removed (addon disabled, monitoring switched off).
const cascadeFinalizer = "resources-finalizer.argocd.argoproj.io"

// withCascadeDelete adds cascadeFinalizer to a rendered Application. Only
// optional, non-foundational apps use it: core apps (root, argocd, gitea,
// cloudnative-pg, coredns) must never cascade-delete their resources.
func withCascadeDelete(app string) []byte {
	const anchor = "\n  namespace: argocd\n"
	if strings.Contains(app, cascadeFinalizer) || !strings.Contains(app, anchor) {
		return []byte(app)
	}
	return []byte(strings.Replace(app, anchor, anchor+"  finalizers:\n    - "+cascadeFinalizer+"\n", 1))
}
