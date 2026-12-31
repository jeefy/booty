package platform

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// valueAt decodes YAML values and returns the value at path, and whether
// every key on the path exists.
func valueAt(t *testing.T, values string, path ...string) (any, bool) {
	t.Helper()
	var doc any
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatalf("values do not parse: %v\n%s", err, values)
	}
	// Escape '~' and '/' for the pointer: label keys such as
	// velero.io/exclude-from-backup contain a '/'.
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	keys := make([]string, len(path))
	for i, key := range path {
		keys[i] = esc.Replace(key)
	}
	return jsonPointerGet(doc, "/"+strings.Join(keys, "/"))
}

// B5: on k0s the Spegel chart must mount k0s's containerd socket and content
// store, not stock containerd's; kubeadm keeps the chart defaults. An empty
// distribution is k0s, as in State.KubeletDir.
func TestRenderSpegelValuesK0sPaths(t *testing.T) {
	for _, tc := range []struct {
		name, distribution, sock, content, registry string
	}{
		{"k0s", DistributionK0s, "/run/k0s/containerd.sock", "/var/lib/k0s/containerd/io.containerd.content.v1.content", "/etc/containerd/certs.d"},
		{"empty is k0s", "", "/run/k0s/containerd.sock", "/var/lib/k0s/containerd/io.containerd.content.v1.content", "/etc/containerd/certs.d"},
		{"kubeadm keeps the chart defaults", DistributionKubeadm, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{ClusterDistribution: tc.distribution}
			values := renderSpegelValues(st, st.Addons.Spegel)
			for key, want := range map[string]string{"containerdSock": tc.sock, "containerdContentPath": tc.content, "containerdRegistryConfigPath": tc.registry} {
				got, ok := valueAt(t, values, "spegel", key)
				switch {
				case want == "" && ok:
					t.Errorf("spegel.%s = %v, want it unset (chart default)", key, got)
				case want != "" && got != want:
					t.Errorf("spegel.%s = %v, want %q", key, got, want)
				}
			}
		})
	}
}

// TestSpegelChartUsesK0sContainerd renders the pinned Spegel chart with
// Booty's k0s values (B5): the registry container must reach k0s's
// containerd socket and content store through its hostPath volumes and its
// args.
func TestSpegelChartUsesK0sContainerd(t *testing.T) {
	const (
		sock    = "/run/k0s/containerd.sock"
		content = "/var/lib/k0s/containerd/io.containerd.content.v1.content"
	)
	st := DefaultState(ModeFleet, "192.0.2.10")
	docs := helmTemplate(t, "spegel", "spegel", "oci://ghcr.io/spegel-org/helm-charts/spegel", "", SpegelChartVersion, renderSpegelValues(st, st.Addons.Spegel))

	// The chart also renders a spegel-cleanup DaemonSet.
	ds := findObject(docs, "DaemonSet", "spegel")
	if ds == nil {
		t.Fatal("chart renders no DaemonSet spegel")
	}
	spec, _ := ds["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	volumes, _ := podSpec["volumes"].([]any)
	hostPathTypes := map[string]any{}
	for _, v := range volumes {
		vm, _ := v.(map[string]any)
		if hp, ok := vm["hostPath"].(map[string]any); ok {
			if p, ok := hp["path"].(string); ok {
				hostPathTypes[p] = hp["type"]
			}
		}
	}
	if typ, ok := hostPathTypes[sock]; !ok || typ != "Socket" {
		t.Errorf("spegel DaemonSet hostPath %s has type %v (present %t), want Socket; hostPaths: %v", sock, typ, ok, hostPathTypes)
	}
	if _, ok := hostPathTypes[content]; !ok {
		t.Errorf("spegel DaemonSet has no hostPath volume %s; hostPaths: %v", content, hostPathTypes)
	}
	args := containerArgs(ds, "registry")
	for _, want := range []string{"--containerd-sock=" + sock, "--containerd-content-path=" + content} {
		if !slices.Contains(args, want) {
			t.Errorf("spegel registry container args lack %s: %v", want, args)
		}
	}
}

// B16: the velero node-agent mounts the kubelet's pods and plugins dirs,
// which k0s keeps under /var/lib/k0s/kubelet, not the chart's
// /var/lib/kubelet.
func TestRenderVeleroValuesKubeletDir(t *testing.T) {
	for _, tc := range []struct {
		name, distribution, root string
	}{
		{"k0s", DistributionK0s, "/var/lib/k0s/kubelet"},
		{"empty is k0s", "", "/var/lib/k0s/kubelet"},
		{"kubeadm", DistributionKubeadm, "/var/lib/kubelet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{ClusterDistribution: tc.distribution}
			values := renderVeleroValues(st, st.Addons.Backups)
			for key, want := range map[string]string{"podVolumePath": tc.root + "/pods", "pluginVolumePath": tc.root + "/plugins"} {
				if got, _ := valueAt(t, values, "nodeAgent", key); got != want {
					t.Errorf("nodeAgent.%s = %v, want %q", key, got, want)
				}
			}
		})
	}
	// The ServiceMonitor CRD comes with kube-prometheus-stack, so Velero's
	// ServiceMonitor is on only with prometheus monitoring.
	for _, tc := range []struct {
		monitoring MonitoringProfile
		want       bool
	}{
		{MonitoringPrometheus, true},
		{MonitoringLite, false},
	} {
		values := renderVeleroValues(State{Monitoring: tc.monitoring}, BackupConfig{})
		if got, _ := valueAt(t, values, "metrics", "serviceMonitor", "enabled"); got != tc.want {
			t.Errorf("monitoring %s: metrics.serviceMonitor.enabled = %v, want %t", tc.monitoring, got, tc.want)
		}
	}
}

// B18: k0s runs the scheduler, the controller-manager and etcd as host
// processes that `k0s controller` supervises, not as pods, so the chart's
// Services select nothing and KubeSchedulerDown and
// KubeControllerManagerDown fire forever unless their monitoring is off.
// kubeadm keeps the chart defaults.
func TestRenderPrometheusValuesK0sControlPlane(t *testing.T) {
	for _, tc := range []struct {
		name, distribution string
		off                bool
	}{
		{"k0s", DistributionK0s, true},
		{"empty is k0s", "", true},
		{"kubeadm keeps the chart defaults", DistributionKubeadm, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := renderPrometheusValues(State{ClusterDistribution: tc.distribution})
			for _, component := range []string{"kubeScheduler", "kubeControllerManager", "kubeEtcd"} {
				got, ok := valueAt(t, values, component, "enabled")
				switch {
				case tc.off && got != false:
					t.Errorf("%s.enabled = %v, want false", component, got)
				case !tc.off && ok:
					t.Errorf("%s.enabled = %v, want it unset (chart default)", component, got)
				}
			}
		})
	}
}
