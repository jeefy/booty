package platform

import (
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
	dec := yaml.NewDecoder(strings.NewReader(manifest))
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
	for _, st := range []State{{}, {Monitoring: MonitoringLite}} {
		for _, arg := range kuredCommand(t, renderKuredManifest(st, KuredConfig{})) {
			if strings.HasPrefix(arg, "--prometheus-url") || strings.HasPrefix(arg, "--alert-") {
				t.Errorf("kured with monitoring %q has %s", st.Monitoring, arg)
			}
		}
	}
}

// B17: the kured-uncordon safety-net CronJob ran /bin/sh in a kubectl image
// that has no shell, so it failed every 10 minutes, and kured 1.23 already
// uncordons the nodes it reboots. Booty renders it no more, and prunes the
// file from repos that still have it.
func TestKuredSafetyNetDropped(t *testing.T) {
	const path = "kured/uncordon-safety-net.yaml"
	st := DefaultState(ModeSolo, "192.168.50.10")
	files := RenderAddonFiles("https://git.example/homelab.git", st)
	if _, ok := files[path]; ok {
		t.Errorf("Booty still renders %s", path)
	}
	for p, b := range files {
		if strings.Contains(string(b), "kured-uncordon") {
			t.Errorf("%s still has kured-uncordon", p)
		}
	}
	if !st.Addons.Kured.Enabled {
		t.Fatal("kured is off by default; the prune check needs it on")
	}
	if !slices.Contains(DisabledAddonDeletePaths(st, nil), path) {
		t.Errorf("DisabledAddonDeletePaths with kured on does not prune %s: %q", path, DisabledAddonDeletePaths(st, nil))
	}

	off := st
	off.Addons.Initialized = true
	off.Addons.Kured.Enabled = false
	if !slices.Contains(DisabledAddonDeletePaths(off, nil), path) {
		t.Errorf("DisabledAddonDeletePaths with kured off does not prune %s: %q", path, DisabledAddonDeletePaths(off, nil))
	}
}
