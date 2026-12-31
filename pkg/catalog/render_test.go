package catalog

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRenderAppFilesQuotesNamesAndRoundTripsVersion(t *testing.T) {
	m := &Manager{}
	app := InstalledApp{Name: "true", Namespace: "null", Chart: "c", RepoURL: "https://charts.example", Version: "1.2.3"}
	raw := m.RenderAppFiles(app)["argocd-apps/true.yaml"]
	var doc struct {
		Metadata struct {
			Name       any      `yaml:"name"`
			Finalizers []string `yaml:"finalizers"`
		} `yaml:"metadata"`
		Spec struct {
			Destination struct {
				Namespace any `yaml:"namespace"`
			} `yaml:"destination"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Metadata.Name != "true" || doc.Spec.Destination.Namespace != "null" {
		t.Fatalf("name/namespace not strings: %#v %#v", doc.Metadata.Name, doc.Spec.Destination.Namespace)
	}
	if len(doc.Metadata.Finalizers) != 1 {
		t.Fatalf("finalizers = %v", doc.Metadata.Finalizers)
	}
	if got := chartTargetRevision(raw, "c"); got != "1.2.3" {
		t.Fatalf("chartTargetRevision = %q", got)
	}
	bumped := []byte("spec:\n  sources:\n    - chart: c\n      targetRevision: 2.0.0\n    - ref: values\n")
	if got := chartTargetRevision(bumped, "c"); got != "2.0.0" {
		t.Fatalf("chartTargetRevision(bumped) = %q", got)
	}
}
