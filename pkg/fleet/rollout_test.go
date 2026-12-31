package fleet

import (
	"errors"
	"strings"
	"testing"
)

func seqFleet() Fleet {
	lim := BatchLimit("1")
	f := Fleet{}
	f.Metadata.Name = "bluefin"
	f.Metadata.Annotations = map[string]string{
		AnnotationTemplateVersion: "v2", AnnotationDeployingTemplateVersion: "v2",
		AnnotationBatchNumber: "0", AnnotationLastBatchReport: `{"batchName":"batch 1","successPercentage":50,"total":2,"successful":1,"failed":1}`,
	}
	f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "a"}}
	f.Spec.RolloutPolicy = &RolloutPolicy{DeviceSelection: &DeviceSelection{Strategy: StrategyBatchSequence, Sequence: []Batch{
		{Selector: &LabelSelector{MatchLabels: map[string]string{"ring": "canary"}}, Limit: &lim},
	}}}
	f.Status = &FleetStatus{Conditions: []Condition{{Type: ConditionRolloutInProgress, Status: "True", Reason: RolloutSuspended}}}
	return f
}

func dev(name, ring, rendered, updated string) Device {
	d := Device{}
	d.Metadata.Name = name
	d.Metadata.Labels = map[string]string{"ring": ring}
	d.Metadata.Annotations = map[string]string{AnnotationDeviceRenderedTemplateVersion: rendered}
	d.Status = &DeviceStatus{}
	d.Status.Updated.Status = updated
	return d
}

func TestRolloutStatusAndResume(t *testing.T) {
	f := seqFleet()
	devs := []Device{dev("a", "canary", "v2", "UpToDate"), dev("b", "canary", "v1", "UpToDate"), dev("c", "stable", "v1", "UpToDate")}
	rs := Rollout(f, devs)
	if rs.State != RolloutSuspended || len(rs.Batches) != 2 || rs.Batches[0].State != BatchSuspended ||
		rs.Batches[0].Matching != 2 || rs.Batches[0].Updated != 1 || rs.Batches[1].Matching != 3 || rs.UpToDate != 1 || !rs.CanResume {
		t.Fatalf("%+v", rs)
	}
	if rs.Batches[0].SuccessThreshold != "90%" {
		t.Fatalf("threshold %s", rs.Batches[0].SuccessThreshold)
	}
	out, err := Resume(f, devs, "")
	if err != nil || out.Spec.RolloutPolicy.SuccessThreshold != "50%" || f.Spec.RolloutPolicy.SuccessThreshold != "" {
		t.Fatalf("resume %v %+v", err, out.Spec.RolloutPolicy)
	}
	if _, err := Resume(f, devs, "60%"); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("over max: %v", err)
	}
	f.Status.Conditions[0].Reason = RolloutActive
	if _, err := Resume(f, devs, ""); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("active: %v", err)
	}
}

func TestRollback(t *testing.T) {
	f := seqFleet()
	tv := TemplateVersion{Status: map[string]any{"os": map[string]any{"image": "old"}, "updatedAt": "x", "conditions": []any{}}}
	tv.Metadata.Name, tv.Spec.Fleet = "v1", "bluefin"
	out, err := Rollback(f, tv)
	if err != nil || out.Spec.Template.OSImage() != "old" || f.Spec.Template.OSImage() != "a" || out.Spec.Template.Spec["updatedAt"] != nil {
		t.Fatalf("%v %+v", err, out.Spec.Template)
	}
	tv.Metadata.Name = "v2"
	if _, err := Rollback(f, tv); err == nil {
		t.Fatal("rollback to current")
	}
}

func TestValidateFleet(t *testing.T) {
	f := seqFleet()
	if err := ValidateFleet(f); err != nil {
		t.Fatal(err)
	}
	bad := BatchLimit("0")
	f.Spec.RolloutPolicy.DeviceSelection.Sequence[0].Limit = &bad
	f.Spec.RolloutPolicy.SuccessThreshold = "120%"
	f.Spec.RolloutPolicy.DefaultUpdateTimeout = "soon"
	err := ValidateFleet(f)
	for _, want := range []string{"limit", "successThreshold", "defaultUpdateTimeout"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s in %v", want, err)
		}
	}
}

func TestBatchLimitJSON(t *testing.T) {
	for in, want := range map[string]string{"5": "5", `"20%"`: `"20%"`} {
		var l BatchLimit
		if err := l.UnmarshalJSON([]byte(in)); err != nil {
			t.Fatal(err)
		}
		b, _ := l.MarshalJSON()
		if string(b) != want {
			t.Fatalf("%s -> %s", in, b)
		}
	}
}

func TestSelectorMatches(t *testing.T) {
	s := &LabelSelector{MatchExpressions: []MatchExpression{{Key: "ring", Operator: "In", Values: []string{"canary"}}, {Key: "gpu", Operator: "DoesNotExist"}}}
	if !s.Matches(map[string]string{"ring": "canary"}) || s.Matches(map[string]string{"ring": "canary", "gpu": "x"}) || s.Matches(nil) {
		t.Fatal("matches")
	}
	if s.String() != "ring in (canary),!gpu" {
		t.Fatal(s.String())
	}
}
