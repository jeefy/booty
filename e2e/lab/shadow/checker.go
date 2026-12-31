package shadow

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/e2e/lab/report"
)

// Phase is the report phase of the shadow items. The shadow run is not a
// lab phase; RunInfo.Mode "shadow" tells the reports apart.
const Phase = 0

var checkNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Outcome is what one shadow check found.
type Outcome struct {
	Failures []string
	// Skip, when set and nothing failed, makes the check a skip with this
	// reason.
	Skip string
	// Notes become the report message of a passing check.
	Notes     []string
	Artifacts []string
}

// Failf records a failure.
func (o *Outcome) Failf(format string, args ...any) {
	o.Failures = append(o.Failures, fmt.Sprintf(format, args...))
}

// Notef records a note for the report.
func (o *Outcome) Notef(format string, args ...any) {
	o.Notes = append(o.Notes, fmt.Sprintf(format, args...))
}

// Checker records the TestShadow checks as "shadow/<name>" report items,
// classified through xfail.yaml the way labtest.Item classifies phase items.
type Checker struct {
	Run   *report.Run
	XFail map[string]report.XFail

	mu   sync.Mutex
	seen map[string]bool
}

// NewChecker returns a Checker writing to run.
func NewChecker(run *report.Run, xf map[string]report.XFail) *Checker {
	return &Checker{Run: run, XFail: xf, seen: map[string]bool{}}
}

// Record classifies o, adds it to the report as shadow/<name> and rewrites
// the report.
func (c *Checker) Record(name string, d time.Duration, o Outcome) (report.Item, error) {
	if !checkNameRe.MatchString(name) {
		return report.Item{}, fmt.Errorf("shadow check name %q must match %s", name, checkNameRe)
	}
	id := "shadow/" + name
	c.mu.Lock()
	dup := c.seen[id]
	c.seen[id] = true
	c.mu.Unlock()
	if dup {
		return report.Item{}, fmt.Errorf("duplicate shadow check %s", id)
	}
	failed := len(o.Failures) > 0
	var xf *report.XFail
	if x, ok := c.XFail[id]; ok {
		xf = &x
	}
	it := report.Item{
		ID:              id,
		Phase:           Phase,
		Status:          report.Classify(failed, !failed && o.Skip != "", xf),
		DurationSeconds: d.Seconds(),
		Artifacts:       o.Artifacts,
	}
	switch {
	case failed:
		it.Message = strings.Join(o.Failures, "\n")
	case o.Skip != "":
		it.Message = o.Skip
	default:
		it.Message = strings.Join(o.Notes, "; ")
	}
	if xf != nil {
		it.Defect = xf.Defect
	}
	if it.Status == report.UnexpectedPass {
		it.Message = fmt.Sprintf("passed, but xfail.yaml expects defect %s to break it; delete the entry", xf.Defect)
	}
	c.Run.Add(it)
	return it, c.Run.Write()
}

// Artifact writes data to <run>/artifacts/shadow/<name>/<file> and returns
// the run-relative path for Outcome.Artifacts.
func (c *Checker) Artifact(name, file string, data []byte) (string, error) {
	if file == "" || file == "." || file == ".." || file != filepath.Base(file) {
		return "", fmt.Errorf("artifact name %q must be a plain file name", file)
	}
	rel := path.Join("artifacts", "shadow", name, file)
	abs := filepath.Join(c.Run.Dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	return rel, os.WriteFile(abs, data, 0o600)
}
