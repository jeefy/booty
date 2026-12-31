// Package report holds the lab suite's result model, the xfail list, and the
// report.json and report.md writers.
package report

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Status is the outcome of one item.
type Status string

// Item outcomes. Fail and UnexpectedPass fail the run. The "xfail" status
// is ExpectedFail, because XFail is the name of the entry type.
const (
	Pass           Status = "pass"
	Fail           Status = "fail"
	ExpectedFail   Status = "xfail"
	UnexpectedPass Status = "unexpected-pass"
	Skip           Status = "skip"
)

var statuses = []Status{Pass, Fail, ExpectedFail, UnexpectedPass, Skip}

// Item is one checklist item's result.
type Item struct {
	ID              string   `json:"id"` // "phase3/pool-mirror-apply"
	Phase           int      `json:"phase"`
	Status          Status   `json:"status"`
	DurationSeconds float64  `json:"durationSeconds"`
	Message         string   `json:"message,omitempty"`
	Defect          string   `json:"defect,omitempty"`
	Artifacts       []string `json:"artifacts,omitempty"` // paths relative to the run dir
}

// RunInfo describes the run as a whole.
type RunInfo struct {
	StartedAt  time.Time         `json:"startedAt"`
	FinishedAt time.Time         `json:"finishedAt"`
	Mode       string            `json:"mode"` // "fresh" | "resumed"
	From       int               `json:"from"`
	PRSHA      string            `json:"prSHA"`
	LabSHA     string            `json:"labSHA"`
	Versions   map[string]string `json:"versions"`
	Images     map[string]string `json:"images"`
	Notes      []string          `json:"notes"`
}

// Run collects items and writes the report into Dir. It is safe for
// concurrent use.
type Run struct {
	Dir  string
	Info RunInfo

	mu    sync.Mutex
	items []Item
}

// NewRun creates dir and returns a Run. A zero StartedAt is set to now.
func NewRun(dir string, info RunInfo) (*Run, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if info.StartedAt.IsZero() {
		info.StartedAt = time.Now().UTC()
	}
	return &Run{Dir: dir, Info: info}, nil
}

// Add records an item.
func (r *Run) Add(it Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, it)
}

// Note appends a run-level note, e.g. a defect workaround or the wave B drain.
func (r *Run) Note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Info.Notes = append(r.Info.Notes, fmt.Sprintf(format, args...))
}

// Items returns a copy of the recorded items in the order they were added.
func (r *Run) Items() []Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.items)
}

// Failed reports whether any item is Fail or UnexpectedPass.
func (r *Run) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return countFailed(r.items) > 0
}

func countFailed(items []Item) int {
	n := 0
	for _, it := range items {
		if it.Status == Fail || it.Status == UnexpectedPass {
			n++
		}
	}
	return n
}

type document struct {
	RunInfo
	Summary map[Status]int `json:"summary"`
	Items   []Item         `json:"items"`
}

// Write sets Info.FinishedAt to now and atomically rewrites report.json and
// report.md in Dir. Call it as often as you like; the last call wins.
func (r *Run) Write() error {
	r.mu.Lock()
	r.Info.FinishedAt = time.Now().UTC()
	info := r.Info
	info.Notes = slices.Clone(r.Info.Notes)
	items := slices.Clone(r.items)
	r.mu.Unlock()

	if info.Notes == nil {
		info.Notes = []string{}
	}
	if info.Versions == nil {
		info.Versions = map[string]string{}
	}
	if info.Images == nil {
		info.Images = map[string]string{}
	}
	if items == nil {
		items = []Item{}
	}
	slices.SortStableFunc(items, func(a, b Item) int { return a.Phase - b.Phase })
	summary := map[Status]int{}
	for _, s := range statuses {
		summary[s] = 0
	}
	for _, it := range items {
		summary[it.Status]++
	}
	data, err := json.MarshalIndent(document{RunInfo: info, Summary: summary, Items: items}, "", "  ")
	if err != nil {
		return err
	}
	if err := labenv.WriteFileAtomic(filepath.Join(r.Dir, "report.json"), append(data, '\n'), 0o644); err != nil {
		return err
	}
	return labenv.WriteFileAtomic(filepath.Join(r.Dir, "report.md"), []byte(markdown(info, summary, items)), 0o644)
}

const maxCell = 500

func cell(s string) string {
	if r := []rune(s); len(r) > maxCell {
		s = string(r[:maxCell]) + "..."
	}
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\n", "<br>")
}

func markdown(info RunInfo, summary map[Status]int, items []Item) string {
	var b strings.Builder
	b.WriteString("# Booty lab report\n\n")
	if n := countFailed(items); n > 0 {
		fmt.Fprintf(&b, "**Result: FAIL** (%d of %d items failed)\n\n", n, len(items))
	} else {
		fmt.Fprintf(&b, "**Result: PASS** (%d items)\n\n", len(items))
	}
	b.WriteString("| Run | |\n|---|---|\n")
	fmt.Fprintf(&b, "| Mode | %s |\n", cell(info.Mode))
	fmt.Fprintf(&b, "| From | phase %d |\n", info.From)
	fmt.Fprintf(&b, "| PR SHA | `%s` |\n", cell(info.PRSHA))
	fmt.Fprintf(&b, "| Lab SHA | `%s` |\n", cell(info.LabSHA))
	fmt.Fprintf(&b, "| Started | %s |\n", info.StartedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "| Finished | %s |\n\n", info.FinishedAt.Format(time.RFC3339))

	b.WriteString("## Summary\n\n| Status | Items |\n|---|---|\n")
	for _, s := range statuses {
		fmt.Fprintf(&b, "| %s | %d |\n", s, summary[s])
	}

	for i, it := range items {
		if i == 0 || items[i-1].Phase != it.Phase {
			fmt.Fprintf(&b, "\n## Phase %d\n\n", it.Phase)
			b.WriteString("| Item | Status | Duration | Defect | Message | Artifacts |\n|---|---|---|---|---|---|\n")
		}
		status := string(it.Status)
		if it.Status == Fail || it.Status == UnexpectedPass {
			status = "**" + status + "**"
		}
		links := make([]string, len(it.Artifacts))
		for j, a := range it.Artifacts {
			links[j] = fmt.Sprintf("[%s](%s)", cell(path.Base(a)), a)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %.1fs | %s | %s | %s |\n",
			it.ID, status, it.DurationSeconds, cell(it.Defect), cell(it.Message), strings.Join(links, "<br>"))
	}

	if len(info.Notes) > 0 {
		b.WriteString("\n## Notes\n\n")
		for _, n := range info.Notes {
			fmt.Fprintf(&b, "- %s\n", cell(n))
		}
	}
	writeMap(&b, "Versions", "Key", info.Versions)
	writeMap(&b, "Images", "Name", info.Images)
	return b.String()
}

func writeMap(b *strings.Builder, title, keyHeader string, m map[string]string) {
	if len(m) == 0 {
		return
	}
	fmt.Fprintf(b, "\n## %s\n\n| %s | Value |\n|---|---|\n", title, keyHeader)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "| `%s` | `%s` |\n", cell(k), cell(m[k]))
	}
}
