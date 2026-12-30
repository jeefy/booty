package platform

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestDefaultAddonsRenderedOutOfTheBox(t *testing.T) {
	st := DefaultState(ModeSolo, "192.168.50.10")
	files, err := RenderGitOpsRepo(TemplateOptions{
		State:    st,
		BootyURL: "http://192.168.50.10:8080",
	})
	if err != nil {
		t.Fatalf("RenderGitOpsRepo: %v", err)
	}

	// Default-on addons: Kured, Descheduler, CoreDNS, AdGuard Home. Spegel
	// is on too but renders only in fleet mode (#184).
	for _, want := range []string{
		"argocd-apps/kured.yaml",
		"kured/kured.yaml",
		"argocd-apps/descheduler.yaml",
		"descheduler/values.yaml",
		"argocd-apps/coredns.yaml",
		"coredns/coredns-corefile.yaml",
		"argocd-apps/adguard.yaml",
		"adguard/adguard.yaml",
		"envoy-gateway/routes/adguard.yaml",
	} {
		if _, ok := files[want]; !ok {
			t.Errorf("expected out-of-the-box addon file %q", want)
		}
	}

	// Velero backups stay off until user supplies a target bucket.
	if _, ok := files["argocd-apps/velero.yaml"]; ok {
		t.Fatalf("did not expect velero enabled before bucket is configured")
	}

	// Verify CoreDNS split-horizon answers base domain locally and forwards to AdGuard ClusterIP + upstreams.
	corefile := string(files["coredns/coredns-corefile.yaml"])
	if !strings.Contains(corefile, "template IN A 192.168.50.10.nip.io") ||
		!strings.Contains(corefile, "forward . 10.96.53.53 1.1.1.1 9.9.9.9") {
		t.Errorf("unexpected CoreDNS Corefile:\n%s", corefile)
	}
	adguardManifest := string(files["adguard/adguard.yaml"])
	if !strings.Contains(adguardManifest, "clusterIP: 10.96.53.53") {
		t.Errorf("expected static AdGuard ClusterIP 10.96.53.53 in adguard/adguard.yaml:\n%s", adguardManifest)
	}

	// Verify Kured omits Prometheus busy-gate flags when monitoring=lite and has no control-plane tolerations.
	kured := string(files["kured/kured.yaml"])
	if strings.Contains(kured, "--prometheus-url=") {
		t.Errorf("kured should not include prometheus flags when monitoring=lite")
	}
	if strings.Contains(kured, "control-plane") {
		t.Errorf("kured should not tolerate control-plane nodes by default")
	}

	// Verify Descheduler protects PVCs and excludes velero.
	desched := string(files["descheduler/values.yaml"])
	if !strings.Contains(desched, "PodsWithPVC") || !strings.Contains(desched, "- velero") {
		t.Errorf("unexpected descheduler values:\n%s", desched)
	}

	// Spegel needs a second node to become Ready, so a solo install has none.
	for _, p := range []string{"argocd-apps/spegel.yaml", "spegel/values.yaml"} {
		if _, ok := files[p]; ok {
			t.Errorf("solo rendered %s; Spegel renders only in fleet mode", p)
		}
	}

	// Verify fleet Spegel mirrors core registries with tight memory limits.
	fleet := DefaultState(ModeFleet, "192.0.2.10")
	fleetFiles, err := RenderGitOpsRepo(TemplateOptions{State: fleet, BootyURL: "http://192.0.2.10:8080"})
	if err != nil {
		t.Fatalf("RenderGitOpsRepo fleet: %v", err)
	}
	if _, ok := fleetFiles["argocd-apps/spegel.yaml"]; !ok {
		t.Errorf("expected argocd-apps/spegel.yaml in fleet mode")
	}
	spegel := string(fleetFiles["spegel/values.yaml"])
	if !strings.Contains(spegel, "https://ghcr.io") || !strings.Contains(spegel, "memory: 128Mi") {
		t.Errorf("unexpected spegel values:\n%s", spegel)
	}

	// Verify Renovate protects velero, adguard, and coredns from auto-revert.
	renovate := string(files["renovate.json"])
	for _, pat := range []string{"argocd-apps/velero.yaml", "argocd-apps/adguard.yaml", "argocd-apps/coredns.yaml"} {
		if !strings.Contains(renovate, pat) {
			t.Errorf("expected %q in renovate.json no-auto-revert rules", pat)
		}
	}
}

func TestVeleroAndFleetHAAddonsRendering(t *testing.T) {
	st := DefaultState(ModeFleet, "192.168.50.10")
	st.Monitoring = MonitoringPrometheus
	st.Networking.Exposure = ExposureCustom
	st.Networking.Domain = "homelab.example"
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.250"
	st.Addons.Backups.Enabled = true
	st.Addons.Backups.Provider = BackupProviderS3
	st.Addons.Backups.Bucket = "homelab-backups"
	st.Addons.Backups.Endpoint = "https://minio.homelab.example:9000"
	st.Addons.Backups.Region = "us-east-1"
	st.Addons.DNS.AdGuardIP = "192.168.50.240"
	st.Addons.DNS.AdGuardSecondaryIP = "192.168.50.241"
	st.Addons.DNS.Rewrites = []DNSRewrite{{Domain: "nas.homelab.example", Answer: "192.168.50.5"}}

	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatalf("RenderGitOpsRepo: %v", err)
	}

	// Velero S3 + MinIO endpoint + existingSecret (never raw credentials) + schedules.
	veleroVals := string(files["velero/values.yaml"])
	for _, want := range []string{
		"velero-plugin-for-aws",
		"existingSecret: cloud-credentials",
		`bucket: "homelab-backups"`,
		`s3Url: "https://minio.homelab.example:9000"`,
		`s3ForcePathStyle: "true"`,
		"enabled: true", // serviceMonitor enabled with Prometheus
	} {
		if !strings.Contains(veleroVals, want) {
			t.Errorf("velero values missing %q:\n%s", want, veleroVals)
		}
	}
	scheds := string(files["velero/schedules/schedules.yaml"])
	if !strings.Contains(scheds, "name: daily-critical") || !strings.Contains(scheds, "name: weekly") {
		t.Errorf("unexpected velero schedules:\n%s", scheds)
	}

	// Kured adds Prometheus busy-gate flags when Monitoring == prometheus.
	kured := string(files["kured/kured.yaml"])
	if !strings.Contains(kured, "--prometheus-url="+DefaultPrometheusServiceURL) || !strings.Contains(kured, "--alert-firing-only") {
		t.Errorf("expected Prometheus flags in kured:\n%s", kured)
	}

	// Fleet mode defaults AdGuardReplicas=2 -> HA secondary + adguardhome-sync + static MetalLB IPs + custom rewrites.
	adguard := string(files["adguard/adguard.yaml"])
	for _, want := range []string{
		"name: adguard-home-secondary",
		"name: adguardhome-sync",
		"loadBalancerIP: 192.168.50.240",
		"loadBalancerIP: 192.168.50.241",
		"nas.homelab.example",
		"answer: 192.168.50.200", // first IP from MetalLBPool
	} {
		if !strings.Contains(adguard, want) {
			t.Errorf("adguard manifest missing %q", want)
		}
	}

	// CoreDNS uses custom domain, MetalLB ingress IP, and static AdGuard IPs.
	corefile := string(files["coredns/coredns-corefile.yaml"])
	if !strings.Contains(corefile, `answer "{{ .Name }} 60 IN A 192.168.50.200"`) ||
		!strings.Contains(corefile, "forward . 192.168.50.240 192.168.50.241 1.1.1.1 9.9.9.9") {
		t.Errorf("unexpected fleet CoreDNS Corefile:\n%s", corefile)
	}
}

func TestVeleroGCPAndAzureProviders(t *testing.T) {
	for _, tc := range []struct {
		provider BackupProvider
		plugin   string
	}{
		{BackupProviderGCP, "velero-plugin-for-gcp"},
		{BackupProviderAzure, "velero-plugin-for-microsoft-azure"},
	} {
		st := DefaultState(ModeSolo, "192.168.50.10")
		st.Addons.Backups.Enabled = true
		st.Addons.Backups.Provider = tc.provider
		st.Addons.Backups.Bucket = "bucket-" + string(tc.provider)
		vals := renderVeleroValues(st, st.Addons.Backups)
		if !strings.Contains(vals, tc.plugin) {
			t.Errorf("provider %s: expected plugin %q in:\n%s", tc.provider, tc.plugin, vals)
		}
	}
}

// veleroExcludeLabel keeps a resource out of every Velero backup.
const veleroExcludeLabel = "velero.io/exclude-from-backup"

// B25: Velero's repository-maintenance Job pods run for a few seconds, with
// two emptyDir volumes, in a namespace both Schedules back up by file
// system. A pod that finishes during a backup fails its PodVolumeBackups,
// and the Backup ends PartiallyFailed. The global entry of the chart's
// velero-repo-maintenance ConfigMap labels every maintenance Job pod.
func TestRenderVeleroValuesExcludeMaintenancePods(t *testing.T) {
	for _, provider := range []BackupProvider{BackupProviderS3, BackupProviderGCP, BackupProviderAzure} {
		st := DefaultState(ModeSolo, "192.0.2.10")
		st.Addons.Backups.Enabled = true
		st.Addons.Backups.Provider = provider
		st.Addons.Backups.Bucket = "homelab-backups"
		values := renderVeleroValues(st, st.Addons.Backups)
		got, _ := valueAt(t, values, "configuration", "repositoryMaintenanceJob", "repositoryConfigData", "global", "podLabels", veleroExcludeLabel)
		if got != "true" {
			t.Errorf("provider %s: configuration.repositoryMaintenanceJob.repositoryConfigData.global.podLabels[%s] = %#v, want \"true\":\n%s",
				provider, veleroExcludeLabel, got, values)
		}
	}
}

// TestVeleroChartLabelsMaintenancePods renders the pinned Velero chart with
// Booty's values (B25). The chart turns the global entry into the
// velero-repo-maintenance ConfigMap that Velero reads for every new
// maintenance Job, keeps its own keepLatestMaintenanceJobs default next to
// Booty's podLabels, and points the server at the ConfigMap. The server and
// node-agent pods do not get the label: they stay in the backups.
func TestVeleroChartLabelsMaintenancePods(t *testing.T) {
	st := DefaultState(ModeSolo, "192.0.2.10")
	st.Addons.Backups.Enabled = true
	st.Addons.Backups.Bucket = "homelab-backups"
	st.Addons.Backups.Endpoint = "http://192.0.2.10:9000"
	files := RenderAddonFiles("http://gitea.example/homelab/homelab.git", st)
	// Argo CD uses the Application name as the release name.
	docs := helmTemplate(t, "velero", "velero", "velero", "https://vmware-tanzu.github.io/helm-charts",
		VeleroChartVersion, string(files["velero/values.yaml"]))

	cm := findObject(docs, "ConfigMap", "velero-repo-maintenance")
	if cm == nil {
		t.Fatal("chart renders no ConfigMap velero-repo-maintenance")
	}
	data, _ := cm["data"].(map[string]any)
	global, ok := data["global"].(string)
	if !ok {
		t.Fatalf("velero-repo-maintenance has no global entry: %v", data)
	}
	// The fields of Velero's JobConfigs that this test reads.
	var cfg struct {
		KeepLatestMaintenanceJobs *int              `json:"keepLatestMaintenanceJobs"`
		PodLabels                 map[string]string `json:"podLabels"`
	}
	if err := json.Unmarshal([]byte(global), &cfg); err != nil {
		t.Fatalf("velero-repo-maintenance global entry is not JSON (%v):\n%s", err, global)
	}
	if cfg.PodLabels[veleroExcludeLabel] != "true" {
		t.Errorf("velero-repo-maintenance global podLabels = %v, want %s: \"true\":\n%s", cfg.PodLabels, veleroExcludeLabel, global)
	}
	if cfg.KeepLatestMaintenanceJobs == nil {
		t.Errorf("velero-repo-maintenance global lost the chart's keepLatestMaintenanceJobs:\n%s", global)
	}

	server := findObject(docs, "Deployment", "velero")
	if server == nil {
		t.Fatal("chart renders no Deployment velero")
	}
	if args := containerArgs(server, "velero"); !slices.Contains(args, "--repo-maintenance-job-configmap=velero-repo-maintenance") {
		t.Errorf("velero server args %q lack --repo-maintenance-job-configmap=velero-repo-maintenance", args)
	}
	for _, obj := range []struct{ kind, name string }{{"Deployment", "velero"}, {"DaemonSet", "node-agent"}} {
		o := findObject(docs, obj.kind, obj.name)
		if o == nil {
			t.Fatalf("chart renders no %s %s", obj.kind, obj.name)
		}
		if v, ok := podTemplateLabels(o)[veleroExcludeLabel]; ok {
			t.Errorf("%s %s pods carry %s=%v: they must stay in the backups", obj.kind, obj.name, veleroExcludeLabel, v)
		}
	}
}

// podTemplateLabels returns the pod template labels of a rendered workload.
func podTemplateLabels(obj map[string]any) map[string]any {
	spec, _ := obj["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	md, _ := tmpl["metadata"].(map[string]any)
	labels, _ := md["labels"].(map[string]any)
	return labels
}

func TestAddonsValidationAndDeletePaths(t *testing.T) {
	mgr, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Enabling backups without bucket must fail validation.
	if _, err := mgr.UpdateConfig(func(s *State) error {
		s.Addons.Backups.Enabled = true
		s.Addons.Backups.Bucket = ""
		return nil
	}); err == nil {
		t.Fatalf("expected error when enabling backups without a bucket")
	}

	// Invalid Descheduler thresholds must fail validation.
	if _, err := mgr.UpdateConfig(func(s *State) error {
		s.Addons.Descheduler.LowNodePodThreshold = 70
		s.Addons.Descheduler.TargetPodThreshold = 60
		return nil
	}); err == nil {
		t.Fatalf("expected error when lowNodePodThreshold >= targetPodThreshold")
	}

	// Disabling addons returns their exact GitOps paths for pruning.
	st, err := mgr.UpdateConfig(func(s *State) error {
		s.Addons.Kured.Enabled = false
		s.Addons.Spegel.Enabled = false
		s.Addons.DNS.AdGuardEnabled = false
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateConfig disable addons: %v", err)
	}
	deletes := strings.Join(DisabledAddonDeletePaths(st, nil), ",")
	for _, want := range []string{
		"argocd-apps/kured.yaml",
		"kured/kured.yaml",
		"argocd-apps/spegel.yaml",
		"argocd-apps/adguard.yaml",
		"envoy-gateway/routes/adguard.yaml",
		"argocd-apps/velero.yaml",
	} {
		if !strings.Contains(deletes, want) {
			t.Errorf("expected %q in DisabledAddonDeletePaths: %s", want, deletes)
		}
	}
}

// Spegel's /readyz needs a peer, so it renders only in fleet mode (#184).
// An enabled Spegel in solo prunes its Application but keeps its values
// file: the chart's PostDelete cleanup hook renders from Git and needs it.
// A disabled Spegel keeps it too until its Application is gone (F22), which
// a nil AppGone never reports.
func TestSpegelRendersOnlyInFleetMode(t *testing.T) {
	const app, values = "argocd-apps/spegel.yaml", "spegel/values.yaml"
	for _, tc := range []struct {
		name        string
		mode        Mode
		initialized bool
		enabled     bool
		rendered    bool
		deletes     []string
	}{
		{"solo default", ModeSolo, false, true, false, []string{app}},
		{"solo enabled", ModeSolo, true, true, false, []string{app}},
		{"solo disabled", ModeSolo, true, false, false, []string{app}},
		{"fleet default", ModeFleet, false, true, true, nil},
		{"fleet enabled", ModeFleet, true, true, true, nil},
		{"fleet disabled", ModeFleet, true, false, false, []string{app}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := DefaultState(tc.mode, "192.0.2.10")
			st.Addons.Spegel.Enabled = tc.enabled
			if !tc.initialized {
				st.Addons = AddonsConfig{}
			}
			files := RenderAddonFiles("http://gitea.example/homelab/homelab.git", st)
			for _, p := range []string{app, values} {
				if _, ok := files[p]; ok != tc.rendered {
					t.Errorf("RenderAddonFiles has %s = %v, want %v", p, ok, tc.rendered)
				}
			}
			if got := SpegelDeployed(st); got != tc.rendered {
				t.Errorf("SpegelDeployed = %v, want %v", got, tc.rendered)
			}
			var got []string
			for _, p := range DisabledAddonDeletePaths(st, nil) {
				if p == app || p == values {
					got = append(got, p)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.deletes, ",") {
				t.Errorf("DisabledAddonDeletePaths spegel paths = %v, want %v", got, tc.deletes)
			}
		})
	}
}
