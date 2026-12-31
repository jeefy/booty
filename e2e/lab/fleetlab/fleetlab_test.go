package fleetlab

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/pkg/fleet"
)

const fixture = "../testdata/fleet/bluefin.yaml"

func loadFixture(t *testing.T) fleet.Fleet {
	t.Helper()
	f, err := LoadFleet(fixture)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLoadFleetFixture(t *testing.T) {
	f := loadFixture(t)
	if err := CheckLabFleet(f, infra.WSImage("v1")); err != nil {
		t.Fatalf("CheckLabFleet(%s): %v", fixture, err)
	}
}

func TestReleaseFileInContainerfile(t *testing.T) {
	data, err := os.ReadFile("../../../hack/lab/ws/Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range infra.WSTags {
		if want := "echo " + tag + " > " + ReleaseFile; !strings.Contains(string(data), want) {
			t.Errorf("Containerfile lacks %q", want)
		}
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadFleetStrict(t *testing.T) {
	base, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, content, want string
	}{
		{"unknown field", strings.Replace(string(base), "  selector:", "  selecter: {}\n  selector:", 1), "unknown field"},
		{"two documents", string(base) + "---\nkind: Fleet\n", "exactly one YAML document"},
		{"bad threshold", strings.Replace(string(base), `successThreshold: "100%"`, `successThreshold: "150%"`, 1), "between 0% and 100%"},
		{"not YAML", "spec: [", "fleet.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFleet(writeFile(t, tc.content))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadFleet: %v, want an error containing %q", err, tc.want)
			}
		})
	}
	if _, err := LoadFleet(filepath.Join(t.TempDir(), "missing.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadFleet(missing) = %v, want ErrNotExist", err)
	}
}

func TestCheckLabFleetRejects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f *fleet.Fleet)
		want   string
	}{
		{"batch threshold", func(f *fleet.Fleet) {
			f.Spec.RolloutPolicy.DeviceSelection.Sequence[0].SuccessThreshold = "50%"
		}, "(F2)"},
		{"fleet threshold", func(f *fleet.Fleet) { f.Spec.RolloutPolicy.SuccessThreshold = "90%" }, "fleet successThreshold"},
		{"selector", func(f *fleet.Fleet) { f.Spec.Selector.MatchLabels = map[string]string{"site": "home"} }, "selector"},
		{"canary", func(f *fleet.Fleet) { f.Spec.RolloutPolicy.DeviceSelection.Sequence[0].Selector = nil }, "first batch"},
		{"image", func(f *fleet.Fleet) { f.Spec.Template.SetOSImage(infra.WSImage("v2")) }, "os image"},
		{"name", func(f *fleet.Fleet) { f.Metadata.Name = "other" }, "name"},
		{"status", func(f *fleet.Fleet) { f.Status = &fleet.FleetStatus{} }, "status"},
		{"no policy", func(f *fleet.Fleet) { f.Spec.RolloutPolicy = nil }, "deviceSelection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := loadFixture(t)
			tc.mutate(&f)
			if err := CheckLabFleet(f, infra.WSImage("v1")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckLabFleet: %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestManifest(t *testing.T) {
	f := loadFixture(t)
	raw, err := Manifest(f, infra.WSImage("v2"), "0%")
	if err != nil {
		t.Fatal(err)
	}
	var m fleet.Fleet
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if got := m.Spec.Template.OSImage(); got != infra.WSImage("v2") {
		t.Errorf("image = %s, want %s", got, infra.WSImage("v2"))
	}
	if got := m.Spec.RolloutPolicy.SuccessThreshold; got != "0%" {
		t.Errorf("threshold = %s, want 0%%", got)
	}
	if err := CheckLabFleet(m, infra.WSImage("v2")); err == nil || !strings.Contains(err.Error(), "fleet successThreshold") {
		t.Errorf("CheckLabFleet(manifest) = %v, want only the threshold to differ", err)
	}
	if strings.Contains(string(raw), `"status"`) || strings.Contains(string(raw), "resourceVersion") {
		t.Errorf("manifest carries status or resourceVersion: %s", raw)
	}
	if err := CheckLabFleet(f, infra.WSImage("v1")); err != nil {
		t.Errorf("Manifest changed its input: %v", err)
	}
	if _, err := Manifest(f, infra.WSImage("v2"), "lots"); !errors.Is(err, fleet.ErrInvalidFleet) {
		t.Errorf("Manifest(threshold lots) = %v, want ErrInvalidFleet", err)
	}
	f.Spec.RolloutPolicy = nil
	if _, err := Manifest(f, infra.WSImage("v2"), "100%"); err == nil {
		t.Error("Manifest without a rollout policy succeeded")
	}
}

func TestFindFleet(t *testing.T) {
	raw := []byte(`{"items":[{"apiVersion":"flightctl.io/v1beta1","kind":"Fleet","metadata":{"name":"probe"},"spec":{"template":{"spec":{}}},"managedBy":"","osImage":""},
{"apiVersion":"flightctl.io/v1beta1","kind":"Fleet","metadata":{"name":"bluefin"},"spec":{"rolloutPolicy":{"successThreshold":"100%"},"template":{"spec":{}}},"managedBy":"","osImage":""}]}`)
	f, ok, err := FindFleet(raw, FleetName)
	if err != nil || !ok || f.Spec.RolloutPolicy.SuccessThreshold != "100%" {
		t.Fatalf("FindFleet = %+v, %v, %v", f, ok, err)
	}
	if _, ok, err := FindFleet(raw, "absent"); ok || err != nil {
		t.Errorf("FindFleet(absent) = %v, %v", ok, err)
	}
	if _, _, err := FindFleet([]byte("<html>"), FleetName); err == nil {
		t.Error("FindFleet accepted HTML")
	}
}

func TestHasLine(t *testing.T) {
	out := "image check: off\ncreated bluefin\n"
	if !HasLine(out, "created bluefin") || HasLine(out, "replaced bluefin") || HasLine(out, "created") {
		t.Errorf("HasLine is wrong on %q", out)
	}
}

// rolloutFleet is the fixture as flightctl's fleet controller annotates it
// mid-rollout.
func rolloutFleet(t *testing.T, reason, tv, deploying, batch, report string) fleet.Fleet {
	t.Helper()
	f := loadFixture(t)
	f.Metadata.Annotations = map[string]string{
		fleet.AnnotationTemplateVersion:          tv,
		fleet.AnnotationDeployingTemplateVersion: deploying,
	}
	if batch != "" {
		f.Metadata.Annotations[fleet.AnnotationBatchNumber] = batch
	}
	if report != "" {
		f.Metadata.Annotations[fleet.AnnotationLastBatchReport] = report
	}
	f.Status = &fleet.FleetStatus{Conditions: []fleet.Condition{{Type: fleet.ConditionRolloutInProgress, Status: "True", Reason: reason}}}
	return f
}

func device(name, rendered string, labels map[string]string) fleet.Device {
	return fleet.Device{
		Metadata: fleet.Meta{Name: name, Labels: labels, Annotations: map[string]string{fleet.AnnotationDeviceRenderedTemplateVersion: rendered}},
		Status:   &fleet.DeviceStatus{Updated: fleet.StatusInfo{Status: "UpToDate"}},
	}
}

var (
	canaryLabels = map[string]string{"fleet": FleetName, "ring": "canary"}
	finalLabels  = map[string]string{"fleet": FleetName}
)

func TestRolloutFromPkgFleet(t *testing.T) {
	// Between batches: ws1 (canary) runs bluefin-2, ws2 still bluefin-1.
	between := fleet.Rollout(rolloutFleet(t, fleet.RolloutActive, "bluefin-2", "bluefin-2", "1", ""),
		[]fleet.Device{device("ws1", "bluefin-2", canaryLabels), device("ws2", "bluefin-1", finalLabels)})
	if err := CheckPlan(between, Threshold); err != nil {
		t.Errorf("CheckPlan: %v", err)
	}
	if !PerBatch(between) || Finished(between) {
		t.Errorf("between batches: PerBatch %v Finished %v, want true false: %s", PerBatch(between), Finished(between), Summary(between))
	}
	if err := Converged(between, "bluefin-1", 2); err == nil {
		t.Error("Converged between batches")
	}

	done := fleet.Rollout(rolloutFleet(t, fleet.RolloutInactive, "bluefin-2", "bluefin-2", "1", ""),
		[]fleet.Device{device("ws1", "bluefin-2", canaryLabels), device("ws2", "bluefin-2", finalLabels)})
	if err := Converged(done, "bluefin-1", 2); err != nil {
		t.Errorf("Converged: %v", err)
	}
	if err := Converged(done, "", 2); err != nil {
		t.Errorf("Converged(any): %v", err)
	}
	if err := Converged(done, "bluefin-2", 2); err == nil {
		t.Error("Converged on the old template version")
	}
	if err := UpToDate(done, 1); err == nil {
		t.Error("UpToDate(1) with 2 devices")
	}
	if PerBatch(done) {
		t.Error("PerBatch on a finished rollout")
	}

	report := `{"batchName":"batch 1","successPercentage":0,"total":1,"successful":0,"failed":1,"timedOut":0}`
	stuck := fleet.Rollout(rolloutFleet(t, fleet.RolloutSuspended, "bluefin-3", "bluefin-3", "0", report),
		[]fleet.Device{device("ws1", "bluefin-2", canaryLabels), device("ws2", "bluefin-2", finalLabels)})
	if err := Suspended(stuck, "bluefin-2"); err != nil {
		t.Errorf("Suspended: %v (%s)", err, Summary(stuck))
	}
	if err := Suspended(stuck, "bluefin-3"); err == nil {
		t.Error("Suspended on the old template version")
	}
	if err := Suspended(done, "bluefin-1"); err == nil {
		t.Error("Suspended on a finished rollout")
	}

	// A batch-level threshold makes the rollout one Booty cannot resume (F2).
	f := rolloutFleet(t, fleet.RolloutSuspended, "bluefin-3", "bluefin-3", "0", report)
	f.Spec.RolloutPolicy.DeviceSelection.Sequence[0].SuccessThreshold = "100%"
	if err := Suspended(fleet.Rollout(f, nil), "bluefin-2"); err == nil || !strings.Contains(err.Error(), "cannot be resumed") {
		t.Errorf("Suspended with a batch threshold = %v", err)
	}

	full := `{"batchName":"batch 1","successPercentage":100,"total":1,"successful":1,"failed":0,"timedOut":0}`
	if err := Suspended(fleet.Rollout(rolloutFleet(t, fleet.RolloutSuspended, "bluefin-3", "bluefin-3", "0", full), nil), "bluefin-2"); err == nil {
		t.Error("Suspended accepted a batch at 100%")
	}
}

func TestCheckPlanRejects(t *testing.T) {
	rs := fleet.Rollout(rolloutFleet(t, fleet.RolloutInactive, "bluefin-1", "bluefin-1", "", ""), nil)
	if err := CheckPlan(rs, "90%"); err == nil {
		t.Error("CheckPlan accepted the wrong threshold")
	}
	rs.Batches = rs.Batches[:1]
	if err := CheckPlan(rs, Threshold); err == nil {
		t.Error("CheckPlan accepted one batch")
	}
}

func TestParseRollout(t *testing.T) {
	rs := fleet.Rollout(rolloutFleet(t, fleet.RolloutActive, "bluefin-2", "bluefin-2", "0", ""), nil)
	raw, err := json.Marshal(rs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseRollout(raw)
	if err != nil || Summary(got) != Summary(rs) {
		t.Fatalf("ParseRollout = %s, %v; want %s", Summary(got), err, Summary(rs))
	}
	if !strings.Contains(Summary(got), "Active version bluefin-2") || !strings.Contains(Summary(got), "batch 1 Active 0/0") {
		t.Errorf("Summary = %s", Summary(got))
	}
	if _, err := ParseRollout([]byte("nope")); err == nil {
		t.Error("ParseRollout accepted garbage")
	}
}

const versionsOut = `NAME       AGE  IMAGE
bluefin-3  4m   10.77.0.1:5000/booty-lab-ws:v3-bad
bluefin-2  50m  10.77.0.1:5000/booty-lab-ws:v2
bluefin-1  2h   10.77.0.1:5000/booty-lab-ws:v1
`

func TestVersions(t *testing.T) {
	rows, err := ParseVersions(versionsOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0] != (VersionRow{"bluefin-3", "4m", infra.WSImage("v3-bad")}) {
		t.Fatalf("rows = %+v", rows)
	}
	if tv, err := RollbackTarget(rows, infra.WSImage("v1"), "bluefin-3"); err != nil || tv != "bluefin-1" {
		t.Errorf("RollbackTarget(v1) = %q, %v", tv, err)
	}
	if _, err := RollbackTarget(rows, infra.WSImage("v3-bad"), "bluefin-3"); err == nil {
		t.Error("RollbackTarget returned the current version")
	}
	for _, bad := range []string{"", "NAME IMAGE\nx y\n", "NAME AGE IMAGE\nbluefin-1 2h\n"} {
		if _, err := ParseVersions(bad); err == nil {
			t.Errorf("ParseVersions(%q) succeeded", bad)
		}
	}
}

func TestPodsReady(t *testing.T) {
	pods := func(items string) []byte { return []byte(`{"items":[` + items + `]}`) }
	ready := `{"metadata":{"name":"api"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}`
	done := `{"metadata":{"name":"migrate"},"status":{"phase":"Succeeded","conditions":[{"type":"Ready","status":"False"}]}}`
	waiting := `{"metadata":{"name":"db"},"status":{"phase":"Pending","conditions":[{"type":"Ready","status":"False"}]}}`
	retried := `{"metadata":{"name":"migrate-1","ownerReferences":[{"kind":"Job"}]},"status":{"phase":"Failed"}}`
	crashed := `{"metadata":{"name":"worker","ownerReferences":[{"kind":"ReplicaSet"}]},"status":{"phase":"Failed"}}`
	if err := PodsReady(pods(ready + "," + done + "," + retried)); err != nil {
		t.Errorf("PodsReady: %v", err)
	}
	if err := PodsReady(pods(ready + "," + crashed)); err == nil || !strings.Contains(err.Error(), "worker (Failed)") {
		t.Errorf("PodsReady(crashed) = %v", err)
	}
	if err := PodsReady(pods(ready + "," + waiting)); err == nil || !strings.Contains(err.Error(), "db (Pending)") {
		t.Errorf("PodsReady(waiting) = %v", err)
	}
	if err := PodsReady(pods("")); err == nil {
		t.Error("PodsReady accepted no pods")
	}
}

func TestCountEvicted(t *testing.T) {
	out := `node/node2 cordoned
evicting pod monitoring/prometheus-0
evicting pod kube-system/coredns-1
pod/prometheus-0 evicted
pod/coredns-1 evicted
node/node2 drained
`
	if n := CountEvicted(out); n != 2 {
		t.Errorf("CountEvicted = %d, want 2", n)
	}
}

func TestWaveBMemory(t *testing.T) {
	if WaveBMinMemBytes != 17<<29 {
		t.Errorf("WaveBMinMemBytes = %d, want 8.5 GiB, the memory of ws1 and ws2", WaveBMinMemBytes)
	}
	if err := CheckWaveBMemory(WaveBMinMemBytes); err != nil {
		t.Errorf("CheckWaveBMemory(minimum) = %v", err)
	}
	err := CheckWaveBMemory(8 << 30)
	if err == nil || !strings.Contains(err.Error(), "8.0 GiB") || !strings.Contains(err.Error(), "8.5 GiB") {
		t.Errorf("CheckWaveBMemory(8 GiB) = %v", err)
	}
}
