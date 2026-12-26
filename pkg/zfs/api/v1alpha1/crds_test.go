package v1alpha1_test

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestCRDsGenerated checks that every kind has a committed CRD with the
// expected group, scope and a structural schema. `make generate-check`
// catches stale output; this catches a missing or hand-broken file.
func TestCRDsGenerated(t *testing.T) {
	want := map[string]string{
		"zfsblockdevices":         "Cluster",
		"zfspools":                "Cluster",
		"zfsdatasets":             "Cluster",
		"zfssnapshotpolicies":     "Namespaced",
		"zfsreplicationpipelines": "Namespaced",
		"zfsjobs":                 "Namespaced",
	}
	for plural, scope := range want {
		path := filepath.Join("..", "..", "..", "platform", "manifests", "zfs", "crds", "storage.bluefin.io_"+plural+".yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (run make generate)", plural, err)
		}
		var crd struct {
			Kind string
			Spec struct {
				Group    string
				Scope    string
				Names    struct{ Plural string }
				Versions []struct {
					Name   string
					Schema struct {
						OpenAPIV3Schema map[string]any `yaml:"openAPIV3Schema"`
					}
				}
			}
		}
		if err := yaml.Unmarshal(b, &crd); err != nil {
			t.Fatalf("%s: %v", plural, err)
		}
		if crd.Kind != "CustomResourceDefinition" || crd.Spec.Group != "storage.bluefin.io" ||
			crd.Spec.Scope != scope || crd.Spec.Names.Plural != plural {
			t.Errorf("%s: got kind=%s group=%s scope=%s plural=%s", plural, crd.Kind, crd.Spec.Group, crd.Spec.Scope, crd.Spec.Names.Plural)
		}
		if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Name != "v1alpha1" || crd.Spec.Versions[0].Schema.OpenAPIV3Schema == nil {
			t.Errorf("%s: want one v1alpha1 version with a schema", plural)
		}
	}
}
