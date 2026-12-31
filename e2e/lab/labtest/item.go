package labtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/report"
)

var (
	// itemGrace is how long Item waits, after an item's timeout, for an item
	// that ignores its context before abandoning it.
	itemGrace = time.Minute
	// debugTimeout bounds the debug bundle after a failed phase.
	debugTimeout = 10 * time.Minute

	itemIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	phaseTestRe = regexp.MustCompile(`(?:^|/)phase([0-9]+)$`)
)

// C is an item's handle. Errorf marks the item failed and keeps going;
// Fatalf and Skipf end the item and must be called from the item's own
// goroutine. Calls after the item finished (an abandoned item) are ignored.
type C struct {
	t   *testing.T
	lab *Lab
	id  string
	ctx context.Context

	mu        sync.Mutex
	closed    bool
	failed    bool
	skipped   bool
	msgs      []string
	artifacts []string
}

// Ctx is cancelled when the item's timeout passes.
func (c *C) Ctx() context.Context { return c.ctx }

// Lab returns the lab the item runs in.
func (c *C) Lab() *Lab { return c.lab }

// Logf logs to the item's test.
func (c *C) Logf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.t.Helper()
		c.t.Logf(format, args...)
	}
}

// Errorf records a failure and continues.
func (c *C) Errorf(format string, args ...any) {
	c.record(false, fmt.Sprintf(format, args...))
}

// Fatalf records a failure and ends the item.
func (c *C) Fatalf(format string, args ...any) {
	c.record(false, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

// Skipf records a skip with its reason and ends the item.
func (c *C) Skipf(format string, args ...any) {
	c.record(true, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

// Failed reports whether the item has recorded a failure so far: Errorf,
// Fatalf, or a helper that calls them, such as Artifact. Skipf alone does
// not count. An item that goes on after Errorf checks it before it records
// its pass for the items that need it.
func (c *C) Failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

func (c *C) record(skip bool, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.msgs = append(c.msgs, msg)
	c.t.Helper()
	if skip {
		c.skipped = true
		c.t.Logf("SKIP: %s", msg)
		return
	}
	c.failed = true
	c.t.Logf("ERROR: %s", msg)
}

// Artifact writes data to <run>/artifacts/<item-id>/<name>, lists it in the
// item's report entry and returns its absolute path. name must be a plain
// file name. On error it records a failure and returns "".
func (c *C) Artifact(name string, data []byte) string {
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
		c.Errorf("artifact name %q must be a plain file name", name)
		return ""
	}
	rel := path.Join("artifacts", c.id, name)
	abs := filepath.Join(c.lab.Run.Dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		c.Errorf("artifact %s: %v", name, err)
		return ""
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		c.Errorf("artifact %s: %v", name, err)
		return ""
	}
	c.addArtifacts(rel)
	return abs
}

// addArtifacts lists run-relative paths in the item's report entry.
func (c *C) addArtifacts(rel ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.artifacts = append(c.artifacts, rel...)
	}
}

func (c *C) close() (failed, skipped bool, msgs, artifacts []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.failed, c.skipped, slices.Clone(c.msgs), slices.Clone(c.artifacts)
}

// Item runs fn as the subtest t.Run(id) of the phase subtest t and records it
// in the report as "phase<N>/<id>". The item fails when fn calls
// Errorf/Fatalf, panics or runs past timeout. Its status goes through the
// xfail list, and only Fail and UnexpectedPass fail t, so the other items of
// the phase still run. The report is rewritten after every item.
func (l *Lab) Item(t *testing.T, id string, timeout time.Duration, fn func(c *C)) {
	t.Helper()
	m := phaseTestRe.FindStringSubmatch(t.Name())
	if m == nil {
		t.Errorf("labtest: Item(%q) needs a phase<N> subtest, got %s", id, t.Name())
		return
	}
	if !itemIDRe.MatchString(id) {
		t.Errorf("labtest: item id %q must match %s", id, itemIDRe)
		return
	}
	phase, _ := strconv.Atoi(m[1])
	fullID := fmt.Sprintf("phase%d/%s", phase, id)
	l.mu.Lock()
	dup := l.seen[fullID]
	l.seen[fullID] = true
	l.mu.Unlock()
	if dup {
		t.Errorf("labtest: duplicate item %s", fullID)
		return
	}
	t.Run(id, func(t *testing.T) { l.runItem(t, phase, fullID, timeout, fn) })
}

func (l *Lab) runItem(t *testing.T, phase int, id string, timeout time.Duration, fn func(c *C)) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := &C{t: t, lab: l, id: id, ctx: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				c.Errorf("panic: %v\n%s", r, debug.Stack())
			}
		}()
		fn(c)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(itemGrace):
			c.Errorf("still running %s after the timeout; abandoned", itemGrace)
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		c.Errorf("timed out after %s", timeout)
	}
	failed, skipped, msgs, artifacts := c.close()

	var xf *report.XFail
	if x, ok := l.XFail[id]; ok {
		xf = &x
	}
	it := report.Item{
		ID:              id,
		Phase:           phase,
		Status:          report.Classify(failed, skipped, xf),
		DurationSeconds: time.Since(start).Seconds(),
		Message:         strings.Join(msgs, "\n"),
		Artifacts:       artifacts,
	}
	if xf != nil {
		it.Defect = xf.Defect
	}
	if it.Status == report.UnexpectedPass {
		it.Message = fmt.Sprintf("passed, but xfail.yaml expects defect %s to break it; delete the entry", xf.Defect)
	}
	l.Run.Add(it)
	if err := l.Run.Write(); err != nil {
		t.Logf("labtest: write report: %v", err)
	}
	switch it.Status {
	case report.Fail:
		t.Errorf("%s failed", id)
	case report.UnexpectedPass:
		t.Errorf("%s: %s", id, it.Message)
	case report.ExpectedFail:
		t.Logf("%s: expected failure, defect %s: %s", id, xf.Defect, xf.Reason)
	case report.Skip:
		t.Skip(it.Message)
	}
}

// Phase is one numbered phase of TestLab.
type Phase struct {
	N    int
	Name string
	Run  func(t *testing.T, l *Lab)
}

// RunPhases runs the phases with N >= From in order as t.Run("phase<N>").
// After a passing phase it calls Hooks.Checkpoint. It stops at the first
// failed phase or checkpoint, collecting a debug bundle into
// <run>/debug-phase<N> for a failed phase. A panic in phase code outside an
// item fails the phase. A skipped phase gets no checkpoint. The report is
// rewritten after every phase.
func (l *Lab) RunPhases(t *testing.T, phases []Phase) {
	t.Helper()
	defer func() {
		if err := l.Run.Write(); err != nil {
			t.Errorf("labtest: write report: %v", err)
		}
	}()
	for _, p := range phases {
		if p.N < l.from {
			continue
		}
		name := fmt.Sprintf("phase%d", p.N)
		before := len(l.Run.Items())
		skipped := false
		ok := t.Run(name, func(t *testing.T) {
			defer func() { skipped = t.Skipped() }()
			// A panic in phase code outside an item would otherwise kill the
			// binary before the phase is recorded and the report rewritten.
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("phase %d panicked: %v\n%s", p.N, r, debug.Stack())
				}
			}()
			t.Logf("phase %d: %s", p.N, p.Name)
			p.Run(t, l)
		})
		items := l.Run.Items()[before:]
		itemFailed := slices.ContainsFunc(items, func(it report.Item) bool {
			return it.Status == report.Fail || it.Status == report.UnexpectedPass
		})
		switch {
		case !ok && !itemFailed:
			l.Run.Add(report.Item{ID: name + "/phase", Phase: p.N, Status: report.Fail,
				Message: "the phase failed outside its items; see the go test log"})
		case ok && skipped && len(items) == 0:
			l.Run.Add(report.Item{ID: name + "/phase", Phase: p.N, Status: report.Skip, Message: "phase skipped"})
		}
		if !ok {
			l.collectDebug(t, p.N)
			return
		}
		if !skipped && l.Hooks.Checkpoint != nil {
			start := time.Now()
			if err := l.Hooks.Checkpoint(context.Background(), p.N); err != nil {
				l.Run.Add(report.Item{ID: name + "/checkpoint", Phase: p.N, Status: report.Fail,
					DurationSeconds: time.Since(start).Seconds(), Message: err.Error()})
				t.Errorf("checkpoint after phase %d: %v", p.N, err)
				return
			}
		}
		if err := l.Run.Write(); err != nil {
			t.Errorf("labtest: write report: %v", err)
		}
	}
}

func (l *Lab) collectDebug(t *testing.T, phase int) {
	rel := fmt.Sprintf("debug-phase%d", phase)
	ctx, cancel := context.WithTimeout(context.Background(), debugTimeout)
	defer cancel()
	if err := l.DebugBundle(ctx, filepath.Join(l.Run.Dir, rel)); err != nil {
		t.Logf("debug bundle incomplete: %v", err)
		l.Note("phase %d failed; debug bundle in %s (incomplete, see %s/errors.txt)", phase, rel, rel)
		return
	}
	l.Note("phase %d failed; debug bundle in %s", phase, rel)
}
