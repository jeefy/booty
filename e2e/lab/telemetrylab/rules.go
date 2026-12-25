// Package telemetrylab holds the pure helpers of the lab's phase 7
// (workstation telemetry): the PrometheusRule to promtool rule-file
// conversion and the checks on the promtool unit tests, the WorkstationHot
// textfile, and the parsers for node_exporter and `bootyctl fleet health`
// output.
package telemetrylab

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// The PrometheusRule Booty renders for fleet telemetry
// (pkg/platform/telemetry.go renderTelemetryRules).
const (
	RuleName       = "booty-fleet-telemetry"
	RuleNamespace  = "monitoring"
	ruleAPIVersion = "monitoring.coreos.com/v1"
	ruleKind       = "PrometheusRule"
)

// RuleFileName is the rule file the promtool tests load (rule_files).
const RuleFileName = "rules.yaml"

// RuleGroup and Rule are the fields of a PrometheusRule's spec.groups that
// Booty renders. They are also the Prometheus rule-file format, so
// RuleFile can decode one strictly and encode the other.
type RuleGroup struct {
	Name  string `yaml:"name"`
	Rules []Rule `yaml:"rules"`
}

// Rule is one recording or alerting rule.
type Rule struct {
	Record      string            `yaml:"record,omitempty"`
	Alert       string            `yaml:"alert,omitempty"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

// RuleFile turns the booty-fleet-telemetry PrometheusRule, as YAML or as
// the JSON `kubectl get -o json` prints, into a Prometheus rule file. It
// rejects any other object, and any field in spec.groups that Booty does
// not render, so the promtool tests run exactly the rules that are live.
func RuleFile(doc []byte) ([]byte, error) {
	var obj struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
		Spec struct {
			Groups yaml.Node `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(doc, &obj); err != nil {
		return nil, fmt.Errorf("prometheus rule: %w", err)
	}
	if obj.APIVersion != ruleAPIVersion || obj.Kind != ruleKind {
		return nil, fmt.Errorf("prometheus rule: got %s %s, want %s %s", obj.APIVersion, obj.Kind, ruleAPIVersion, ruleKind)
	}
	if obj.Metadata.Name != RuleName || obj.Metadata.Namespace != RuleNamespace {
		return nil, fmt.Errorf("prometheus rule: got %s/%s, want %s/%s", obj.Metadata.Namespace, obj.Metadata.Name, RuleNamespace, RuleName)
	}
	raw, err := yaml.Marshal(&obj.Spec.Groups)
	if err != nil {
		return nil, err
	}
	var groups []RuleGroup
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&groups); err != nil {
		return nil, fmt.Errorf("prometheus rule %s spec.groups: %w", RuleName, err)
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("prometheus rule %s has no groups", RuleName)
	}
	for _, g := range groups {
		if g.Name == "" || len(g.Rules) == 0 {
			return nil, fmt.Errorf("prometheus rule %s: group %q needs a name and rules", RuleName, g.Name)
		}
		for i, r := range g.Rules {
			if (r.Record == "") == (r.Alert == "") || strings.TrimSpace(r.Expr) == "" {
				return nil, fmt.Errorf("prometheus rule %s: group %s rule %d needs an expr and exactly one of record and alert", RuleName, g.Name, i)
			}
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(struct {
		Groups []RuleGroup `yaml:"groups"`
	}{groups}); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// PromtoolTest is a promtool unit-test file (`promtool test rules`), with
// the fields the lab's tests use.
type PromtoolTest struct {
	RuleFiles          []string        `yaml:"rule_files"`
	EvaluationInterval string          `yaml:"evaluation_interval"`
	Tests              []PromtoolGroup `yaml:"tests"`
}

// PromtoolGroup is one test group.
type PromtoolGroup struct {
	Name            string           `yaml:"name"`
	Interval        string           `yaml:"interval"`
	InputSeries     []InputSeries    `yaml:"input_series"`
	AlertRuleTests  []AlertRuleTest  `yaml:"alert_rule_test"`
	PromQLExprTests []PromQLExprTest `yaml:"promql_expr_test"`
}

// InputSeries is one input series in promtool's expanding notation.
type InputSeries struct {
	Series string `yaml:"series"`
	Values string `yaml:"values"`
}

// AlertRuleTest expects exactly ExpAlerts to fire at EvalTime.
type AlertRuleTest struct {
	EvalTime  string     `yaml:"eval_time"`
	Alertname string     `yaml:"alertname"`
	ExpAlerts []ExpAlert `yaml:"exp_alerts"`
}

// ExpAlert is one firing alert.
type ExpAlert struct {
	ExpLabels      map[string]string `yaml:"exp_labels"`
	ExpAnnotations map[string]string `yaml:"exp_annotations"`
}

// PromQLExprTest expects ExpSamples from Expr at EvalTime.
type PromQLExprTest struct {
	Expr       string      `yaml:"expr"`
	EvalTime   string      `yaml:"eval_time"`
	ExpSamples []ExpSample `yaml:"exp_samples"`
}

// ExpSample is one expected sample.
type ExpSample struct {
	Labels string  `yaml:"labels"`
	Value  float64 `yaml:"value"`
}

// LoadPromtoolTests reads every *_test.yaml in dir strictly. Each file must
// load RuleFileName and nothing else. It returns the tests by file name.
func LoadPromtoolTests(dir string) (map[string]PromtoolTest, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.yaml"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no *_test.yaml in %s", dir)
	}
	out := map[string]PromtoolTest{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var pt PromtoolTest
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&pt); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(p), err)
		}
		if !slices.Equal(pt.RuleFiles, []string{RuleFileName}) {
			return nil, fmt.Errorf("%s: rule_files must be [%s], got %v", filepath.Base(p), RuleFileName, pt.RuleFiles)
		}
		out[filepath.Base(p)] = pt
	}
	return out, nil
}

// CheckCoverage returns an error unless the tests cover the rule file: each
// alert has a test where it fires and one where it does not, each
// recording rule has an expression test, and no test names an alert the
// rules do not have.
func CheckCoverage(ruleFile []byte, tests map[string]PromtoolTest) error {
	var rf struct {
		Groups []RuleGroup `yaml:"groups"`
	}
	if err := yaml.Unmarshal(ruleFile, &rf); err != nil {
		return err
	}
	alerts, records := map[string]bool{}, map[string]bool{}
	for _, g := range rf.Groups {
		for _, r := range g.Rules {
			if r.Alert != "" {
				alerts[r.Alert] = true
			} else {
				records[r.Record] = true
			}
		}
	}
	fires, quiet, recorded := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(tests)) {
		for _, g := range tests[name].Tests {
			for _, a := range g.AlertRuleTests {
				if !alerts[a.Alertname] {
					errs = append(errs, fmt.Errorf("%s: test group %q tests unknown alert %s", name, g.Name, a.Alertname))
				}
				if len(a.ExpAlerts) > 0 {
					fires[a.Alertname] = true
				} else {
					quiet[a.Alertname] = true
				}
			}
			for _, e := range g.PromQLExprTests {
				recorded[strings.TrimSpace(e.Expr)] = true
			}
		}
	}
	for _, a := range slices.Sorted(maps.Keys(alerts)) {
		if !fires[a] {
			errs = append(errs, fmt.Errorf("no test where %s fires", a))
		}
		if !quiet[a] {
			errs = append(errs, fmt.Errorf("no test where %s stays quiet", a))
		}
	}
	for _, r := range slices.Sorted(maps.Keys(records)) {
		if !recorded[r] {
			errs = append(errs, fmt.Errorf("no promql_expr_test for the recording rule %s", r))
		}
	}
	return errors.Join(errs...)
}

// PromtoolArgs is the podman argv that runs `promtool test rules` on
// testFiles in dir (which also holds RuleFileName) with the pinned
// PROMTOOL_IMAGE. The image runs as nobody; --user 0:0 maps to the calling
// user under rootless podman, so a 0700 temp dir is readable.
func PromtoolArgs(dir, image string, testFiles ...string) []string {
	args := []string{"run", "--rm", "--network=none", "--user", "0:0", "-v", dir + ":/w:Z", "-w", "/w",
		"--entrypoint", "promtool", image, "test", "rules"}
	return append(args, testFiles...)
}
