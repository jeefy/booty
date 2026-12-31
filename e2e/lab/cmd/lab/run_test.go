package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/report"
)

func TestParseRun(t *testing.T) {
	for _, c := range []struct {
		args    []string
		want    runPlan
		wantErr string
	}{
		{args: []string{"--fresh"}, want: runPlan{fresh: true}},
		{args: []string{"--from", "3"}, want: runPlan{from: 3}},
		{args: []string{"--from=phase5"}, want: runPlan{from: 5}},
		{args: []string{"--from", "8"}, want: runPlan{from: 8}},
		{args: []string{"--from", "0"}, wantErr: "--from must be 1..8"},
		{args: []string{"--from", "9"}, wantErr: "--from must be 1..8"},
		{args: []string{"--from", "x"}, wantErr: "--from must be 1..8"},
		{args: nil, wantErr: "exactly one of"},
		{args: []string{"--fresh", "--from", "2"}, wantErr: "exactly one of"},
		{args: []string{"--fresh", "extra"}, wantErr: "unexpected arguments"},
		{args: []string{"--bogus"}, wantErr: "flag provided but not defined"},
	} {
		got, err := parseRun(c.args)
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("parseRun(%q) error = %v, want %q", c.args, err, c.wantErr)
			}
		case err != nil:
			t.Errorf("parseRun(%q): %v", c.args, err)
		case got != c.want:
			t.Errorf("parseRun(%q) = %+v, want %+v", c.args, got, c.want)
		}
	}
}

func TestGoTestArgs(t *testing.T) {
	got := goTestArgs("/var/tmp/booty-lab", "/var/tmp/booty-lab/runs/r", 3, "resumed")
	want := []string{
		"test", "-tags=lab", "-count=1", "-timeout=16h", "-v", "-run", "^TestLab$", "./e2e/lab",
		"-args", "-lab.state=/var/tmp/booty-lab", "-lab.run-dir=/var/tmp/booty-lab/runs/r", "-lab.from=3", "-lab.mode=resumed",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("goTestArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestCINotes(t *testing.T) {
	out := []byte(`[{"link":"https://github.com/jeefy/booty/actions/runs/1/job/2","name":"test","state":"SUCCESS"},
{"link":"https://github.com/jeefy/booty/actions/runs/1/job/3","name":"lint","state":"FAILURE"},
{"link":"https://github.com/jeefy/booty/actions/runs/1/job/4","name":"e2e","state":"SUCCESS"}]`)
	got, err := ciNotes(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"phase9 CI: #104 has 3 checks: 1 FAILURE, 2 SUCCESS",
		"phase9 CI: zfs-integration: MISSING; checklist section 9 (CI) is not met",
		"phase9 CI: test: SUCCESS https://github.com/jeefy/booty/actions/runs/1/job/2",
		"phase9 CI: lint: FAILURE https://github.com/jeefy/booty/actions/runs/1/job/3",
		"phase9 CI: e2e: SUCCESS https://github.com/jeefy/booty/actions/runs/1/job/4",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ciNotes =\n%q\nwant\n%q", got, want)
	}
	if _, err := ciNotes([]byte("no pull requests found")); err == nil {
		t.Error("ciNotes accepted non-JSON output")
	}

	// Checklist section 9: a zfs-integration check that did not succeed gets
	// its own note; a successful one only its per-check line.
	for state, wantNote := range map[string]string{
		"FAILURE": "phase9 CI: zfs-integration is FAILURE, not SUCCESS; checklist section 9 (CI) is not met",
		"PENDING": "phase9 CI: zfs-integration is PENDING, not SUCCESS; checklist section 9 (CI) is not met",
		"SUCCESS": "",
	} {
		got, err := ciNotes([]byte(`[{"link":"https://github.com/jeefy/booty/actions/runs/1/job/5","name":"zfs-integration","state":"` + state + `"}]`))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"phase9 CI: #104 has 1 checks: 1 " + state}
		if wantNote != "" {
			want = append(want, wantNote)
		}
		want = append(want, "phase9 CI: zfs-integration: "+state+" https://github.com/jeefy/booty/actions/runs/1/job/5")
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ciNotes with zfs-integration %s =\n%q\nwant\n%q", state, got, want)
		}
	}
}

// TestZFSChecklistItem: the section zfsChecklistItem names exists in the
// checklist and holds the zfs-integration item, so the phase 9 note points
// at the right place after any checklist edit.
func TestZFSChecklistItem(t *testing.T) {
	b, err := os.ReadFile("../../../../docs/verification-checklist.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(b), "\n## 9. CI\n")
	if !ok {
		t.Fatalf("docs/verification-checklist.md has no \"## 9. CI\" section; %s names it", zfsChecklistItem)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	if !strings.Contains(section, "- [ ] The `"+zfsCheck+"` job") {
		t.Errorf("checklist section 9 has no item for the %s job:\n%s", zfsCheck, section)
	}
}

func TestHeadNote(t *testing.T) {
	const built = "0cbd3ea5f1d2c3b4a59687a8b9c0d1e2f3a4b5c6"
	got, err := headNote([]byte(`{"headRefOid":"`+built+`"}`), built)
	if err != nil || got != "phase9 CI: #104's head is "+built+", the PR SHA this run tested" {
		t.Errorf("headNote on the tested head = %q, %v", got, err)
	}
	got, err = headNote([]byte(`{"headRefOid":"1111111111111111111111111111111111111111"}`), built)
	want := "phase9 CI: STALE: #104's head is 1111111111111111111111111111111111111111, but this run tested PR " + built + ", so these checks do not cover the tested code"
	if err != nil || got != want {
		t.Errorf("headNote on another head = %q, %v; want %q", got, err, want)
	}
	for _, out := range []string{"no pull requests found", `{}`} {
		if got, err := headNote([]byte(out), built); err == nil {
			t.Errorf("headNote(%q) = %q, want an error", out, got)
		}
	}
}

func TestBuildNote(t *testing.T) {
	const (
		old   = "10.77.0.1:5000/booty:1111111"
		built = "10.77.0.1:5000/booty:2222222"
		fresh = "only a PR SHA change upgrades them (spec §4.8), so use `run --fresh` to test this build on the nodes"
	)
	if got := buildNote(built, built); got != "" {
		t.Errorf("buildNote on the same clean build = %q, want none", got)
	}
	for _, c := range []struct{ saved, built, want string }{
		{old, built, "resume: the nodes keep the checkpoint's build " + old + " (booty, bootyctl and the in-cluster image), but the lab Booty runs " + built + "; " + fresh},
		{built + "-dirty", built + "-dirty", "resume: " + built + "-dirty is built from a dirty tree, so the nodes may keep an older booty and bootyctl than the lab Booty; " + fresh},
		{"", built, "resume: the checkpoint does not record its Booty image, so the nodes may run another build than the lab Booty's " + built + "; " + fresh},
	} {
		if got := buildNote(c.saved, c.built); got != c.want {
			t.Errorf("buildNote(%q, %q) = %q, want %q", c.saved, c.built, got, c.want)
		}
	}
}

func readReport(t *testing.T, dir string) reportDoc {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc reportDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestAddNotes(t *testing.T) {
	dir := t.TempDir()
	started := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	run, err := report.NewRun(dir, report.RunInfo{StartedAt: started, Mode: "resumed", From: 3, PRSHA: "pr", Notes: []string{"from the suite"}})
	if err != nil {
		t.Fatal(err)
	}
	item := report.Item{ID: "phase3/pool-mirror-apply", Phase: 3, Status: report.Pass, DurationSeconds: 12}
	run.Add(item)
	if err := run.Write(); err != nil {
		t.Fatal(err)
	}

	if err := addNotes(dir, []string{"resumed from checkpoint phase 2", "phase9 CI: #104 has 0 checks: "}); err != nil {
		t.Fatal(err)
	}
	doc := readReport(t, dir)
	if !doc.StartedAt.Equal(started) || doc.Mode != "resumed" || doc.From != 3 || doc.PRSHA != "pr" {
		t.Errorf("run info changed: %+v", doc.RunInfo)
	}
	if !reflect.DeepEqual(doc.Items, []report.Item{item}) {
		t.Errorf("items = %+v", doc.Items)
	}
	wantNotes := []string{"from the suite", "resumed from checkpoint phase 2", "phase9 CI: #104 has 0 checks: "}
	if !reflect.DeepEqual(doc.Notes, wantNotes) {
		t.Errorf("notes = %q", doc.Notes)
	}
	md, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md), "resumed from checkpoint phase 2") {
		t.Errorf("report.md lacks the note:\n%s", md)
	}

	// A suite that never wrote a report still gets one with the notes.
	empty := t.TempDir()
	if err := addNotes(empty, []string{"phase9 CI: status unavailable"}); err != nil {
		t.Fatal(err)
	}
	if doc := readReport(t, empty); !slices.Equal(doc.Notes, []string{"phase9 CI: status unavailable"}) || len(doc.Items) != 0 {
		t.Errorf("report without suite = %+v", doc)
	}
}

func TestDownKeepsCachesAndHistory(t *testing.T) {
	for _, kept := range []string{"ca", "ssh", "bin", "build.json", "checkpoints", "runs", "cache"} {
		if slices.Contains(downItems, kept) {
			t.Errorf("down deletes %s", kept)
		}
	}
	for _, gone := range []string{"vms", "booty-data", "services", "values.json", "minio.json"} {
		if !slices.Contains(downItems, gone) {
			t.Errorf("down keeps %s", gone)
		}
	}
}

// finishLab returns a lab for finish with an empty state dir and no gh on
// PATH, so phase 9 only notes that the CI status is unavailable and never
// reaches GitHub.
func finishLab(t *testing.T) (*lab, *bytes.Buffer) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	var out bytes.Buffer
	return &lab{st: labenv.State{Root: t.TempDir()}, repo: t.TempDir(), out: &out}, &out
}

// writeReport writes a suite's report.json and report.md with items.
func writeReport(t *testing.T, dir string, info report.RunInfo, items ...report.Item) {
	t.Helper()
	run, err := report.NewRun(dir, info)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		run.Add(it)
	}
	if err := run.Write(); err != nil {
		t.Fatal(err)
	}
}

// resultLine returns the **Result** line of dir's report.md.
func resultLine(t *testing.T, dir string) string {
	t.Helper()
	md, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(md)) {
		if strings.HasPrefix(line, "**Result") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("report.md has no Result line:\n%s", md)
	return ""
}

func TestFinishRecordsSuiteFailure(t *testing.T) {
	l, out := finishLab(t)
	ctx := context.Background()
	suiteErr := errors.New("exit status 1")
	wantErr := func(dir string) string {
		return "suite: exit status 1 (report: " + filepath.Join(dir, "report.md") + ")"
	}
	passed := []report.Item{
		{ID: "phase0/a", Phase: 0, Status: report.Pass, DurationSeconds: 3},
		{ID: "phase1/b", Phase: 1, Status: report.ExpectedFail, Defect: "Z2"},
		{ID: "phase1/c", Phase: 1, Status: report.Skip, Message: "needs phase1/b"},
	}

	// The suite never started (TestLab failed before RunPhases), so there
	// is no report.json.
	dir := t.TempDir()
	err := l.finish(ctx, dir, "resumed", 3, []string{"resumed from checkpoint phase 2"}, suiteErr)
	if err == nil || err.Error() != wantErr(dir) {
		t.Errorf("finish after a suite that never started = %v, want %q", err, wantErr(dir))
	}
	if got := resultLine(t, dir); got != "**Result: FAIL** (1 of 1 items failed)" {
		t.Errorf("suite that never started: %s", got)
	}
	doc := readReport(t, dir)
	want := report.Item{ID: "suite/go-test", Phase: 3, Status: report.Fail,
		Message: "go test: exit status 1 before the suite recorded any item; see the go test log"}
	if !reflect.DeepEqual(doc.Items, []report.Item{want}) {
		t.Errorf("suite that never started: items = %+v, want %+v", doc.Items, want)
	}
	if doc.Mode != "resumed" || doc.From != 3 {
		t.Errorf("suite that never started: mode %q, from %d; want resumed, 3", doc.Mode, doc.From)
	}
	if len(doc.Notes) != 3 || doc.Notes[0] != "resumed from checkpoint phase 2" ||
		!strings.HasPrefix(doc.Notes[1], "phase9 CI: cannot tell") || !strings.HasPrefix(doc.Notes[2], "phase9 CI: status unavailable") {
		t.Errorf("suite that never started: notes = %q", doc.Notes)
	}

	// The suite died mid-run (its -timeout, Ctrl-C, a crash) after items
	// that did not fail, and lost the item that was running.
	dir = t.TempDir()
	writeReport(t, dir, report.RunInfo{Mode: "fresh", PRSHA: "pr", Notes: []string{"from the suite"}}, passed...)
	if err := l.finish(ctx, dir, "fresh", 0, nil, suiteErr); err == nil || err.Error() != wantErr(dir) {
		t.Errorf("finish after a suite that died = %v, want %q", err, wantErr(dir))
	}
	if got := resultLine(t, dir); got != "**Result: FAIL** (1 of 4 items failed)" {
		t.Errorf("suite that died after passing items: %s", got)
	}
	doc = readReport(t, dir)
	want = report.Item{ID: "suite/go-test", Phase: 1, Status: report.Fail,
		Message: "go test: exit status 1 with no failed item: the suite timed out, was interrupted or crashed, so items after the last one listed did not run or were not recorded; see the go test log"}
	if !reflect.DeepEqual(doc.Items, append(slices.Clone(passed), want)) {
		t.Errorf("suite that died: items = %+v", doc.Items)
	}
	if doc.Mode != "fresh" || doc.PRSHA != "pr" || len(doc.Notes) != 3 || doc.Notes[0] != "from the suite" {
		t.Errorf("suite that died: run info changed: %+v", doc.RunInfo)
	}

	// A fail or unexpected-pass item already explains the exit status.
	for _, failed := range []report.Status{report.Fail, report.UnexpectedPass} {
		dir = t.TempDir()
		items := append(slices.Clone(passed), report.Item{ID: "phase1/d", Phase: 1, Status: failed})
		writeReport(t, dir, report.RunInfo{Mode: "fresh"}, items...)
		if err := l.finish(ctx, dir, "fresh", 0, nil, suiteErr); err == nil || err.Error() != wantErr(dir) {
			t.Errorf("finish after a %s item = %v, want %q", failed, err, wantErr(dir))
		}
		if got := resultLine(t, dir); got != "**Result: FAIL** (1 of 4 items failed)" {
			t.Errorf("suite with a %s item: %s", failed, got)
		}
		if doc := readReport(t, dir); !reflect.DeepEqual(doc.Items, items) {
			t.Errorf("suite with a %s item: items = %+v, want %+v", failed, doc.Items, items)
		}
	}

	// A suite that passed keeps its PASS and gets no suite item.
	dir = t.TempDir()
	writeReport(t, dir, report.RunInfo{Mode: "fresh"}, passed...)
	out.Reset()
	if err := l.finish(ctx, dir, "fresh", 0, nil, nil); err != nil {
		t.Errorf("finish after a passing suite: %v", err)
	}
	if got := resultLine(t, dir); got != "**Result: PASS** (3 items)" {
		t.Errorf("passing suite: %s", got)
	}
	if doc := readReport(t, dir); !reflect.DeepEqual(doc.Items, passed) || len(doc.Notes) != 2 {
		t.Errorf("passing suite: items = %+v, notes = %q", doc.Items, doc.Notes)
	}
	if want := "==> report: " + filepath.Join(dir, "report.md") + "\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("passing suite: output ends %q, want %q", out.String(), want)
	}
}

func TestFinishFailsOnAnUnreadableReport(t *testing.T) {
	l, _ := finishLab(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := addSuiteFailure(dir, "fresh", 0, errors.New("exit status 1")); err == nil || !strings.HasPrefix(err.Error(), path+": ") {
		t.Errorf("addSuiteFailure on a bad report.json = %v, want an error naming it", err)
	}
	suiteErr := errors.New("exit status 1")
	err := l.finish(context.Background(), dir, "fresh", 0, nil, suiteErr)
	if !errors.Is(err, suiteErr) || !strings.Contains(err.Error(), path+": ") {
		t.Errorf("finish on a bad report.json = %v, want the suite's error and one naming %s", err, path)
	}
}
