package shadow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/report"
)

func TestChecker(t *testing.T) {
	run, err := report.NewRun(t.TempDir(), report.RunInfo{Mode: "shadow"})
	if err != nil {
		t.Fatal(err)
	}
	ck := NewChecker(run, map[string]report.XFail{
		"shadow/known":  {ID: "shadow/known", Defect: "S1", Reason: "r"},
		"shadow/healed": {ID: "shadow/healed", Defect: "S3", Reason: "r"},
	})
	pass := Outcome{}
	pass.Notef("peak %d MiB", 31)
	broken := Outcome{}
	broken.Failf("auth/notify.token created")
	cases := []struct {
		name   string
		o      Outcome
		status report.Status
		defect string
		msg    string
	}{
		{"ok", pass, report.Pass, "", "peak 31 MiB"},
		{"known", broken, report.ExpectedFail, "S1", "auth/notify.token created"},
		{"healed", pass, report.UnexpectedPass, "S3", "passed, but xfail.yaml expects defect S3 to break it; delete the entry"},
		{"bad", broken, report.Fail, "", "auth/notify.token created"},
		{"later", Outcome{Skip: "netns unavailable"}, report.Skip, "", "netns unavailable"},
	}
	for _, c := range cases {
		it, err := ck.Record(c.name, time.Second, c.o)
		if err != nil {
			t.Fatal(err)
		}
		if it.ID != "shadow/"+c.name || it.Phase != 0 || it.Status != c.status || it.Defect != c.defect || it.Message != c.msg {
			t.Errorf("%s: got %+v", c.name, it)
		}
	}
	if _, err := ck.Record("ok", 0, pass); err == nil {
		t.Error("duplicate check accepted")
	}
	if _, err := ck.Record("Bad/Name", 0, pass); err == nil {
		t.Error("bad name accepted")
	}
	var doc struct {
		Mode  string        `json:"mode"`
		Items []report.Item `json:"items"`
	}
	data, err := os.ReadFile(filepath.Join(run.Dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Mode != "shadow" || len(doc.Items) != len(cases) {
		t.Fatalf("report.json: %v %+v", err, doc)
	}
	if !run.Failed() {
		t.Error("a failed and an unexpected-pass check did not fail the run")
	}
}

func TestCheckerArtifact(t *testing.T) {
	run, err := report.NewRun(t.TempDir(), report.RunInfo{})
	if err != nil {
		t.Fatal(err)
	}
	ck := NewChecker(run, nil)
	rel, err := ck.Artifact("renders-identical", "pr-info.json", []byte("{}"))
	if err != nil || rel != "artifacts/shadow/renders-identical/pr-info.json" {
		t.Fatalf("Artifact = %q, %v", rel, err)
	}
	if data, err := os.ReadFile(filepath.Join(run.Dir, rel)); err != nil || string(data) != "{}" {
		t.Fatalf("artifact content %q %v", data, err)
	}
	for _, bad := range []string{"", "..", "a/b"} {
		if _, err := ck.Artifact("x", bad, nil); err == nil || !strings.Contains(err.Error(), "plain file name") {
			t.Errorf("Artifact(%q) = %v", bad, err)
		}
	}
}
