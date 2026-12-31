package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/preflight"
	"github.com/jeefy/booty/e2e/lab/report"
	"github.com/jeefy/booty/e2e/lab/vm"
)

// Suite limits.
const (
	lastPhase    = 8
	suiteTimeout = "16h" // spec §5.1
	readyTimeout = 15 * time.Minute
	// prNumber is #104, whose CI status `run` records as phase 9.
	prNumber = "104"
	// zfsCheck is the CI job of the checklist item zfsChecklistItem names.
	zfsCheck = "zfs-integration"
	// zfsChecklistItem is where the checklist asks for zfsCheck. It names
	// the section, not a line, so checklist edits do not make it stale
	// (TestZFSChecklistItem).
	zfsChecklistItem = "checklist section 9 (CI)"
)

// runPlan is what `lab run` was asked to do.
type runPlan struct {
	fresh bool
	from  int // first phase to run
}

// parseRun reads `run --fresh | --from N` (spec §5.1). --from also takes
// "phaseN".
func parseRun(args []string) (runPlan, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fresh := fs.Bool("fresh", false, "")
	from := fs.String("from", "", "")
	if err := parseFlags(fs, args); err != nil {
		return runPlan{}, err
	}
	if *fresh == (*from != "") {
		return runPlan{}, errors.New("run: give exactly one of --fresh or --from N")
	}
	if *fresh {
		return runPlan{fresh: true}, nil
	}
	p, err := strconv.Atoi(strings.TrimPrefix(*from, "phase"))
	if err != nil || p < 1 || p > lastPhase {
		return runPlan{}, fmt.Errorf("run: --from must be 1..%d (phase 0 starts with --fresh), got %q", lastPhase, *from)
	}
	return runPlan{from: p}, nil
}

func init() {
	register("run", "run the suite: --fresh (down, up, phases 0-8) or --from N (restore checkpoint N-1)", func(ctx context.Context, args []string) error {
		plan, err := parseRun(args)
		if err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		return l.run(ctx, plan)
	})
}

func (l *lab) run(ctx context.Context, plan runPlan) error {
	mode := "fresh"
	var notes []string
	if plan.fresh {
		if err := l.down(ctx); err != nil {
			return err
		}
		if _, err := l.up(ctx); err != nil {
			return err
		}
	} else {
		mode = "resumed"
		var err error
		if notes, err = l.resume(ctx, plan.from-1); err != nil {
			return err
		}
	}
	runDir := filepath.Join(l.st.RunsDir(), time.Now().UTC().Format("20060102T150405Z"))
	l.step("suite from phase %d (%s), run dir %s", plan.from, mode, runDir)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	env := l.env
	env.Extra = map[string]string{"LAB": "1"} // TestLab skips without it
	// The disk guard stops the suite and tears the lab down when the state
	// volume runs low (spec §4.1).
	suiteErr := l.diskGuard().run(ctx, func(ctx context.Context) *exec.Cmd {
		cmd := env.Command(ctx, "go", goTestArgs(l.st.Root, runDir, plan.from, mode)...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = l.repo, os.Stdout, os.Stderr
		return cmd
	})
	return l.finish(ctx, runDir, mode, plan.from, append(notes, guardNotes(suiteErr)...), suiteErr)
}

// finish completes the run's report after `go test` returned suiteErr.
// A failure that no item explains goes in first (addSuiteFailure), so the
// report says FAIL even if phase 9 never ends. Then phase 9 runs, and
// notes, followed by #104's CI status, are added after the suite's own.
func (l *lab) finish(ctx context.Context, runDir, mode string, from int, notes []string, suiteErr error) error {
	var recordErr error
	if suiteErr != nil {
		recordErr = addSuiteFailure(runDir, mode, from, suiteErr)
	}
	l.step("phase 9: CI status of #%s", prNumber)
	notes = append(notes, l.ciStatus(ctx, runDir)...)
	if err := errors.Join(recordErr, addNotes(runDir, notes)); err != nil {
		return errors.Join(suiteErr, err)
	}
	if suiteErr != nil {
		return fmt.Errorf("suite: %w (report: %s)", suiteErr, filepath.Join(runDir, "report.md"))
	}
	l.step("report: %s", filepath.Join(runDir, "report.md"))
	return nil
}

// goTestArgs is the `go test` command line for the suite (spec §5.1).
func goTestArgs(state, runDir string, from int, mode string) []string {
	return []string{
		"test", "-tags=lab", "-count=1", "-timeout=" + suiteTimeout, "-v", "-run", "^TestLab$", "./e2e/lab",
		"-args",
		"-lab.state=" + state,
		"-lab.run-dir=" + runDir,
		"-lab.from=" + strconv.Itoa(from),
		"-lab.mode=" + mode,
	}
}

// resume puts checkpoint phase back and returns report notes: services and
// the lab Booty stop, the files are restored, the host side comes up again
// on them (rebuilding the artifacts), the saved VMs start, and when the PR
// SHA moved since the checkpoint the nodes are upgraded in place (spec
// §4.8). It refuses, before restoring anything, a checkpoint whose ws1 and
// ws2 disks overlay another ws-v1.qcow2 than the current one. Its
// preflight needs preflight.DefaultResumeMinDiskBytes free, not a fresh
// run's 100 GiB (spec §4.1).
func (l *lab) resume(ctx context.Context, phase int) ([]string, error) {
	if err := l.preflightDisk(ctx, preflight.DefaultResumeMinDiskBytes); err != nil {
		return nil, err
	}
	man, err := vm.LoadManifest(l.st, phase)
	if err != nil {
		return nil, err
	}
	if err := infra.CheckpointWSBase(l.st, phase, man.Images); err != nil {
		return nil, err
	}
	l.step("restore checkpoint phase %d (%s)", phase, man.CreatedAt.Format(time.RFC3339))
	if err := infra.StopLabBooty(ctx, l.env); err != nil {
		return nil, err
	}
	if err := infra.StopServices(ctx, l.env); err != nil {
		return nil, err
	}
	if _, err := vm.RestoreFiles(ctx, l.env, phase); err != nil {
		return nil, err
	}
	b, err := l.hostSide(ctx)
	if err != nil {
		return nil, err
	}
	l.step("start %s", strings.Join(man.Running, ", "))
	if err := vm.StartRunning(ctx, l.env, man); err != nil {
		return nil, err
	}
	// The VMs booted cold. WaitBooted imports any ZFS pool a node did not
	// import at boot (Z15), before the cluster checks.
	imported, err := vm.WaitBooted(ctx, l.env, man, readyTimeout)
	if err != nil {
		return nil, err
	}
	notes := append([]string{fmt.Sprintf("resumed from checkpoint phase %d taken %s at PR %s", phase, man.CreatedAt.Format(time.RFC3339), man.PRSHA)}, imported...)
	if b.PRSHA == man.PRSHA {
		if note := buildNote(man.Images["booty"], b.Image); note != "" {
			notes = append(notes, note)
		}
		return notes, nil
	}
	l.step("upgrade in place: PR %s -> %s", man.PRSHA, b.PRSHA)
	up, err := infra.UpgradeInPlace(ctx, l.env, b, man.Running)
	if err != nil {
		return nil, err
	}
	if err := vm.WaitReady(ctx, l.env, man, readyTimeout); err != nil {
		return nil, err
	}
	return append(notes, up...), nil
}

// buildNote returns the report note of a resume that keeps the PR SHA but
// not the build: saved is the checkpoint's Booty image (its manifest's
// images["booty"]) and built is the one `up`'s host side just built. Only
// a PR SHA change upgrades the nodes (spec §4.8), so they keep the
// checkpoint's booty, bootyctl and in-cluster image while the lab Booty
// runs the new build. A -dirty tag stays the same when the tree changes,
// so a dirty build always gets the note. It returns "" when both builds
// are the same clean commit.
func buildNote(saved, built string) string {
	const fresh = "only a PR SHA change upgrades them (spec §4.8), so use `run --fresh` to test this build on the nodes"
	switch {
	case saved == "":
		return fmt.Sprintf("resume: the checkpoint does not record its Booty image, so the nodes may run another build than the lab Booty's %s; %s", built, fresh)
	case saved != built:
		return fmt.Sprintf("resume: the nodes keep the checkpoint's build %s (booty, bootyctl and the in-cluster image), but the lab Booty runs %s; %s", saved, built, fresh)
	case strings.HasSuffix(built, "-dirty"):
		return fmt.Sprintf("resume: %s is built from a dirty tree, so the nodes may keep an older booty and bootyctl than the lab Booty; %s", built, fresh)
	}
	return ""
}

// check is one entry of `gh pr checks --json name,state,link`.
type check struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Link  string `json:"link"`
}

// ciStatus records #104's CI checks into <runDir>/ci-checks.json and returns
// them as report notes, after a note that says whether they ran on the PR
// SHA this run built (build.json). gh runs with the user's own environment
// (spec §5.2 phase 9); `gh pr checks` exits non-zero while checks fail
// or are pending, so only unreadable output counts as an error.
func (l *lab) ciStatus(ctx context.Context, runDir string) []string {
	gh := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "gh", args...)
		cmd.Dir = l.repo
		return cmd.Output()
	}
	var head string
	b, err := infra.LoadBuild(l.st)
	if err == nil {
		var out []byte
		out, err = gh("pr", "view", prNumber, "--json", "headRefOid")
		if err == nil {
			head, err = headNote(out, b.PRSHA)
		}
	}
	if err != nil {
		head = fmt.Sprintf("phase9 CI: cannot tell which SHA the checks ran on: %v", err)
	}
	out, runErr := gh("pr", "checks", prNumber, "--json", "name,state,link")
	notes, err := ciNotes(out)
	if err != nil {
		return []string{head, fmt.Sprintf("phase9 CI: status unavailable: %v (gh: %v)", err, runErr)}
	}
	if err := os.WriteFile(filepath.Join(runDir, "ci-checks.json"), out, 0o644); err != nil {
		notes = append(notes, fmt.Sprintf("phase9 CI: could not save ci-checks.json: %v", err))
	}
	return append([]string{head}, notes...)
}

// headNote reads `gh pr view --json headRefOid` and says whether #104's
// head, which its checks ran on, is built, the PR SHA this run tested.
func headNote(out []byte, built string) (string, error) {
	var pr struct {
		HeadRefOid string `json:"headRefOid"`
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return "", err
	}
	if pr.HeadRefOid == "" {
		return "", errors.New("gh pr view returned no headRefOid")
	}
	if pr.HeadRefOid != built {
		return fmt.Sprintf("phase9 CI: STALE: #%s's head is %s, but this run tested PR %s, so these checks do not cover the tested code", prNumber, pr.HeadRefOid, built), nil
	}
	return fmt.Sprintf("phase9 CI: #%s's head is %s, the PR SHA this run tested", prNumber, built), nil
}

// ciNotes turns gh's JSON into one summary note, a note when the
// zfs-integration check (zfsChecklistItem) is missing or did not succeed,
// and one note per check.
func ciNotes(out []byte) ([]string, error) {
	var checks []check
	if err := json.Unmarshal(out, &checks); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, c := range checks {
		counts[c.State]++
	}
	states := make([]string, 0, len(counts))
	for s, n := range counts {
		states = append(states, fmt.Sprintf("%d %s", n, s))
	}
	slices.Sort(states)
	notes := []string{fmt.Sprintf("phase9 CI: #%s has %d checks: %s", prNumber, len(checks), strings.Join(states, ", "))}
	zfs := slices.IndexFunc(checks, func(c check) bool { return c.Name == zfsCheck })
	switch {
	case zfs < 0:
		notes = append(notes, fmt.Sprintf("phase9 CI: %s: MISSING; %s is not met", zfsCheck, zfsChecklistItem))
	case checks[zfs].State != "SUCCESS":
		notes = append(notes, fmt.Sprintf("phase9 CI: %s is %s, not SUCCESS; %s is not met", zfsCheck, checks[zfs].State, zfsChecklistItem))
	}
	for _, c := range checks {
		notes = append(notes, fmt.Sprintf("phase9 CI: %s: %s %s", c.Name, c.State, c.Link))
	}
	return notes, nil
}

// reportDoc is the part of report.json that addNotes carries over.
type reportDoc struct {
	report.RunInfo
	Items []report.Item `json:"items"`
}

// suiteItem is the report id of a failed `go test` that no item explains.
const suiteItem = "suite/go-test"

// addSuiteFailure records that `go test` failed with suiteErr. When a
// fail or unexpected-pass item explains that, it leaves the report alone.
// Otherwise report.md would read PASS, so it adds the failed item
// suite/go-test:
//   - With no report.json, the suite recorded no item: TestLab failed
//     before RunPhases (the package did not build, LoadXFail or the lab
//     SHA failed), or the suite was stopped before its first item ended.
//     The report gets mode and from as its run info, and the item is in
//     phase from.
//   - Otherwise the suite timed out (-timeout), was interrupted or
//     crashed, and lost the item that was running. The item is in the
//     last phase that recorded an item.
func addSuiteFailure(runDir, mode string, from int, suiteErr error) error {
	var doc reportDoc
	data, err := os.ReadFile(filepath.Join(runDir, "report.json"))
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(runDir, "report.json"), err)
		}
	case errors.Is(err, os.ErrNotExist):
		doc.Mode, doc.From = mode, from
	default:
		return err
	}
	failed := report.Item{ID: suiteItem, Phase: from, Status: report.Fail,
		Message: fmt.Sprintf("go test: %v before the suite recorded any item; see the go test log", suiteErr)}
	for _, it := range doc.Items {
		if it.Status == report.Fail || it.Status == report.UnexpectedPass {
			return nil
		}
		failed.Phase = max(failed.Phase, it.Phase)
	}
	if len(doc.Items) > 0 {
		failed.Message = fmt.Sprintf("go test: %v with no failed item: the suite timed out, was interrupted or crashed, so items after the last one listed did not run or were not recorded; see the go test log", suiteErr)
	}
	run, err := report.NewRun(runDir, doc.RunInfo)
	if err != nil {
		return err
	}
	for _, it := range doc.Items {
		run.Add(it)
	}
	run.Add(failed)
	return run.Write()
}

// addNotes appends notes to the run's report and rewrites report.json and
// report.md. Without a report.json (the suite never started) it writes a
// report that holds only the notes.
func addNotes(runDir string, notes []string) error {
	var doc reportDoc
	data, err := os.ReadFile(filepath.Join(runDir, "report.json"))
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(runDir, "report.json"), err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	run, err := report.NewRun(runDir, doc.RunInfo)
	if err != nil {
		return err
	}
	for _, it := range doc.Items {
		run.Add(it)
	}
	for _, n := range notes {
		run.Note("%s", n)
	}
	return run.Write()
}
