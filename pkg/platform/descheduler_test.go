package platform

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// deschedulerEvictorFields are the JSON fields of DefaultEvictorArgs in
// descheduler v0.37.0 (DeschedulerChartVersion), from
// pkg/framework/plugins/defaultevictor/types.go. The descheduler decodes
// each plugin's args strictly (pkg/api/v1alpha2/conversion.go:40,
// EnableStrict): one unknown field and every run exits with an error.
var deschedulerEvictorFields = []string{
	"nodeSelector", "labelSelector", "namespaceLabelSelector", "priorityThreshold",
	"nodeFit", "minReplicas", "minPodAge", "noEvictionPolicy", "podProtections",
	"evictLocalStoragePods", "evictDaemonSetPods", "evictSystemCriticalPods",
	"ignorePvcPods", "ignorePodsWithoutPDB", "evictFailedBarePods",
}

// deschedulerEvictorFields holds one release's fields: a chart bump must
// refresh it, or the allowlist checks the args against a stale struct.
func TestDeschedulerEvictorFieldsMatchChart(t *testing.T) {
	if DeschedulerChartVersion != "0.37.0" {
		t.Fatalf("DeschedulerChartVersion is %s: refresh deschedulerEvictorFields from that release's DefaultEvictorArgs, then this version", DeschedulerChartVersion)
	}
}

// B20: the DefaultEvictor args had namespaceFilter, which descheduler
// v0.37.0 does not know, so its strict decode of each plugin's args failed
// every run (BackoffLimitExceeded) and nothing was ever descheduled.
// Velero's pods stay protected through the supported namespaceLabelSelector.
func TestRenderDeschedulerEvictorArgs(t *testing.T) {
	var values struct {
		Policy struct {
			Profiles []struct {
				PluginConfig []struct {
					Name string         `yaml:"name"`
					Args map[string]any `yaml:"args"`
				} `yaml:"pluginConfig"`
			} `yaml:"profiles"`
		} `yaml:"deschedulerPolicy"`
	}
	out := renderDeschedulerValues(DeschedulerConfig{})
	if err := yaml.Unmarshal([]byte(out), &values); err != nil {
		t.Fatalf("descheduler values do not parse: %v\n%s", err, out)
	}
	var args map[string]any
	for _, p := range values.Policy.Profiles {
		for _, pc := range p.PluginConfig {
			if pc.Name == "DefaultEvictor" {
				args = pc.Args
			}
		}
	}
	if args == nil {
		t.Fatalf("no DefaultEvictor args in the descheduler values:\n%s", out)
	}
	for key := range args {
		if !slices.Contains(deschedulerEvictorFields, key) {
			t.Errorf("DefaultEvictor arg %q is not a DefaultEvictorArgs field in descheduler v0.37.0", key)
		}
	}

	var sel struct {
		MatchExpressions []struct {
			Key      string   `yaml:"key"`
			Operator string   `yaml:"operator"`
			Values   []string `yaml:"values"`
		} `yaml:"matchExpressions"`
	}
	raw, _ := yaml.Marshal(args["namespaceLabelSelector"])
	if err := yaml.Unmarshal(raw, &sel); err != nil {
		t.Fatalf("namespaceLabelSelector: %v", err)
	}
	excluded := false
	for _, e := range sel.MatchExpressions {
		if e.Key == "kubernetes.io/metadata.name" && e.Operator == "NotIn" && slices.Contains(e.Values, "velero") {
			excluded = true
		}
	}
	if !excluded {
		t.Errorf("DefaultEvictor namespaceLabelSelector does not exclude namespace velero: %v", args["namespaceLabelSelector"])
	}
}
