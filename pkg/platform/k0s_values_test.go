package platform

import (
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
	for _, key := range path {
		m, ok := doc.(map[string]any)
		if !ok {
			return nil, false
		}
		if doc, ok = m[key]; !ok {
			return nil, false
		}
	}
	return doc, true
}

// B5: on k0s the Spegel chart must mount k0s's containerd socket and content
// store, not stock containerd's; kubeadm keeps the chart defaults. An empty
// distribution is k0s, as in State.KubeletDir.
func TestRenderSpegelValuesK0sPaths(t *testing.T) {
	for _, tc := range []struct {
		name, distribution, sock, content string
	}{
		{"k0s", DistributionK0s, "/run/k0s/containerd.sock", "/var/lib/k0s/containerd/io.containerd.content.v1.content"},
		{"empty is k0s", "", "/run/k0s/containerd.sock", "/var/lib/k0s/containerd/io.containerd.content.v1.content"},
		{"kubeadm keeps the chart defaults", DistributionKubeadm, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{ClusterDistribution: tc.distribution}
			values := renderSpegelValues(st, st.Addons.Spegel)
			for key, want := range map[string]string{"containerdSock": tc.sock, "containerdContentPath": tc.content} {
				got, ok := valueAt(t, values, "spegel", key)
				switch {
				case want == "" && ok:
					t.Errorf("spegel.%s = %v, want it unset (chart default)", key, got)
				case want != "" && got != want:
					t.Errorf("spegel.%s = %v, want %q", key, got, want)
				}
			}
			if got, ok := valueAt(t, values, "spegel", "containerdRegistryConfigPath"); ok {
				t.Errorf("spegel.containerdRegistryConfigPath = %v, want it unset: containerd's default config_path already reads /etc/containerd/certs.d", got)
			}
		})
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
}

// B18: k0s runs the scheduler, the controller-manager and etcd inside its
// controller, with nothing kube-prometheus-stack can scrape, so
// KubeSchedulerDown and KubeControllerManagerDown fire forever unless their
// monitoring is off. kubeadm keeps the chart defaults.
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
