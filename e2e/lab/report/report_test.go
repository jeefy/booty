package report

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestRun(t *testing.T) *Run {
	t.Helper()
	r, err := NewRun(filepath.Join(t.TempDir(), "run"), RunInfo{
		StartedAt: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
		Mode:      "fresh",
		PRSHA:     "1111111",
		LabSHA:    "2222222",
		Versions:  map[string]string{"BLUEFIN_VERSION": "26.12.4748"},
		Images:    map[string]string{"booty": "10.77.0.1:5000/booty:1111111"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunAddItemsFailed(t *testing.T) {
	r := newTestRun(t)
	r.Add(Item{ID: "phase0/a", Phase: 0, Status: Pass})
	r.Add(Item{ID: "phase0/b", Phase: 0, Status: ExpectedFail, Defect: "B5"})
	r.Add(Item{ID: "phase0/c", Phase: 0, Status: Skip})
	if r.Failed() {
		t.Fatal("pass/xfail/skip must not fail the run")
	}
	items := r.Items()
	items[0].Status = Fail
	if r.Failed() {
		t.Fatal("Items() must return a copy")
	}
	r.Add(Item{ID: "phase1/d", Phase: 1, Status: UnexpectedPass, Defect: "A1"})
	if !r.Failed() {
		t.Fatal("unexpected-pass must fail the run")
	}
	r2 := newTestRun(t)
	r2.Add(Item{ID: "phase0/e", Status: Fail})
	if !r2.Failed() {
		t.Fatal("fail must fail the run")
	}
}

func TestWriteJSON(t *testing.T) {
	r := newTestRun(t)
	r.Add(Item{ID: "phase0/a", Phase: 0, Status: Pass, DurationSeconds: 1.5})
	r.Add(Item{ID: "phase1/b", Phase: 1, Status: Fail, Message: "boom", Artifacts: []string{"artifacts/phase1/b/out.txt"}})
	r.Note("drained %s", "node2")
	if err := r.Write(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		RunInfo
		Summary map[Status]int `json:"summary"`
		Items   []Item         `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Mode != "fresh" || doc.PRSHA != "1111111" || doc.LabSHA != "2222222" || doc.FinishedAt.IsZero() {
		t.Fatalf("run info = %+v", doc.RunInfo)
	}
	if len(doc.Notes) != 1 || doc.Notes[0] != "drained node2" {
		t.Fatalf("notes = %q", doc.Notes)
	}
	if doc.Summary[Pass] != 1 || doc.Summary[Fail] != 1 || doc.Summary[ExpectedFail] != 0 || len(doc.Summary) != 5 {
		t.Fatalf("summary = %v", doc.Summary)
	}
	if len(doc.Items) != 2 || doc.Items[1].Message != "boom" || doc.Items[1].Artifacts[0] != "artifacts/phase1/b/out.txt" {
		t.Fatalf("items = %+v", doc.Items)
	}
}

func TestWriteEmptyRunUsesEmptyArrays(t *testing.T) {
	r, err := NewRun(t.TempDir(), RunInfo{Mode: "resumed", From: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Write(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"notes": []`, `"items": []`, `"versions": {}`, `"images": {}`, `"from": 3`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("report.json lacks %s:\n%s", want, data)
		}
	}
}

func TestWriteMarkdown(t *testing.T) {
	r := newTestRun(t)
	r.Add(Item{ID: "phase3/pool-mirror-apply", Phase: 3, Status: Pass, DurationSeconds: 12.34})
	r.Add(Item{ID: "phase1/spegel-healthy", Phase: 1, Status: ExpectedFail, Defect: "B5", Message: "app | Degraded\nsecond line"})
	r.Add(Item{ID: "phase1/envoy-vip", Phase: 1, Status: Fail, Message: strings.Repeat("x", 600), Artifacts: []string{"artifacts/phase1/envoy-vip/svc.json"}})
	r.Note("wave B: node2 drained")
	if err := r.Write(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(data)
	for _, want := range []string{
		"# Booty lab report",
		"**Result: FAIL** (1 of 3 items failed)",
		"| Mode | fresh |",
		"| PR SHA | `1111111` |",
		"| fail | 1 |",
		"## Phase 1",
		"| `phase1/spegel-healthy` | xfail | 0.0s | B5 | app \\| Degraded<br>second line |  |",
		"| `phase1/envoy-vip` | **fail** | 0.0s |  | " + strings.Repeat("x", 500) + "... | [svc.json](artifacts/phase1/envoy-vip/svc.json) |",
		"| `phase3/pool-mirror-apply` | pass | 12.3s |  |  |  |",
		"- wave B: node2 drained",
		"| `BLUEFIN_VERSION` | `26.12.4748` |",
		"| `booty` | `10.77.0.1:5000/booty:1111111` |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("report.md lacks %q\n%s", want, md)
		}
	}
	if strings.Index(md, "## Phase 1") > strings.Index(md, "## Phase 3") {
		t.Error("phases are not in order")
	}
}

func TestRunIsSafeForConcurrentUse(t *testing.T) {
	r := newTestRun(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Add(Item{ID: fmt.Sprintf("phase0/i%d", i), Status: Pass})
			r.Note("note %d", i)
			if err := r.Write(); err != nil {
				t.Error(err)
			}
			_ = r.Failed()
		}()
	}
	wg.Wait()
	if len(r.Items()) != 20 {
		t.Fatalf("%d items", len(r.Items()))
	}
}
