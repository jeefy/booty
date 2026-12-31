package platform

import (
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// zfsAlertDocRow matches one row of the alert table in docs/zfs.md:
// | `ZFSPoolDegraded` | condition | 5m | critical |
var zfsAlertDocRow = regexp.MustCompile("^\\| `(ZFS[A-Za-z]+)` \\| .+ \\| `?([0-9]+[smhd])`? \\| ([a-z]+) \\|$")

type zfsAlert struct{ For, Severity string }

// renderedZFSAlerts decodes the PrometheusRule in zfs/monitoring.yaml.
func renderedZFSAlerts(t *testing.T) map[string]zfsAlert {
	t.Helper()
	m := RenderZFSFiles("http://g/r.git", "ghcr.io/x/booty:1", State{Monitoring: MonitoringPrometheus})["zfs/monitoring.yaml"]
	if m == nil {
		t.Fatal("zfs/monitoring.yaml not rendered")
	}
	out := map[string]zfsAlert{}
	dec := yaml.NewDecoder(bytes.NewReader(m))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Groups []struct {
					Rules []struct {
						Alert  string            `yaml:"alert"`
						For    string            `yaml:"for"`
						Labels map[string]string `yaml:"labels"`
					} `yaml:"rules"`
				} `yaml:"groups"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decoding zfs/monitoring.yaml: %v", err)
		}
		if doc.Kind != "PrometheusRule" {
			continue
		}
		for _, g := range doc.Spec.Groups {
			for _, r := range g.Rules {
				out[r.Alert] = zfsAlert{For: r.For, Severity: r.Labels["severity"]}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no alert rules in zfs/monitoring.yaml")
	}
	return out
}

// TestZFSAlertDocsMatchRules keeps the alert table in docs/zfs.md in sync
// with the PrometheusRule Booty renders (decision D-Z7).
func TestZFSAlertDocsMatchRules(t *testing.T) {
	rules := renderedZFSAlerts(t)
	doc, err := os.ReadFile("../../docs/zfs.md")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]zfsAlert{}
	for _, line := range strings.Split(string(doc), "\n") {
		if m := zfsAlertDocRow.FindStringSubmatch(line); m != nil {
			rows[m[1]] = zfsAlert{For: m[2], Severity: m[3]}
		}
	}
	names := make([]string, 0, len(rules))
	for name := range rules {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		want := rules[name]
		got, ok := rows[name]
		if !ok {
			t.Errorf("docs/zfs.md has no alert table row for %s (for: %s, severity: %s)", name, want.For, want.Severity)
			continue
		}
		if got != want {
			t.Errorf("docs/zfs.md row for %s says for %s, severity %s; the rule has for %s, severity %s", name, got.For, got.Severity, want.For, want.Severity)
		}
	}
	for name := range rows {
		if _, ok := rules[name]; !ok {
			t.Errorf("docs/zfs.md documents %s, which Booty does not render", name)
		}
	}
}
