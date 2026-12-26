package labtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/report"
)

const helperXFail = `- {id: phase2/known, defect: B5, reason: known defect}
- {id: phase2/fixed, defect: A1, reason: fixed upstream}
`

func item(id string, fn func(c *C)) func(t *testing.T, l *Lab) {
	return func(t *testing.T, l *Lab) { l.Item(t, id, time.Minute, fn) }
}

func pass(*C) {}

// reportLists fails the item unless <run>/report.json on disk already lists
// id. RunPhases rewrites the report after every item and every phase, so a
// run that dies before its deferred final Write still keeps what it did.
func reportLists(id string) func(c *C) {
	return func(c *C) {
		data, err := os.ReadFile(filepath.Join(c.Lab().Run.Dir, "report.json"))
		if err != nil {
			c.Fatalf("mid-run report: %v", err)
		}
		var doc struct {
			Items []report.Item `json:"items"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			c.Fatalf("mid-run report: %v", err)
		}
		if !slices.ContainsFunc(doc.Items, func(it report.Item) bool { return it.ID == id }) {
			c.Errorf("mid-run report.json lacks %s", id)
		}
	}
}

// helperPhases are the phase lists TestHelperRunPhases drives, by scenario.
var helperPhases = map[string][]Phase{
	"mixed": {
		{N: 0, Name: "ok", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "a", time.Minute, func(c *C) { c.Artifact("out.txt", []byte("hello")) })
			l.Item(t, "b", time.Minute, reportLists("phase0/a")) // written after item a
		}},
		{N: 1, Name: "stub", Run: func(t *testing.T, _ *Lab) { t.Skip("not implemented") }},
		{N: 2, Name: "mixed", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "ok", time.Minute, reportLists("phase1/phase")) // written after phase 1, which has no items
			l.Item(t, "fails", time.Minute, func(c *C) { c.Errorf("first"); c.Errorf("second") })
			l.Item(t, "fatal", time.Minute, func(c *C) { c.Fatalf("stop here"); c.Errorf("unreachable") })
			l.Item(t, "known", time.Minute, func(c *C) { c.Fatalf("still broken") })
			l.Item(t, "fixed", time.Minute, pass)
			l.Item(t, "skipped", time.Minute, func(c *C) { c.Skipf("needs TPM2") })
			l.Item(t, "panics", time.Minute, func(*C) { panic("boom") })
			l.Item(t, "slow", 50*time.Millisecond, func(c *C) { <-c.Ctx().Done() })
			l.Item(t, "stuck", 50*time.Millisecond, func(c *C) {
				time.Sleep(500 * time.Millisecond)
				c.Logf("late log")
				c.Errorf("late error")
			})
		}},
		{N: 3, Name: "never", Run: item("never", pass)},
	},
	"outside": {
		{N: 0, Name: "setup", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "a", time.Minute, pass)
			t.Fatal("setup broke")
		}},
		{N: 1, Name: "never", Run: item("never", pass)},
	},
	"panics-outside": {
		{N: 0, Name: "ok", Run: item("a", pass)},
		{N: 1, Name: "setup", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "b", time.Minute, pass)
			panic("setup exploded") // phase code outside any item
		}},
		{N: 2, Name: "never", Run: item("never", pass)},
	},
	"checkpoint-fails": {
		{N: 0, Name: "ok", Run: item("a", pass)},
		{N: 1, Name: "never", Run: item("never", pass)},
	},
	"from": {
		{N: 0, Name: "zero", Run: item("x", pass)},
		{N: 1, Name: "one", Run: item("x", pass)},
		{N: 2, Name: "two", Run: item("x", pass)},
		{N: 3, Name: "three", Run: item("x", pass)},
	},
	"ids": {
		{N: 0, Name: "ids", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "dup", time.Minute, pass)
			l.Item(t, "dup", time.Minute, pass)
			l.Item(t, "Bad_ID", time.Minute, pass)
		}},
	},
	// Each item adds an error only when Failed answers wrongly, so its
	// report message holds its own call's message and nothing else. The
	// deferred checks run after Fatalf and Skipf end the item.
	"failed": {
		{N: 0, Name: "failed", Run: func(t *testing.T, l *Lab) {
			l.Item(t, "clean", time.Minute, func(c *C) {
				if c.Failed() {
					c.Errorf("Failed() = true before any error")
				}
			})
			l.Item(t, "errors", time.Minute, func(c *C) {
				c.Errorf("first")
				if !c.Failed() {
					c.Errorf("Failed() = false after Errorf")
				}
			})
			l.Item(t, "fatal", time.Minute, func(c *C) {
				defer func() {
					if !c.Failed() {
						c.Errorf("Failed() = false after Fatalf")
					}
				}()
				c.Fatalf("stop here")
			})
			l.Item(t, "skipped", time.Minute, func(c *C) {
				defer func() {
					if c.Failed() {
						c.Errorf("Failed() = true after Skipf")
					}
				}()
				c.Skipf("needs TPM2")
			})
		}},
	},
}

// TestHelperRunPhases runs only as a child of TestRunPhases*, which re-run
// the test binary with LABTEST_HELPER set: failing items have to fail a real
// *testing.T, and that must not fail the parent test.
func TestHelperRunPhases(t *testing.T) {
	scenario := os.Getenv("LABTEST_HELPER")
	if scenario == "" {
		t.Skip("helper process for TestRunPhases*")
	}
	root := os.Getenv("LABTEST_ROOT")
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	o := testLabOptions(t, root, helperXFail)
	if from, _ := strconv.Atoi(os.Getenv("LABTEST_FROM")); from > 0 {
		o.Mode, o.From = "resumed", from
	}
	l, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	useFakeTools(t, l, "")
	itemGrace = 100 * time.Millisecond
	l.Hooks.Checkpoint = func(_ context.Context, phase int) error {
		f, err := os.OpenFile(filepath.Join(root, "checkpoints.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(f, phase)
		_ = f.Close()
		if scenario == "checkpoint-fails" {
			return errors.New("disk full")
		}
		return nil
	}
	l.RunPhases(t, helperPhases[scenario])
	time.Sleep(time.Second) // let the abandoned "stuck" item call into C after its test ended
}

type helperResult struct {
	items       map[string]report.Item
	order       []string
	notes       []string
	checkpoints string
	exitErr     error
	root        string
	output      string
}

func runHelper(t *testing.T, scenario string, from int) helperResult {
	t.Helper()
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRunPhases$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), "LABTEST_HELPER="+scenario, "LABTEST_ROOT="+root, "LABTEST_FROM="+strconv.Itoa(from))
	out, exitErr := cmd.CombinedOutput()
	r := helperResult{items: map[string]report.Item{}, exitErr: exitErr, root: root, output: string(out)}
	data, err := os.ReadFile(filepath.Join(root, "run", "report.json"))
	if err != nil {
		t.Fatalf("no report.json: %v\n%s", err, out)
	}
	var doc struct {
		Notes []string      `json:"notes"`
		Items []report.Item `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, it := range doc.Items {
		r.items[it.ID] = it
		r.order = append(r.order, it.ID)
	}
	r.notes = doc.Notes
	cp, _ := os.ReadFile(filepath.Join(root, "checkpoints.txt"))
	r.checkpoints = string(cp)
	return r
}

func (r helperResult) expect(t *testing.T, id string, status report.Status, msg string) report.Item {
	t.Helper()
	it, ok := r.items[id]
	if !ok {
		t.Fatalf("no item %s in %v\n%s", id, r.order, r.output)
	}
	if it.Status != status || !strings.Contains(it.Message, msg) {
		t.Errorf("%s = %s %q, want %s containing %q", id, it.Status, it.Message, status, msg)
	}
	return it
}

func TestRunPhasesClassifiesItemsAndStopsAtFailedPhase(t *testing.T) {
	r := runHelper(t, "mixed", 0)
	if r.exitErr == nil {
		t.Fatal("the helper run should fail")
	}
	a := r.expect(t, "phase0/a", report.Pass, "")
	if len(a.Artifacts) != 1 || a.Artifacts[0] != "artifacts/phase0/a/out.txt" {
		t.Errorf("phase0/a artifacts = %v", a.Artifacts)
	}
	if data, err := os.ReadFile(filepath.Join(r.root, "run", "artifacts", "phase0", "a", "out.txt")); err != nil || string(data) != "hello" {
		t.Errorf("artifact content %q, %v", data, err)
	}
	// phase0/b and phase2/ok pass only if report.json on disk already listed
	// phase0/a and phase1/phase while the run was still going.
	r.expect(t, "phase0/b", report.Pass, "")
	r.expect(t, "phase1/phase", report.Skip, "phase skipped")
	r.expect(t, "phase2/ok", report.Pass, "")
	r.expect(t, "phase2/fails", report.Fail, "first\nsecond")
	if it := r.expect(t, "phase2/fatal", report.Fail, "stop here"); strings.Contains(it.Message, "unreachable") {
		t.Error("code after Fatalf ran")
	}
	if it := r.expect(t, "phase2/known", report.ExpectedFail, "still broken"); it.Defect != "B5" {
		t.Errorf("phase2/known defect = %q", it.Defect)
	}
	if it := r.expect(t, "phase2/fixed", report.UnexpectedPass, "delete the entry"); it.Defect != "A1" {
		t.Errorf("phase2/fixed defect = %q", it.Defect)
	}
	r.expect(t, "phase2/skipped", report.Skip, "needs TPM2")
	r.expect(t, "phase2/panics", report.Fail, "panic: boom")
	r.expect(t, "phase2/slow", report.Fail, "timed out after 50ms")
	if it := r.expect(t, "phase2/stuck", report.Fail, "abandoned"); strings.Contains(it.Message, "late error") {
		t.Error("an abandoned item's late Errorf reached the report")
	}
	if strings.Contains(r.output, "late log") || strings.Contains(r.output, "late error") {
		t.Errorf("late calls into C hit the finished test:\n%s", r.output)
	}
	// Only fail and unexpected-pass fail an item's subtest, and so its phase:
	// an expected failure passes and a skip skips. Phase 2 fails either way,
	// so the report statuses alone do not show this.
	for _, v := range []struct{ item, verdict string }{
		{"phase0/a", "PASS"}, {"phase0/b", "PASS"},
		{"phase2/ok", "PASS"}, {"phase2/known", "PASS"}, {"phase2/skipped", "SKIP"},
		{"phase2/fails", "FAIL"}, {"phase2/fatal", "FAIL"}, {"phase2/fixed", "FAIL"},
		{"phase2/panics", "FAIL"}, {"phase2/slow", "FAIL"}, {"phase2/stuck", "FAIL"},
	} {
		if want := fmt.Sprintf("--- %s: TestHelperRunPhases/%s (", v.verdict, v.item); !strings.Contains(r.output, want) {
			t.Errorf("helper output lacks %q", want)
		}
	}
	if _, ok := r.items["phase3/never"]; ok {
		t.Error("phase 3 ran after phase 2 failed")
	}
	if r.checkpoints != "0\n" {
		t.Errorf("checkpoints = %q, want only phase 0", r.checkpoints)
	}
	var bundleNotes []string
	for _, n := range r.notes {
		if strings.Contains(n, "debug bundle") {
			bundleNotes = append(bundleNotes, n)
		}
	}
	if len(bundleNotes) != 1 || !strings.Contains(bundleNotes[0], "phase 2 failed; debug bundle in debug-phase2") {
		t.Errorf("notes = %q", r.notes)
	}
	if _, err := os.Stat(filepath.Join(r.root, "run", "debug-phase2", "node1-journal.txt")); err != nil {
		t.Errorf("debug bundle missing: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(r.root, "run", "report.md"))
	if err != nil || !strings.Contains(string(md), "**Result: FAIL**") {
		t.Errorf("report.md: %v\n%s", err, md)
	}
}

func TestRunPhasesRecordsFailureOutsideItems(t *testing.T) {
	r := runHelper(t, "outside", 0)
	r.expect(t, "phase0/a", report.Pass, "")
	r.expect(t, "phase0/phase", report.Fail, "outside its items")
	if _, ok := r.items["phase1/never"]; ok || r.checkpoints != "" {
		t.Errorf("ran on after a failed phase: items %v, checkpoints %q", r.order, r.checkpoints)
	}
}

func TestRunPhasesRecordsPanicOutsideItems(t *testing.T) {
	r := runHelper(t, "panics-outside", 0)
	if r.exitErr == nil {
		t.Fatal("the helper run should fail")
	}
	r.expect(t, "phase0/a", report.Pass, "")
	r.expect(t, "phase1/b", report.Pass, "")
	r.expect(t, "phase1/phase", report.Fail, "outside its items")
	if !strings.Contains(r.output, "phase 1 panicked: setup exploded") {
		t.Errorf("the panic is not in the go test log:\n%s", r.output)
	}
	if _, ok := r.items["phase2/never"]; ok || r.checkpoints != "0\n" {
		t.Errorf("ran on after a panicking phase: items %v, checkpoints %q", r.order, r.checkpoints)
	}
	if !slices.ContainsFunc(r.notes, func(n string) bool {
		return strings.Contains(n, "phase 1 failed; debug bundle in debug-phase1")
	}) {
		t.Errorf("notes = %q", r.notes)
	}
	if _, err := os.Stat(filepath.Join(r.root, "run", "debug-phase1", "node1-journal.txt")); err != nil {
		t.Errorf("debug bundle missing: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(r.root, "run", "report.md"))
	if err != nil || !strings.Contains(string(md), "**Result: FAIL**") {
		t.Errorf("report.md: %v\n%s", err, md)
	}
}

func TestRunPhasesStopsOnCheckpointError(t *testing.T) {
	r := runHelper(t, "checkpoint-fails", 0)
	r.expect(t, "phase0/a", report.Pass, "")
	r.expect(t, "phase0/checkpoint", report.Fail, "disk full")
	if _, ok := r.items["phase1/never"]; ok || r.exitErr == nil {
		t.Errorf("ran on after a failed checkpoint: items %v, exit %v", r.order, r.exitErr)
	}
}

func TestRunPhasesStartsAtFrom(t *testing.T) {
	r := runHelper(t, "from", 2)
	if r.exitErr != nil {
		t.Fatalf("helper failed: %v\n%s", r.exitErr, r.output)
	}
	if strings.Join(r.order, ",") != "phase2/x,phase3/x" || r.checkpoints != "2\n3\n" {
		t.Fatalf("items %v, checkpoints %q", r.order, r.checkpoints)
	}
}

func TestItemRejectsBadAndDuplicateIDs(t *testing.T) {
	r := runHelper(t, "ids", 0)
	if strings.Join(r.order, ",") != "phase0/dup,phase0/phase" {
		t.Fatalf("items %v\n%s", r.order, r.output)
	}
	for _, want := range []string{"duplicate item phase0/dup", `item id "Bad_ID"`} {
		if !strings.Contains(r.output, want) {
			t.Errorf("output lacks %q", want)
		}
	}
}

// TestCFailedReportsRecordedFailures checks that Failed is false until the
// item calls Errorf or Fatalf, and that Skipf alone leaves it false. An item
// that goes on after Errorf reads it before it records its pass for need.
func TestCFailedReportsRecordedFailures(t *testing.T) {
	r := runHelper(t, "failed", 0)
	for _, w := range []struct {
		id     string
		status report.Status
		msg    string
	}{
		{"phase0/clean", report.Pass, ""},
		{"phase0/errors", report.Fail, "first"},
		{"phase0/fatal", report.Fail, "stop here"},
		{"phase0/skipped", report.Skip, "needs TPM2"},
	} {
		if it := r.expect(t, w.id, w.status, w.msg); it.Message != w.msg {
			t.Errorf("%s message = %q, want %q", w.id, it.Message, w.msg)
		}
	}
}
