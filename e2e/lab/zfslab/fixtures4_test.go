package zfslab

import (
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func TestPhase4StorageFixtures(t *testing.T) {
	for _, f := range []struct{ file, name, path string }{
		{"dataset-k8s.yaml", "tank-k8s", StorageParent},
		{"dataset-k8s-snapshots.yaml", "tank-k8s-snapshots", StorageSnapshotParent},
	} {
		d := readFixture[zfsv1.ZFSDataset](t, f.file)
		checkType(t, f.file, d.APIVersion, d.Kind, "ZFSDataset")
		if d.Name != f.name || d.Spec.Path != f.path || d.Spec.PoolRef != "tank" || d.Spec.NodeName != labenv.Node1.Name || d.Spec.Type != "filesystem" {
			t.Errorf("%s = %s %+v", f.file, d.Name, d.Spec)
		}
	}
	// The flags phase 4 passes to `bootyctl platform storage` must pass
	// Booty's own validation (pkg/platform/state.go validateStorage).
	a := platform.AddonsConfig{Storage: platform.StorageConfig{
		Enabled: true, ParentDataset: StorageParent, SnapshotParentDataset: StorageSnapshotParent,
		DefaultClass: platform.StorageDefaultDataset, Zvol: true,
	}}
	if err := platform.ValidateAddons(a); err != nil {
		t.Errorf("storage settings: %v", err)
	}
}
