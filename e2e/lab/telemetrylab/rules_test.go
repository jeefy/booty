package telemetrylab

import (
	"bytes"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/platform"
)

var update = flag.Bool("update", false, "rewrite testdata/promtool/rules.yaml from Booty's rendered PrometheusRule")

const testdataDir = "../testdata/promtool"

// renderedRule is the booty-fleet-telemetry PrometheusRule exactly as Booty
// writes it to the GitOps repo.
func renderedRule(t *testing.T) []byte {
	t.Helper()
	st := platform.State{Addons: platform.AddonsConfig{Initialized: true, Fleet: platform.FleetConfig{Enabled: true, Telemetry: true}}}
	doc, ok := platform.RenderAddonFiles("https://git.example/lab.git", st)["monitoring/rules/fleet-telemetry.yaml"]
	if !ok {
		t.Fatal("Booty renders no monitoring/rules/fleet-telemetry.yaml with fleet telemetry on")
	}
	return doc
}

func golden(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testdataDir, RuleFileName))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRuleFileMatchesGolden(t *testing.T) {
	got, err := RuleFile(renderedRule(t))
	if err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(filepath.Join(testdataDir, RuleFileName), got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := golden(t); !bytes.Equal(got, want) {
		t.Errorf("testdata/promtool/rules.yaml is not the rule Booty renders; run go test ./e2e/lab/telemetrylab -run TestRuleFileMatchesGolden -update and fix the promtool tests\ngot:\n%s", got)
	}
}

// TestRuleFileClusterJSON feeds RuleFile what `kubectl get -o json` prints:
// JSON with server-side metadata.
func TestRuleFileClusterJSON(t *testing.T) {
	var obj map[string]any
	if err := yaml.Unmarshal(renderedRule(t), &obj); err != nil {
		t.Fatal(err)
	}
	meta := obj["metadata"].(map[string]any)
	meta["uid"] = "6c1f8a2e-0000-4000-8000-000000000001"
	meta["resourceVersion"] = "4242"
	meta["generation"] = 1
	meta["annotations"] = map[string]any{"argocd.argoproj.io/tracking-id": "monitoring:monitoring.coreos.com/PrometheusRule:monitoring/booty-fleet-telemetry"}
	doc, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RuleFile(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, golden(t)) {
		t.Errorf("RuleFile(cluster JSON) differs from the golden:\n%s", got)
	}
}

func TestRuleFileRejects(t *testing.T) {
	base := string(renderedRule(t))
	for name, tc := range map[string]struct{ from, to, want string }{
		"other kind":      {"kind: PrometheusRule", "kind: ConfigMap", "want monitoring.coreos.com/v1 PrometheusRule"},
		"other name":      {"name: booty-fleet-telemetry", "name: booty-core-cluster", "want monitoring/booty-fleet-telemetry"},
		"other namespace": {"namespace: monitoring", "namespace: default", "want monitoring/booty-fleet-telemetry"},
		"unknown field":   {"          for: 15m\n", "          for: 15m\n          keep_firing_for: 5m\n", "field keep_firing_for not found"},
		"record and alert": {
			"        - alert: WorkstationStale\n", "        - alert: WorkstationStale\n          record: booty:x\n", "exactly one of record and alert",
		},
		"no groups": {"  groups:\n", "  groups: []\n  unused:\n", "has no groups"},
		"not yaml":  {"apiVersion:", "\tapiVersion:", "prometheus rule:"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(base, tc.from, tc.to, 1)
			if doc == base {
				t.Fatalf("%q is not in the rendered rule", tc.from)
			}
			_, err := RuleFile([]byte(doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("RuleFile() error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadPromtoolTests(t *testing.T) {
	tests, err := LoadPromtoolTests(testdataDir)
	if err != nil {
		t.Fatal(err)
	}
	pt, ok := tests["fleet-telemetry_test.yaml"]
	if !ok {
		t.Fatalf("LoadPromtoolTests() = %v, want fleet-telemetry_test.yaml", slices.Sorted(maps.Keys(tests)))
	}
	if len(pt.Tests) != 6 || pt.EvaluationInterval != "1m" {
		t.Errorf("fleet-telemetry_test.yaml: %d groups, evaluation_interval %q; want 6 and 1m", len(pt.Tests), pt.EvaluationInterval)
	}

	for name, tc := range map[string]struct{ file, want string }{
		"unknown field":    {"rule_files: [rules.yaml]\ntests:\n  - name: x\n    intervall: 1m\n", "field intervall not found"},
		"other rule file":  {"rule_files: [other.yaml]\ntests: []\n", "rule_files must be [rules.yaml]"},
		"two rule files":   {"rule_files: [rules.yaml, rules.yaml]\ntests: []\n", "rule_files must be [rules.yaml]"},
		"no test files":    {"", "no *_test.yaml"},
		"malformed values": {"rule_files: [rules.yaml]\ntests: {}\n", "cannot unmarshal"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, "x_test.yaml"), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := LoadPromtoolTests(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("LoadPromtoolTests() error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestCheckCoverage(t *testing.T) {
	load := func(t *testing.T) map[string]PromtoolTest {
		t.Helper()
		tests, err := LoadPromtoolTests(testdataDir)
		if err != nil {
			t.Fatal(err)
		}
		return tests
	}
	if err := CheckCoverage(golden(t), load(t)); err != nil {
		t.Fatalf("the promtool tests do not cover the rules: %v", err)
	}

	for name, tc := range map[string]struct {
		edit func(pt *PromtoolTest)
		want string
	}{
		"alert never fires": {func(pt *PromtoolTest) {
			for i := range pt.Tests {
				pt.Tests[i].AlertRuleTests = slices.DeleteFunc(pt.Tests[i].AlertRuleTests, func(a AlertRuleTest) bool {
					return a.Alertname == "WorkstationHot" && len(a.ExpAlerts) > 0
				})
			}
		}, "no test where WorkstationHot fires"},
		"alert never quiet": {func(pt *PromtoolTest) {
			for i := range pt.Tests {
				pt.Tests[i].AlertRuleTests = slices.DeleteFunc(pt.Tests[i].AlertRuleTests, func(a AlertRuleTest) bool {
					return a.Alertname == "WorkstationBatteryLow" && len(a.ExpAlerts) == 0
				})
			}
		}, "no test where WorkstationBatteryLow stays quiet"},
		"unknown alert": {func(pt *PromtoolTest) {
			pt.Tests[0].AlertRuleTests = append(pt.Tests[0].AlertRuleTests, AlertRuleTest{EvalTime: "1m", Alertname: "WorkstationGone"})
		}, "unknown alert WorkstationGone"},
		"recording rule untested": {func(pt *PromtoolTest) {
			for i := range pt.Tests {
				pt.Tests[i].PromQLExprTests = nil
			}
		}, "no promql_expr_test for the recording rule booty:workstation_last_report_timestamp"},
	} {
		t.Run(name, func(t *testing.T) {
			tests := load(t)
			pt := tests["fleet-telemetry_test.yaml"]
			tc.edit(&pt)
			tests["fleet-telemetry_test.yaml"] = pt
			err := CheckCoverage(golden(t), tests)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CheckCoverage() error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestPromtoolArgs(t *testing.T) {
	got := PromtoolArgs("/tmp/p7", "docker.io/prom/prometheus:v3.2.1@sha256:abc", "a_test.yaml", "b_test.yaml")
	want := []string{"run", "--rm", "--network=none", "--user", "0:0", "-v", "/tmp/p7:/w:Z", "-w", "/w",
		"--entrypoint", "promtool", "docker.io/prom/prometheus:v3.2.1@sha256:abc", "test", "rules", "a_test.yaml", "b_test.yaml"}
	if !slices.Equal(got, want) {
		t.Errorf("PromtoolArgs() =\n%q\nwant\n%q", got, want)
	}
}
