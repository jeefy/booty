package platform

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestFleetDBFSGroup checks F14: the bundled PostgreSQL pod runs with
// fsGroup 26, the GID of the chart's PostgreSQL image, so the kubelet
// makes a new volume writable for it on a StorageClass with fsGroupPolicy
// File (zfs-dataset).
func TestFleetDBFSGroup(t *testing.T) {
	values := RenderAddonFiles("http://git/r.git", fleetState())["flightctl/values.yaml"]
	var v struct {
		DB struct {
			Builtin struct {
				FSGroup any `yaml:"fsGroup"`
			} `yaml:"builtin"`
		} `yaml:"db"`
	}
	if err := yaml.Unmarshal(values, &v); err != nil {
		t.Fatal(err)
	}
	if v.DB.Builtin.FSGroup != "26" {
		t.Fatalf("db.builtin.fsGroup = %#v, want the string \"26\" (the chart's schema rejects a number)", v.DB.Builtin.FSGroup)
	}
	docs := helmTemplate(t, "flightctl", FleetNamespace, "oci://quay.io/flightctl/charts/flightctl", "", FleetChartVersion, string(values))
	db := findObject(docs, "Deployment", "flightctl-db")
	if db == nil {
		t.Fatal("the chart renders no Deployment flightctl-db")
	}
	ps := podTemplateSpec(db)
	sc, _ := ps["securityContext"].(map[string]any)
	if sc["fsGroup"] != 26 {
		t.Errorf("flightctl-db pod securityContext = %v, want fsGroup 26", sc)
	}
	// 26 is the UID and GID of this image. A chart bump that changes the
	// image fails here: check the new image's user, then update fsGroup.
	if img := firstImage(ps); !strings.HasPrefix(img, "quay.io/sclorg/postgresql-16-c9s:") {
		t.Errorf("flightctl-db runs %s, not quay.io/sclorg/postgresql-16-c9s: check its GID and update db.builtin.fsGroup", img)
	}
}
