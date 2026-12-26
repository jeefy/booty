package platform

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// ruleExpr returns the expr of alert name in a rendered PrometheusRule.
func ruleExpr(t *testing.T, rule, name string) string {
	t.Helper()
	var doc struct {
		Spec struct {
			Groups []struct {
				Rules []struct {
					Alert string `yaml:"alert"`
					Expr  string `yaml:"expr"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(rule), &doc); err != nil {
		t.Fatalf("rule does not parse: %v\n%s", err, rule)
	}
	for _, g := range doc.Spec.Groups {
		for _, r := range g.Rules {
			if r.Alert == name {
				return r.Expr
			}
		}
	}
	t.Fatalf("no alert %s in:\n%s", name, rule)
	return ""
}

// B21: kube-state-metrics exports no last_successful_time for a CronJob
// that never succeeded, so comparing it with last_schedule_time matched
// nothing, and a CronJob that failed from its first run never alerted.
func TestGitOpsRulesCronJobNeverSucceeded(t *testing.T) {
	expr := ruleExpr(t, renderGitOpsRules(), "CronJobFailedNoRecovery")
	for _, want := range []string{
		"(kube_cronjob_status_last_schedule_time > kube_cronjob_status_last_successful_time and (time() - kube_cronjob_status_last_schedule_time) > 300)",
		" or (kube_cronjob_status_last_schedule_time unless on(namespace, cronjob) kube_cronjob_status_last_successful_time)",
	} {
		if !strings.Contains(expr, want) {
			t.Errorf("CronJobFailedNoRecovery expr lacks %q:\n%s", want, expr)
		}
	}
}
