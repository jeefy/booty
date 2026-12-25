package zfslab

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	"github.com/jeefy/booty/pkg/zfs/guard"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

func TestPhase5Fixtures(t *testing.T) {
	g := readFixture[zfsv1.ZFSDataset](t, "dataset-gitops.yaml")
	checkType(t, "dataset-gitops.yaml", g.APIVersion, g.Kind, "ZFSDataset")
	if g.Name != "tank-gitops" || g.Spec.Path != "tank/gitops" || g.Spec.PoolRef != "tank" ||
		g.Spec.NodeName != labenv.Node1.Name || g.Spec.Type != "filesystem" {
		t.Errorf("dataset-gitops.yaml = %s %+v", g.Name, g.Spec)
	}
	ch := readFixture[zfsv1.ZFSDataset](t, "dataset-gitops-change.yaml")
	checkType(t, "dataset-gitops-change.yaml", ch.APIVersion, ch.Kind, "ZFSDataset")
	if ch.Name != g.Name || !reflect.DeepEqual(ch.Spec, g.Spec) || !maps.Equal(ch.Labels, map[string]string{"lab.booty.test/change": "apply"}) {
		t.Errorf("dataset-gitops-change.yaml = %s %v %+v, want tank-gitops with only the label lab.booty.test/change=apply added", ch.Name, ch.Labels, ch.Spec)
	}

	data := readFixture[zfsv1.ZFSDataset](t, "dataset-data.yaml")
	j := readFixture[zfsv1.ZFSJob](t, "job-rollback-wrong-confirm.yaml")
	checkType(t, "job-rollback-wrong-confirm.yaml", j.APIVersion, j.Kind, "ZFSJob")
	if j.Name != "lab-p5-wrong-confirm" || j.Namespace != agent.DefaultNamespace || j.Spec.NodeName != data.Spec.NodeName ||
		j.Spec.TargetRef != (zfsv1.TargetRef{Kind: "ZFSDataset", Name: data.Name}) || j.Spec.DryRun ||
		j.Spec.Parameters["snapshot"] != "lab-p5-a" || j.Spec.Confirm != "tank/wrong" {
		t.Errorf("job-rollback-wrong-confirm.yaml = %s/%s %+v", j.Namespace, j.Name, j.Spec)
	}

	// What the agent renders (runJob, pkg/zfs/agent/jobs.go:194-201) and
	// how its confirmation check refuses the job (jobFindings, jobs.go:341-343).
	target := plan.Target{Kind: "ZFSDataset", Name: data.Spec.Path, Pool: data.Spec.PoolRef}
	p, err := plan.Job(j.Spec, target)
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(p.CLI(), "\n"); first != "zfs rollback tank/data@lab-p5-a" || !p.Destructive {
		t.Errorf("plan = %q destructive %t", p.CLI(), p.Destructive)
	}
	f := guard.Confirm(p.Destructive, j.Spec.Confirm, target.ConfirmName())
	if !f.Blocked() || !strings.Contains(f.String(), `set spec.confirm to "tank/data" to proceed`) {
		t.Errorf("confirm findings = %s", f)
	}
}
