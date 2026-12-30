package platform

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k0s"
)

// Pinned addon chart versions and container images matching homelab defaults.
const (
	VeleroChartVersion      = "12.2.5"
	VeleroAWSPluginImage    = "velero/velero-plugin-for-aws:v1.11.1"
	VeleroGCPPluginImage    = "velero/velero-plugin-for-gcp:v1.14.4"
	VeleroAzurePluginImage  = "velero/velero-plugin-for-microsoft-azure:v1.11.1"
	KuredImage              = "ghcr.io/kubereboot/kured:1.23.0"
	DeschedulerChartVersion = "0.37.0"
	SpegelChartVersion      = "0.7.4"
	AdGuardImage            = "adguard/adguardhome:v0.107.60"
	AdGuardSyncImage        = "ghcr.io/bakito/adguardhome-sync:v0.7.7"
)

// RenderAddonFiles renders GitOps manifests for all enabled platform addons.
func RenderAddonFiles(repoURL string, st State) map[string][]byte {
	files := map[string][]byte{}
	addons := st.Addons
	if !addons.Initialized {
		addons = DefaultAddonsConfig(st.Mode)
	}

	if addons.Backups.Enabled {
		files["argocd-apps/velero.yaml"] = []byte(renderVeleroApp(repoURL))
		files["velero/values.yaml"] = []byte(renderVeleroValues(st, addons.Backups))
		files["velero/schedules/schedules.yaml"] = []byte(renderVeleroSchedules(addons.Backups))
	}

	if addons.Kured.Enabled {
		files["argocd-apps/kured.yaml"] = []byte(renderDirectoryApp("kured", "kube-system", repoURL, "kured"))
		files["kured/kured.yaml"] = []byte(renderKuredManifest(st, addons.Kured))
	}

	if addons.Descheduler.Enabled {
		files["argocd-apps/descheduler.yaml"] = []byte(renderMultiSourceApp(
			"descheduler", "kube-system",
			"https://kubernetes-sigs.github.io/descheduler", "descheduler", DeschedulerChartVersion,
			repoURL, "descheduler/values.yaml",
		))
		files["descheduler/values.yaml"] = []byte(renderDeschedulerValues(addons.Descheduler))
	}

	if spegelRendered(st, addons) {
		files["argocd-apps/spegel.yaml"] = []byte(renderMultiSourceApp(
			"spegel", "spegel",
			"ghcr.io/spegel-org/helm-charts", "spegel", SpegelChartVersion,
			repoURL, "spegel/values.yaml",
		))
		files["spegel/values.yaml"] = []byte(renderSpegelValues(st, addons.Spegel))
	}

	if addons.DNS.CoreDNSEnabled {
		files["argocd-apps/coredns.yaml"] = []byte(renderDirectoryApp("coredns", "kube-system", repoURL, "coredns"))
		files["coredns/coredns-corefile.yaml"] = []byte(renderCoreDNSConfigMap(st, addons.DNS))
	}

	if addons.DNS.AdGuardEnabled {
		files["argocd-apps/adguard.yaml"] = []byte(renderDirectoryApp("adguard", "adguard", repoURL, "adguard"))
		files["adguard/adguard.yaml"] = []byte(renderAdGuardManifest(st, addons.DNS))
		files["envoy-gateway/routes/adguard.yaml"] = []byte(RenderHTTPRoute("adguard", "adguard", "adguard-http", 3000, st.ServiceHost("adguard")))
	}

	if addons.Storage.Enabled {
		for k, v := range renderStorageFiles(repoURL, addons.Storage, st.KubeletDir()) {
			files[k] = v
		}
	}

	if addons.Dex.Enabled {
		for k, v := range renderDexFiles(repoURL, st) {
			files[k] = v
		}
	}

	if addons.Fleet.Enabled {
		for k, v := range renderFleetFiles(repoURL, st) {
			files[k] = v
		}
	}

	for _, name := range []string{"flightctl", "velero", "kured", "descheduler", "spegel", "adguard", "democratic-csi-dataset", "democratic-csi-zvol", "snapshot-controller", "dex", "fleet-telemetry", "trivy"} {
		key := "argocd-apps/" + name + ".yaml"
		if app, ok := files[key]; ok {
			files[key] = withCascadeDelete(string(app))
		}
	}
	return files
}

// spegelRendered reports whether Booty renders the Spegel addon. Spegel is
// Ready only once it has a peer on another node, so a one-node solo install
// would crash-loop it: it renders only in fleet mode (#184). The stored
// addon state keeps its enabled flag, and promote renders it.
func spegelRendered(st State, addons AddonsConfig) bool {
	return addons.Spegel.Enabled && st.Mode == ModeFleet
}

// SpegelDeployed reports whether st renders the Spegel addon: it is enabled
// and the platform is in fleet mode.
func SpegelDeployed(st State) bool {
	addons := st.Addons
	if !addons.Initialized {
		addons = DefaultAddonsConfig(st.Mode)
	}
	return spegelRendered(st, addons)
}

// deleteHookFiles lists, for each Argo CD Application whose chart has a
// Helm post-delete hook, the GitOps files its sources read. Argo CD runs
// that hook when it deletes the Application and renders the sources again
// to do so, so pruning these files in the commit that removes the
// Application leaves it stuck deleting (F22). flightctl 1.4.1 has a
// cleanup Job, spegel 0.7.4 a cleanup DaemonSet; the other charts Booty
// installs have no delete hooks.
var deleteHookFiles = map[string][]string{
	"flightctl": {"flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml"},
	"spegel":    {"spegel/values.yaml"},
}

// AppGone reports whether the Argo CD Application app no longer exists.
type AppGone func(app string) bool

// DisabledAddonDeletePaths returns the GitOps paths to prune from
// homelab/homelab: the files of disabled addons, files Booty no longer
// renders (kured/uncordon-safety-net.yaml), and the Spegel Application while
// it renders only in fleet mode. The files an Application's delete hook
// needs (deleteHookFiles) stay until appGone reports the Application gone; a
// nil appGone keeps them.
func DisabledAddonDeletePaths(st State, appGone AppGone) []string {
	addons := st.Addons
	if !addons.Initialized {
		addons = DefaultAddonsConfig(st.Mode)
	}
	var deletes []string
	if !addons.Backups.Enabled {
		deletes = append(deletes,
			"argocd-apps/velero.yaml",
			"velero/values.yaml",
			"velero/schedules/schedules.yaml",
		)
	}
	// Booty no longer renders the kured-uncordon safety-net CronJob; prune
	// it from repos that still have it.
	deletes = append(deletes, "kured/uncordon-safety-net.yaml")
	if !addons.Kured.Enabled {
		deletes = append(deletes,
			"argocd-apps/kured.yaml",
			"kured/kured.yaml",
		)
	}
	if !addons.Dex.Enabled {
		deletes = append(deletes, dexFiles...)
	}
	if !addons.Fleet.Enabled {
		deletes = append(deletes, afterAppGone("flightctl", fleetFiles, appGone)...)
	}
	if !addons.Fleet.Enabled || !addons.Fleet.Telemetry {
		deletes = append(deletes, TelemetryFiles...)
	}
	if !addons.Fleet.Enabled || !addons.Fleet.ImageChecks.Enabled {
		deletes = append(deletes, ImageCheckFiles...)
	}
	if !addons.Descheduler.Enabled {
		deletes = append(deletes,
			"argocd-apps/descheduler.yaml",
			"descheduler/values.yaml",
		)
	}
	switch {
	case !addons.Spegel.Enabled:
		deletes = append(deletes, afterAppGone("spegel", []string{
			"argocd-apps/spegel.yaml",
			"spegel/values.yaml",
		}, appGone)...)
	case !spegelRendered(st, addons):
		// Enabled outside fleet mode: prune the Application only. Its chart's
		// PostDelete cleanup, which restores /etc/containerd/certs.d on each
		// node, renders from Git and needs spegel/values.yaml (#184).
		deletes = append(deletes, "argocd-apps/spegel.yaml")
	}
	if !addons.DNS.CoreDNSEnabled {
		deletes = append(deletes,
			"argocd-apps/coredns.yaml",
			"coredns/coredns-corefile.yaml",
		)
	}
	if !addons.DNS.AdGuardEnabled {
		deletes = append(deletes,
			"argocd-apps/adguard.yaml",
			"adguard/adguard.yaml",
			"envoy-gateway/routes/adguard.yaml",
		)
	}
	if !addons.Storage.Enabled {
		deletes = append(deletes, storageFiles...)
	} else if !addons.Storage.Zvol {
		deletes = append(deletes, "argocd-apps/democratic-csi-zvol.yaml", "storage/values-zvol.yaml")
	}
	return deletes
}

// afterAppGone returns files without the ones deleteHookFiles lists for
// app, unless appGone reports app gone.
func afterAppGone(app string, files []string, appGone AppGone) []string {
	if appGone != nil && appGone(app) {
		return files
	}
	return slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		return slices.Contains(deleteHookFiles[app], f)
	})
}

// AwaitingAppDeletion returns, sorted, the Applications of disabled addons
// whose deleteHookFiles DisabledAddonDeletePaths keeps because appGone
// does not report them gone. An app counts as disabled when any of its
// hook files is in the delete list DisabledAddonDeletePaths returns with
// every Application gone.
func AwaitingAppDeletion(st State, appGone AppGone) []string {
	all := DisabledAddonDeletePaths(st, func(string) bool { return true })
	var apps []string
	for _, app := range slices.Sorted(maps.Keys(deleteHookFiles)) {
		inAll := slices.ContainsFunc(deleteHookFiles[app], func(f string) bool { return slices.Contains(all, f) })
		if inAll && (appGone == nil || !appGone(app)) {
			apps = append(apps, app)
		}
	}
	return apps
}

// --- Velero (Configurable Backups) ---

func renderVeleroApp(repoURL string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: velero
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: https://vmware-tanzu.github.io/helm-charts
      chart: velero
      targetRevision: %s
      helm:
        valueFiles:
          - $values/velero/values.yaml
    - repoURL: %s
      targetRevision: main
      ref: values
    - repoURL: %s
      targetRevision: main
      path: velero/schedules
  destination:
    server: https://kubernetes.default.svc
    namespace: velero
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, VeleroChartVersion, repoURL, repoURL)
}

func renderVeleroValues(st State, cfg BackupConfig) string {
	providerName := "aws"
	pluginName := "velero-plugin-for-aws"
	pluginImage := VeleroAWSPluginImage
	switch cfg.Provider {
	case BackupProviderGCP:
		providerName = "gcp"
		pluginName = "velero-plugin-for-gcp"
		pluginImage = VeleroGCPPluginImage
	case BackupProviderAzure:
		providerName = "azure"
		pluginName = "velero-plugin-for-microsoft-azure"
		pluginImage = VeleroAzurePluginImage
	}

	var b strings.Builder
	fmt.Fprintf(&b, `initContainers:
  - name: %s
    image: %s
    volumeMounts:
      - mountPath: /target
        name: plugins

credentials:
  useSecret: true
  existingSecret: cloud-credentials

configuration:
  backupStorageLocation:
    - name: default
      provider: %s
      bucket: %q
`, pluginName, pluginImage, providerName, cfg.Bucket)
	if strings.TrimSpace(cfg.Prefix) != "" {
		fmt.Fprintf(&b, "      prefix: %q\n", strings.TrimSpace(cfg.Prefix))
	}
	if cfg.Provider == BackupProviderS3 || cfg.Provider == "" {
		region := nonEmptyOr(cfg.Region, "us-east-1")
		fmt.Fprintf(&b, "      config:\n        region: %q\n", region)
		if ep := strings.TrimSpace(cfg.Endpoint); ep != "" {
			fmt.Fprintf(&b, "        s3Url: %q\n        s3ForcePathStyle: \"true\"\n", ep)
		}
	}
	// Velero gives every repository-maintenance Job pod the global
	// podLabels of the chart's velero-repo-maintenance ConfigMap. The
	// exclude label keeps those short-lived pods, and their emptyDir
	// volumes, out of the backups: a pod that finishes during a backup
	// fails its PodVolumeBackups, and the Backup ends PartiallyFailed
	// (B25). Velero copies the server's azure.workload.identity/use label
	// to those pods only while podLabels is empty, so any label they need
	// from the server must go in these podLabels too.
	//
	// The node-agent mounts the kubelet's pods and plugins dirs; the
	// chart's defaults are kubeadm's /var/lib/kubelet.
	fmt.Fprintf(&b, `  defaultVolumesToFsBackup: true
  repositoryMaintenanceJob:
    repositoryConfigData:
      global:
        podLabels:
          velero.io/exclude-from-backup: "true"

snapshotsEnabled: false
deployNodeAgent: true
nodeAgent:
  podVolumePath: %[1]s/pods
  pluginVolumePath: %[1]s/plugins
upgradeCRDs: false

metrics:
  enabled: true
  serviceMonitor:
    enabled: %[2]t
`, st.KubeletDir(), st.Monitoring == MonitoringPrometheus)
	return b.String()
}

func renderVeleroSchedules(cfg BackupConfig) string {
	dailySched := nonEmptyOr(cfg.DailySchedule, "0 2 * * *")
	weeklySched := nonEmptyOr(cfg.WeeklySchedule, "0 3 * * 0")
	dailyTTL := nonEmptyOr(cfg.DailyTTL, "168h0m0s")
	weeklyTTL := nonEmptyOr(cfg.WeeklyTTL, "336h0m0s")
	namespaces := cfg.IncludedNamespaces
	if len(namespaces) == 0 {
		namespaces = []string{"argocd", "gitea", "monitoring", "velero", "adguard", "default"}
	}

	var nsLines strings.Builder
	for _, ns := range namespaces {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			fmt.Fprintf(&nsLines, "      - %s\n", ns)
		}
	}

	return fmt.Sprintf(`---
apiVersion: velero.io/v1
kind: Schedule
metadata:
  name: daily-critical
  namespace: velero
spec:
  schedule: %q
  useOwnerReferencesInBackup: false
  template:
    includedNamespaces:
%s    storageLocation: default
    ttl: %s
    snapshotVolumes: false
    defaultVolumesToFsBackup: true
---
apiVersion: velero.io/v1
kind: Schedule
metadata:
  name: weekly
  namespace: velero
spec:
  schedule: %q
  useOwnerReferencesInBackup: false
  template:
    includedNamespaces:
      - "*"
    storageLocation: default
    ttl: %s
    snapshotVolumes: false
    defaultVolumesToFsBackup: true
`, dailySched, nsLines.String(), dailyTTL, weeklySched, weeklyTTL)
}

// --- Kured (Reboot Daemon) ---

// kuredIgnoredAlerts are the alerts that never block a kured reboot.
// RebootRequired is the alert kured's docs suggest building on
// kured_reboot_required; Booty defines none, but a user-added one must not
// block the very reboot it asks for.
const kuredIgnoredAlerts = "^(Watchdog|InfoInhibitor|RebootRequired)$"

func renderKuredManifest(st State, cfg KuredConfig) string {
	period := nonEmptyOr(cfg.Period, "15m")
	tz := nonEmptyOr(cfg.TimeZone, "UTC")
	start := nonEmptyOr(cfg.StartTime, "08:00")
	end := nonEmptyOr(cfg.EndTime, "17:00")
	days := cfg.RebootDays
	if len(days) == 0 {
		days = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
	}

	args := []string{
		"/usr/bin/kured",
		"--reboot-sentinel=/sentinel/reboot-required",
		"--period=" + period,
		"--annotate-nodes",
		"--drain-timeout=30m",
		"--lock-ttl=2h",
		"--prefer-no-schedule-taint=weave.works/kured-node-reboot",
		"--time-zone=" + tz,
		"--start-time=" + start,
		"--end-time=" + end,
		"--reboot-days=" + strings.Join(days, ","),
	}
	if st.Monitoring == MonitoringPrometheus {
		// kured counts every firing alert as a reboot blocker except the
		// ones --alert-filter-regexp matches. Watchdog always fires, and
		// InfoInhibitor fires whenever an info-level alert does; neither
		// says anything about a node, so kured ignores both.
		// --alert-filter-match-only would invert the filter.
		args = append(args,
			"--prometheus-url="+DefaultPrometheusServiceURL,
			"--alert-filter-regexp="+kuredIgnoredAlerts,
			"--alert-firing-only",
		)
	}

	var cmdLines strings.Builder
	for _, a := range args {
		fmt.Fprintf(&cmdLines, "            - %s\n", a)
	}

	return fmt.Sprintf(`---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: kured
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kured
rules:
  - apiGroups: [""]
    resources: ["nodes"]
    verbs: ["get", "patch"]
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["list", "delete", "get"]
  - apiGroups: ["apps"]
    resources: ["daemonsets"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["pods/eviction"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kured
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kured
subjects:
  - kind: ServiceAccount
    name: kured
    namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kured
  namespace: kube-system
rules:
  - apiGroups: ["apps"]
    resources: ["daemonsets"]
    resourceNames: ["kured"]
    verbs: ["update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: kured
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: kured
subjects:
  - kind: ServiceAccount
    name: kured
    namespace: kube-system
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: kured
  namespace: kube-system
spec:
  updateStrategy:
    type: RollingUpdate
  selector:
    matchLabels:
      name: kured
  template:
    metadata:
      labels:
        name: kured
    spec:
      serviceAccountName: kured
      hostPID: true
      restartPolicy: Always
      containers:
        - name: kured
          image: %s
          imagePullPolicy: IfNotPresent
          securityContext:
            privileged: true
          env:
            - name: KURED_NODE_ID
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
          command:
%s          volumeMounts:
            - name: sentinel
              mountPath: /sentinel
      volumes:
        - name: sentinel
          hostPath:
            path: /var/run
`, KuredImage, cmdLines.String())
}

// --- Descheduler ---

// renderDeschedulerValues renders the descheduler chart values. The
// descheduler decodes each plugin's args strictly (upstream
// pkg/api/v1alpha2/conversion.go:40, EnableStrict), so every arg must be a
// field of the plugin's args in DeschedulerChartVersion: one unknown field
// fails every run. DefaultEvictor's namespaceLabelSelector keeps velero's pods.
func renderDeschedulerValues(cfg DeschedulerConfig) string {
	schedule := nonEmptyOr(cfg.Schedule, "*/10 * * * *")
	low := cfg.LowNodePodThreshold
	if low <= 0 {
		low = 40
	}
	target := cfg.TargetPodThreshold
	if target <= 0 {
		target = 65
	}
	return fmt.Sprintf(`kind: CronJob
schedule: %q
successfulJobsHistoryLimit: 1
failedJobsHistoryLimit: 2

deschedulerPolicyAPIVersion: descheduler/v1alpha2
deschedulerPolicy:
  profiles:
    - name: default
      pluginConfig:
        - name: DefaultEvictor
          args:
            nodeFit: true
            podProtections:
              defaultDisabled:
                - PodsWithLocalStorage
              extraEnabled:
                - PodsWithPVC
            namespaceLabelSelector:
              matchExpressions:
                - key: kubernetes.io/metadata.name
                  operator: NotIn
                  values:
                    - velero
        - name: RemoveDuplicates
        - name: RemovePodsViolatingTopologySpreadConstraint
        - name: LowNodeUtilization
          args:
            thresholds:
              pods: %d
            targetThresholds:
              pods: %d
        - name: RemovePodsHavingTooManyRestarts
          args:
            podRestartThreshold: 100
            includingInitContainers: true
        - name: RemovePodsViolatingNodeTaints
        - name: RemovePodsViolatingNodeAffinity
          args:
            nodeAffinityType:
              - requiredDuringSchedulingIgnoredDuringExecution
        - name: RemovePodsViolatingInterPodAntiAffinity
      plugins:
        balance:
          enabled:
            - RemoveDuplicates
            - RemovePodsViolatingTopologySpreadConstraint
            - LowNodeUtilization
        deschedule:
          enabled:
            - RemovePodsHavingTooManyRestarts
            - RemovePodsViolatingNodeTaints
            - RemovePodsViolatingNodeAffinity
            - RemovePodsViolatingInterPodAntiAffinity
`, schedule, low, target)
}

// --- Spegel (Peer-to-Peer OCI Registry Mirror) ---

// DefaultSpegelHostPort and DefaultSpegelNodePort are Spegel's registry
// ports when SpegelConfig leaves them 0. The chart's configuration init
// container writes http://<node IP>:<port> for both as mirror targets into
// each mirrored registry's hosts.toml on the node.
const (
	DefaultSpegelHostPort = 30020
	DefaultSpegelNodePort = 30021
)

func renderSpegelValues(st State, cfg SpegelConfig) string {
	hostPort := cfg.HostPort
	if hostPort <= 0 {
		hostPort = DefaultSpegelHostPort
	}
	nodePort := cfg.NodePort
	if nodePort <= 0 {
		nodePort = DefaultSpegelNodePort
	}
	registries := cfg.MirroredRegistries
	if len(registries) == 0 {
		registries = []string{
			"https://docker.io",
			"https://ghcr.io",
			"https://quay.io",
			"https://registry.k8s.io",
		}
	}
	var regLines strings.Builder
	for _, r := range registries {
		r = strings.TrimSpace(r)
		if r != "" {
			fmt.Fprintf(&regLines, "    - %s\n", r)
		}
	}
	// The chart's hostPaths default to stock containerd's socket and
	// content store; k0s runs its own. The registry config path is the
	// chart's default too, but it is set explicitly because Booty's
	// containerd drop-in (k0s.ContainerdRegistryFile) points k0s's
	// containerd at exactly this directory: containerd's own default
	// config_path is a two-directory list its image pulls ignore.
	containerd := ""
	if st.onK0s() {
		containerd = fmt.Sprintf("  containerdSock: %s\n  containerdContentPath: %s\n  containerdRegistryConfigPath: %s\n",
			k0s.ContainerdSocket, k0s.ContainerdContentDir, k0s.RegistryConfigDir)
	}
	return fmt.Sprintf(`spegel:
  mirroredRegistries:
%s  resolveTags: true
  prependExisting: true
  mirrorResolveTimeout: 20ms
  mirrorResolveRetries: 3
%s
service:
  registry:
    hostPort: %d
    nodePort: %d
    topologyAwareHintsEnabled: true

serviceMonitor:
  enabled: %t

resources:
  requests:
    memory: 64Mi
  limits:
    memory: 128Mi
`, regLines.String(), containerd, hostPort, nodePort, st.Monitoring == MonitoringPrometheus)
}

// --- CoreDNS + AdGuard Home ---

// effectiveIngressIP picks the IP that LAN/cluster DNS should resolve
// *.<BaseDomain> to: first MetalLB IP if configured, else ControlPlaneEndpoint.
func effectiveIngressIP(st State) string {
	if pool := strings.TrimSpace(st.Networking.MetalLBPool); pool != "" {
		// Accept "192.168.50.200-192.168.50.250" or "192.168.50.200/29".
		if i := strings.IndexByte(pool, '-'); i > 0 {
			if addr, err := netip.ParseAddr(strings.TrimSpace(pool[:i])); err == nil {
				return addr.String()
			}
		}
		if pfx, err := netip.ParsePrefix(pool); err == nil {
			return pfx.Addr().String()
		}
		if addr, err := netip.ParseAddr(pool); err == nil {
			return addr.String()
		}
	}
	ep := strings.TrimSpace(st.ControlPlaneEndpoint)
	if i := strings.IndexByte(ep, ':'); i > 0 {
		ep = ep[:i]
	}
	if addr, err := netip.ParseAddr(ep); err == nil {
		return addr.String()
	}
	return "127.0.0.1"
}

// DefaultAdGuardClusterIP is a deterministic ClusterIP inside DefaultServiceCIDR
// (10.96.0.0/12) so CoreDNS's `forward` plugin (which only accepts IPs, not DNS
// hostnames) can forward to AdGuard even when no MetalLB AdGuardIP is set.
const DefaultAdGuardClusterIP = "10.96.53.53"

func isValidDNSForwardTarget(s string) bool {
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	if _, err := netip.ParseAddrPort(s); err == nil {
		return true
	}
	return false
}

func renderCoreDNSConfigMap(st State, cfg DNSConfig) string {
	baseDomain := st.BaseDomain()
	ingressIP := effectiveIngressIP(st)

	var forwardTargets []string
	if cfg.AdGuardEnabled {
		if ip := strings.TrimSpace(cfg.AdGuardIP); ip != "" && isValidDNSForwardTarget(ip) {
			forwardTargets = append(forwardTargets, ip)
		} else {
			forwardTargets = append(forwardTargets, DefaultAdGuardClusterIP)
		}
		if sec := strings.TrimSpace(cfg.AdGuardSecondaryIP); sec != "" && isValidDNSForwardTarget(sec) {
			forwardTargets = append(forwardTargets, sec)
		}
	}
	upstreams := cfg.Upstreams
	if len(upstreams) == 0 {
		upstreams = []string{"1.1.1.1", "9.9.9.9"}
	}
	for _, u := range upstreams {
		u = strings.TrimSpace(u)
		if u != "" && isValidDNSForwardTarget(u) {
			forwardTargets = append(forwardTargets, u)
		}
	}
	if len(forwardTargets) == 0 {
		forwardTargets = []string{"1.1.1.1", "9.9.9.9"}
	}

	return fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: coredns
  namespace: kube-system
data:
  Corefile: |
    .:53 {
        errors
        health {
           lameduck 5s
        }
        ready
        kubernetes cluster.local in-addr.arpa ip6.arpa {
           pods insecure
           fallthrough in-addr.arpa ip6.arpa
           ttl 30
        }
        prometheus :9153
        # Local authoritative split-horizon for %s so Argo CD, Gitea, and
        # internal services keep resolving even if AdGuard restarts.
        template IN A %s {
           answer "{{ .Name }} 60 IN A %s"
        }
        template IN AAAA %s {
           rcode NOERROR
        }
        forward . %s {
           policy sequential
           max_fails 2
           health_check 5s
        }
        cache 30 {
           disable success cluster.local
           disable denial cluster.local
        }
        loop
        reload
        loadbalance
    }
`, baseDomain, baseDomain, ingressIP, baseDomain, strings.Join(forwardTargets, " "))
}

func renderAdGuardManifest(st State, cfg DNSConfig) string {
	baseDomain := st.BaseDomain()
	ingressIP := effectiveIngressIP(st)
	replicas := cfg.AdGuardReplicas
	if replicas <= 0 {
		replicas = 1
	}

	var rewrites strings.Builder
	fmt.Fprintf(&rewrites, "      - domain: '*.%s'\n        answer: %s\n", baseDomain, ingressIP)
	fmt.Fprintf(&rewrites, "      - domain: '%s'\n        answer: %s\n", baseDomain, ingressIP)
	for _, rw := range cfg.Rewrites {
		d := strings.TrimSpace(rw.Domain)
		a := strings.TrimSpace(rw.Answer)
		if d != "" && a != "" {
			fmt.Fprintf(&rewrites, "      - domain: %q\n        answer: %s\n", d, a)
		}
	}

	svcType := "ClusterIP"
	lbIP := ""
	if strings.TrimSpace(cfg.AdGuardIP) != "" {
		svcType = "LoadBalancer"
		lbIP = fmt.Sprintf("  loadBalancerIP: %s\n", strings.TrimSpace(cfg.AdGuardIP))
	} else if strings.TrimSpace(st.Networking.MetalLBPool) != "" {
		svcType = "LoadBalancer"
	}

	var b strings.Builder
	fmt.Fprintf(&b, `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: adguard-bootstrap-config
  namespace: adguard
data:
  AdGuardHome.yaml: |
    # Without schema_version AdGuard runs every legacy migration (from v0)
    # against this modern-layout file and corrupts it. 28 matches the
    # http.address / filtering.* layout; newer images migrate forward from it.
    schema_version: 28
    http:
      address: 0.0.0.0:3000
    dns:
      bind_hosts:
        - 0.0.0.0
      port: 53
      upstream_dns:
        - https://dns10.quad9.net/dns-query
        - 1.1.1.1
      bootstrap_dns:
        - 9.9.9.10
        - 1.1.1.1
    filtering:
      filtering_enabled: true
      rewrites:
%s    filters:
      - enabled: true
        url: https://adguardteam.github.io/HostlistsRegistry/assets/filter_1.txt
        name: AdGuard DNS filter
        id: 1
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: adguard-data
  namespace: adguard
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 1Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: adguard-home
  namespace: adguard
  labels:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: primary
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: adguard-home
      app.kubernetes.io/instance: primary
  template:
    metadata:
      labels:
        app.kubernetes.io/name: adguard-home
        app.kubernetes.io/instance: primary
    spec:
      initContainers:
        - name: seed-config
          image: %s
          command:
            - /bin/sh
            - -c
            - |
              if [ ! -f /opt/adguardhome/conf/AdGuardHome.yaml ]; then
                cp /bootstrap/AdGuardHome.yaml /opt/adguardhome/conf/AdGuardHome.yaml
              fi
          volumeMounts:
            - name: bootstrap
              mountPath: /bootstrap
            - name: data
              mountPath: /opt/adguardhome/conf
              subPath: conf
      containers:
        - name: adguard-home
          image: %s
          ports:
            - name: http
              containerPort: 3000
              protocol: TCP
            - name: dns-tcp
              containerPort: 53
              protocol: TCP
            - name: dns-udp
              containerPort: 53
              protocol: UDP
          volumeMounts:
            - name: data
              mountPath: /opt/adguardhome/work
              subPath: work
            - name: data
              mountPath: /opt/adguardhome/conf
              subPath: conf
      volumes:
        - name: bootstrap
          configMap:
            name: adguard-bootstrap-config
        - name: data
          persistentVolumeClaim:
            claimName: adguard-data
---
apiVersion: v1
kind: Service
metadata:
  name: adguard-http
  namespace: adguard
spec:
  type: ClusterIP
  selector:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: primary
  ports:
    - name: http
      port: 3000
      targetPort: 3000
---
apiVersion: v1
kind: Service
metadata:
  name: adguard-dns
  namespace: adguard
spec:
  type: %s
  clusterIP: %s
%s  selector:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: primary
  ports:
    - name: dns-udp
      port: 53
      targetPort: 53
      protocol: UDP
    - name: dns-tcp
      port: 53
      targetPort: 53
      protocol: TCP
`, rewrites.String(), AdGuardImage, AdGuardImage, svcType, DefaultAdGuardClusterIP, lbIP)

	if replicas >= 2 {
		secSvcType := svcType
		secLBIP := ""
		if strings.TrimSpace(cfg.AdGuardSecondaryIP) != "" {
			secSvcType = "LoadBalancer"
			secLBIP = fmt.Sprintf("  loadBalancerIP: %s\n", strings.TrimSpace(cfg.AdGuardSecondaryIP))
		}
		fmt.Fprintf(&b, `---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: adguard-data-secondary
  namespace: adguard
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 1Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: adguard-home-secondary
  namespace: adguard
  labels:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: secondary
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: adguard-home
      app.kubernetes.io/instance: secondary
  template:
    metadata:
      labels:
        app.kubernetes.io/name: adguard-home
        app.kubernetes.io/instance: secondary
    spec:
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 100
              podAffinityTerm:
                topologyKey: kubernetes.io/hostname
                labelSelector:
                  matchLabels:
                    app.kubernetes.io/name: adguard-home
      initContainers:
        - name: seed-config
          image: %s
          command:
            - /bin/sh
            - -c
            - |
              if [ ! -f /opt/adguardhome/conf/AdGuardHome.yaml ]; then
                cp /bootstrap/AdGuardHome.yaml /opt/adguardhome/conf/AdGuardHome.yaml
              fi
          volumeMounts:
            - name: bootstrap
              mountPath: /bootstrap
            - name: data
              mountPath: /opt/adguardhome/conf
              subPath: conf
      containers:
        - name: adguard-home
          image: %s
          ports:
            - name: http
              containerPort: 3000
              protocol: TCP
            - name: dns-tcp
              containerPort: 53
              protocol: TCP
            - name: dns-udp
              containerPort: 53
              protocol: UDP
          volumeMounts:
            - name: data
              mountPath: /opt/adguardhome/work
              subPath: work
            - name: data
              mountPath: /opt/adguardhome/conf
              subPath: conf
      volumes:
        - name: bootstrap
          configMap:
            name: adguard-bootstrap-config
        - name: data
          persistentVolumeClaim:
            claimName: adguard-data-secondary
---
apiVersion: v1
kind: Service
metadata:
  name: adguard-http-secondary
  namespace: adguard
spec:
  type: ClusterIP
  selector:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: secondary
  ports:
    - name: http
      port: 3000
      targetPort: 3000
---
apiVersion: v1
kind: Service
metadata:
  name: adguard-dns-secondary
  namespace: adguard
spec:
  type: %s
%s  selector:
    app.kubernetes.io/name: adguard-home
    app.kubernetes.io/instance: secondary
  ports:
    - name: dns-udp
      port: 53
      targetPort: 53
      protocol: UDP
    - name: dns-tcp
      port: 53
      targetPort: 53
      protocol: TCP
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: adguardhome-sync
  namespace: adguard
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: adguardhome-sync
  template:
    metadata:
      labels:
        app.kubernetes.io/name: adguardhome-sync
    spec:
      containers:
        - name: adguardhome-sync
          image: %s
          args:
            - run
          env:
            - name: ORIGIN_URL
              value: http://adguard-http.adguard.svc.cluster.local:3000
            - name: REPLICA_URL
              value: http://adguard-http-secondary.adguard.svc.cluster.local:3000
            - name: CRON
              value: "*/10 * * * *"
          envFrom:
            - secretRef:
                name: adguardhome-sync
                optional: true
`, AdGuardImage, AdGuardImage, secSvcType, secLBIP, AdGuardSyncImage)
	}
	return b.String()
}
