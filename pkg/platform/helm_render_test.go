package platform

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// helmTemplate renders an upstream chart with Booty's values via the local
// helm binary. It skips when helm is missing, in -short mode, or when the
// chart cannot be fetched (offline), so CI without helm still passes.
func helmTemplate(t *testing.T, release, namespace, chartRef, repo, version, values string, extra ...string) []map[string]any {
	t.Helper()
	if testing.Short() {
		t.Skip("helm render skipped in -short mode")
	}
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	dir := t.TempDir()
	vf := filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(vf, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"template", release, chartRef, "--version", version, "--namespace", namespace, "-f", vf}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	args = append(args, extra...)
	cmd := exec.Command(helm, args...)
	cmd.Env = append(os.Environ(), "HELM_CACHE_HOME="+filepath.Join(dir, "cache"), "HELM_CONFIG_HOME="+filepath.Join(dir, "config"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if strings.Contains(msg, "failed to fetch") || strings.Contains(msg, "dial tcp") || strings.Contains(msg, "no such host") ||
			strings.Contains(msg, "looks like") || strings.Contains(msg, "failed to do request") || strings.Contains(msg, "i/o timeout") {
			t.Skipf("chart unavailable (offline?): %s", strings.TrimSpace(msg))
		}
		t.Fatalf("helm template %s@%s: %v\n%s", chartRef, version, err, msg)
	}
	return decodeYAMLDocs(t, "helm output", &stdout)
}

// decodeYAMLDocs decodes every non-empty document of a multi-document YAML
// stream; name labels a decode error.
func decodeYAMLDocs(t *testing.T, name string, r io.Reader) []map[string]any {
	t.Helper()
	var docs []map[string]any
	dec := yaml.NewDecoder(r)
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding %s: %v", name, err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

// findObject returns the rendered object with the given kind and name.
func findObject(docs []map[string]any, kind, name string) map[string]any {
	for _, d := range docs {
		if d["kind"] != kind {
			continue
		}
		if md, ok := d["metadata"].(map[string]any); ok && md["name"] == name {
			return d
		}
	}
	return nil
}

// servicePorts lists a rendered Service's ports.
func servicePorts(svc map[string]any) []int {
	var out []int
	spec, _ := svc["spec"].(map[string]any)
	ports, _ := spec["ports"].([]any)
	for _, p := range ports {
		if pm, ok := p.(map[string]any); ok {
			if n, ok := pm["port"].(int); ok {
				out = append(out, n)
			}
		}
	}
	return out
}

// containerArgs returns the args of the named container of a rendered
// workload (Deployment, DaemonSet or StatefulSet).
func containerArgs(obj map[string]any, container string) []string {
	spec, _ := obj["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		if cm["name"] != container {
			continue
		}
		raw, _ := cm["args"].([]any)
		out := make([]string, 0, len(raw))
		for _, a := range raw {
			if s, ok := a.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ruleVerbs returns the verbs a rendered (Cluster)Role grants on resource
// in API group.
func ruleVerbs(role map[string]any, group, resource string) []string {
	rules, _ := role["rules"].([]any)
	var out []string
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		groups, _ := rm["apiGroups"].([]any)
		resources, _ := rm["resources"].([]any)
		if !slices.Contains(groups, any(group)) || !slices.Contains(resources, any(resource)) {
			continue
		}
		verbs, _ := rm["verbs"].([]any)
		for _, v := range verbs {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// routeBackend returns the first backendRef (name, port) of a rendered
// Booty route.
func routeBackend(t *testing.T, route []byte) (string, int) {
	t.Helper()
	var r struct {
		Spec struct {
			Rules []struct {
				BackendRefs []struct {
					Name string `yaml:"name"`
					Port int    `yaml:"port"`
				} `yaml:"backendRefs"`
			} `yaml:"rules"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(route, &r); err != nil || len(r.Spec.Rules) == 0 || len(r.Spec.Rules[0].BackendRefs) == 0 {
		t.Fatalf("route has no backend (%v):\n%s", err, route)
	}
	b := r.Spec.Rules[0].BackendRefs[0]
	return b.Name, b.Port
}
