package platform

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// kuredCommand returns the kured container's command from the kured
// manifest.
func kuredCommand(t *testing.T, manifest string) []string {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader([]byte(manifest)))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name    string   `yaml:"name"`
							Command []string `yaml:"command"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("kured manifest does not parse: %v\n%s", err, manifest)
		}
		if doc.Kind != "DaemonSet" {
			continue
		}
		for _, c := range doc.Spec.Template.Spec.Containers {
			if c.Name == "kured" {
				return c.Command
			}
		}
	}
	t.Fatalf("no kured container in the kured manifest:\n%s", manifest)
	return nil
}

// B19: kured 1.23 counts every firing alert as a reboot blocker unless
// --alert-filter-regexp names alerts to ignore, and kube-prometheus-stack's
// Watchdog always fires, so with Prometheus monitoring kured never rebooted
// a node. The filter must ignore Watchdog, InfoInhibitor and RebootRequired
// and nothing else; --alert-filter-match-only would invert it.
func TestRenderKuredAlertFilter(t *testing.T) {
	cmd := kuredCommand(t, renderKuredManifest(State{Monitoring: MonitoringPrometheus}, KuredConfig{}))
	if slices.Contains(cmd, "--alert-filter-match-only") {
		t.Errorf("kured command has --alert-filter-match-only, which turns the ignore filter into an allow list: %q", cmd)
	}
	if !slices.Contains(cmd, "--alert-firing-only") {
		t.Errorf("kured command lacks --alert-firing-only: %q", cmd)
	}
	var filter *regexp.Regexp
	for _, arg := range cmd {
		if v, ok := strings.CutPrefix(arg, "--alert-filter-regexp="); ok {
			re, err := regexp.Compile(v)
			if err != nil {
				t.Fatalf("--alert-filter-regexp %q: %v", v, err)
			}
			filter = re
		}
	}
	if filter == nil {
		t.Fatalf("kured command has no --alert-filter-regexp, so every firing alert, Watchdog included, blocks reboots: %q", cmd)
	}
	for _, name := range []string{"Watchdog", "InfoInhibitor", "RebootRequired"} {
		if !filter.MatchString(name) {
			t.Errorf("--alert-filter-regexp does not ignore %s", name)
		}
	}
	for _, name := range []string{"KubeNodeNotReady", "WatchdogX", "TargetDown"} {
		if filter.MatchString(name) {
			t.Errorf("--alert-filter-regexp ignores %s, which must block reboots", name)
		}
	}

	// Without Prometheus, kured gets no Prometheus flags at all.
	for _, arg := range kuredCommand(t, renderKuredManifest(State{}, KuredConfig{})) {
		if strings.HasPrefix(arg, "--prometheus-url") || strings.HasPrefix(arg, "--alert-") {
			t.Errorf("kured without Prometheus has %s", arg)
		}
	}
}
