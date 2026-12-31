package zfslab

import (
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// readFixture strict-decodes e2e/lab/testdata/zfs/<name> into a T.
func readFixture[T any](t *testing.T, name string) T {
	t.Helper()
	var v T
	if err := ReadFixture(filepath.Join("..", "testdata", "zfs", name), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func checkType(t *testing.T, name, gotAPI, gotKind, wantKind string) {
	t.Helper()
	if want := zfsv1.GroupVersion.String(); gotAPI != want || gotKind != wantKind {
		t.Errorf("%s: %s %s, want %s %s", name, gotAPI, gotKind, want, wantKind)
	}
}

func TestPhase3PoolFixtures(t *testing.T) {
	tank := readFixture[zfsv1.ZFSPool](t, "pool-tank.yaml")
	checkType(t, "pool-tank.yaml", tank.APIVersion, tank.Kind, "ZFSPool")
	n1 := labenv.Node1
	if tank.Name != "tank" || tank.Spec.PoolName != "tank" || tank.Spec.NodeName != n1.Name {
		t.Errorf("pool-tank.yaml: %s/%s on %s", tank.Name, tank.Spec.PoolName, tank.Spec.NodeName)
	}
	wantTank := []string{ByIDName(n1.Spares[0].Serial), ByIDName(n1.Spares[1].Serial)}
	if len(tank.Spec.Vdevs) != 1 || tank.Spec.Vdevs[0].Layout != "mirror" || !slices.Equal(tank.Spec.Vdevs[0].Devices, wantTank) {
		t.Errorf("pool-tank.yaml vdevs = %+v, want a mirror of %v", tank.Spec.Vdevs, wantTank)
	}

	backup := readFixture[zfsv1.ZFSPool](t, "pool-backup.yaml")
	checkType(t, "pool-backup.yaml", backup.APIVersion, backup.Kind, "ZFSPool")
	n2 := labenv.Node2
	if backup.Spec.NodeName != n2.Name || len(backup.Spec.Vdevs) != 1 ||
		!slices.Equal(backup.Spec.Vdevs[0].Devices, []string{ByIDName(n2.Spares[0].Serial)}) {
		t.Errorf("pool-backup.yaml = %+v, want node2's only spare", backup.Spec)
	}
	if _, err := PoolCreateCLI(backup.Spec); err != nil {
		t.Errorf("pool-backup.yaml: %v", err)
	}
}

func TestPhase3DatasetFixtures(t *testing.T) {
	data := readFixture[zfsv1.ZFSDataset](t, "dataset-data.yaml")
	checkType(t, "dataset-data.yaml", data.APIVersion, data.Kind, "ZFSDataset")
	p := data.Spec.Properties
	if data.Name != "tank-data" || data.Spec.Path != "tank/data" || data.Spec.PoolRef != "tank" || p == nil ||
		p.Compression != "zstd" || p.Recordsize != "1M" || p.Atime != "off" {
		t.Errorf("dataset-data.yaml = %s %+v %+v", data.Name, data.Spec, p)
	}

	secure := readFixture[zfsv1.ZFSDataset](t, "dataset-secure.yaml")
	checkType(t, "dataset-secure.yaml", secure.APIVersion, secure.Kind, "ZFSDataset")
	e := secure.Spec.Encryption
	if secure.Spec.Path != "tank/secure" || e == nil || !e.Enabled || e.KeyProvider != "kubernetes-secret" {
		t.Fatalf("dataset-secure.yaml = %+v", secure.Spec)
	}
	if err := plan.ValidateEncryption(*e); err != nil {
		t.Errorf("dataset-secure.yaml: %v", err)
	}
	if e.KeyRef.SecretName != "lab-secure-key" || e.KeyRef.SecretKey != "key" {
		t.Errorf("dataset-secure.yaml keyRef = %+v", e.KeyRef)
	}
}

func TestPhase3ProtectionFixtures(t *testing.T) {
	pol := readFixture[zfsv1.ZFSSnapshotPolicy](t, "policy-frequent.yaml")
	checkType(t, "policy-frequent.yaml", pol.APIVersion, pol.Kind, "ZFSSnapshotPolicy")
	if pol.Namespace != agent.DefaultNamespace || pol.Spec.FrequentPeriodMinutes != 1 || pol.Spec.Retention.Frequent != 2 ||
		pol.Spec.TargetSelector.NodeName != labenv.Node1.Name || !slices.Equal(pol.Spec.TargetSelector.DatasetPatterns, []string{"tank/data"}) {
		t.Errorf("policy-frequent.yaml = %s/%s %+v", pol.Namespace, pol.Name, pol.Spec)
	}

	good := readFixture[zfsv1.ZFSReplicationPipeline](t, "pipeline-node2.yaml")
	bad := readFixture[zfsv1.ZFSReplicationPipeline](t, "pipeline-node2-bad.yaml")
	for _, p := range []zfsv1.ZFSReplicationPipeline{good, bad} {
		checkType(t, p.Name, p.APIVersion, p.Kind, "ZFSReplicationPipeline")
		s := p.Spec
		if p.Namespace != agent.DefaultNamespace || s.Source.NodeName != labenv.Node1.Name || s.Source.Dataset != "tank/data" ||
			s.Target.NodeName != labenv.Node2.Name || path.Dir(s.Target.Dataset) != "backup" || s.Target.SSH == nil || s.Target.SSH.Host != "" {
			t.Errorf("%s = %+v", p.Name, s)
		}
	}
	if good.Name == bad.Name || good.Spec.Target.Dataset == bad.Spec.Target.Dataset || good.Spec.Target.SSH.SecretName == bad.Spec.Target.SSH.SecretName {
		t.Error("the good and the bad pipeline must differ in name, target dataset and Secret")
	}
	if good.Name != "lab-node2" || good.Spec.Target.SSH.SecretName != "lab-repl-ssh" || bad.Spec.Target.SSH.SecretName != "lab-repl-ssh-bad" {
		t.Errorf("pipeline names: %s %s %s", good.Name, good.Spec.Target.SSH.SecretName, bad.Spec.Target.SSH.SecretName)
	}
}
