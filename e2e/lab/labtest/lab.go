// Package labtest is the lab suite's core: the Lab handle, items and phases,
// the shared values, Prometheus queries, the Playwright runner and the debug
// bundle. It carries no build tag so ordinary go test, vet and lint cover it.
package labtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/report"
)

// maxPhase is the last phase TestLab runs.
const maxPhase = 8

// Hooks lets the lab CLI plug in behaviour the suite core does not own.
type Hooks struct {
	Checkpoint func(ctx context.Context, phase int) error // nil => no checkpoints
}

// Lab is the handle every phase receives.
type Lab struct {
	Env      labenv.Env
	State    labenv.State
	Versions labenv.Versions
	Run      *report.Run
	XFail    map[string]report.XFail

	Node1, Node2, WS1, WS2 labenv.Remote

	Hooks Hooks

	repo string
	from int

	mu     sync.Mutex
	values map[string]string
	seen   map[string]bool // report IDs of items already run
	pwSeq  int             // Playwright calls so far
}

// Options configures New. XFailPath and VersionsPath are required; RunDir
// defaults to <state>/runs/<UTC timestamp>.
type Options struct {
	State        labenv.State
	RunDir       string
	Mode         string // "fresh" or "resumed"
	From         int    // first phase to run, 0..8; a fresh run starts at 0
	XFailPath    string
	VersionsPath string
}

// buildRecord is the part of <state>/build.json (infra.Build, written by
// infra.BuildArtifacts) the report needs.
type buildRecord struct {
	PRSHA string
	Image string
}

// New validates opts, loads the pinned versions and the xfail list, creates
// the state layout and the run directory, and loads <state>/values.json.
func New(opts Options) (*Lab, error) {
	switch {
	case opts.State.Root == "":
		return nil, errors.New("labtest: Options.State.Root is empty")
	case opts.Mode != "fresh" && opts.Mode != "resumed":
		return nil, fmt.Errorf("labtest: mode %q must be fresh or resumed", opts.Mode)
	case opts.From < 0 || opts.From > maxPhase:
		return nil, fmt.Errorf("labtest: from phase %d is outside 0..%d", opts.From, maxPhase)
	case opts.Mode == "fresh" && opts.From != 0:
		return nil, fmt.Errorf("labtest: a fresh run starts at phase 0, not %d", opts.From)
	case opts.XFailPath == "" || opts.VersionsPath == "":
		return nil, errors.New("labtest: Options.XFailPath and Options.VersionsPath are required")
	}
	repo, err := labenv.RepoRoot()
	if err != nil {
		return nil, err
	}
	versions, err := labenv.LoadVersions(opts.VersionsPath)
	if err != nil {
		return nil, fmt.Errorf("labtest: load versions: %w", err)
	}
	xfail, err := report.LoadXFail(opts.XFailPath)
	if err != nil {
		return nil, fmt.Errorf("labtest: load xfail list: %w", err)
	}
	if err := opts.State.EnsureLayout(); err != nil {
		return nil, err
	}
	if opts.RunDir == "" {
		opts.RunDir = filepath.Join(opts.State.RunsDir(), time.Now().UTC().Format("20060102T150405Z"))
	}
	env := labenv.NewEnv(opts.State)
	labSHA, err := labenv.Output(env.Command(context.Background(), "git", "-C", repo, "rev-parse", "HEAD"))
	if err != nil {
		return nil, fmt.Errorf("labtest: lab SHA: %w", err)
	}
	info := report.RunInfo{
		Mode:     opts.Mode,
		From:     opts.From,
		LabSHA:   strings.TrimSpace(labSHA),
		Versions: map[string]string{},
		Images:   map[string]string{},
	}
	for k, v := range versions {
		if strings.HasSuffix(k, "_IMAGE") {
			info.Images[k] = v
		} else {
			info.Versions[k] = v
		}
	}
	var b buildRecord
	data, err := os.ReadFile(opts.State.Path("build.json"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		info.Notes = append(info.Notes, "no build.json in the state dir, so the PR SHA and image are unknown")
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, fmt.Errorf("labtest: %s: %w", opts.State.Path("build.json"), err)
		}
		info.PRSHA = b.PRSHA
		if b.Image != "" {
			info.Images["booty"] = b.Image
		}
	}
	run, err := report.NewRun(opts.RunDir, info)
	if err != nil {
		return nil, err
	}
	l := &Lab{
		Env:      env,
		State:    opts.State,
		Versions: versions,
		Run:      run,
		XFail:    xfail,
		Node1:    env.Remote(labenv.Node1),
		Node2:    env.Remote(labenv.Node2),
		WS1:      env.Remote(labenv.WS1),
		WS2:      env.Remote(labenv.WS2),
		repo:     repo,
		from:     opts.From,
		seen:     map[string]bool{},
	}
	if err := l.loadValues(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Lab) valuesPath() string { return l.State.Path("values.json") }

func (l *Lab) loadValues() error {
	l.values = map[string]string{}
	data, err := os.ReadFile(l.valuesPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &l.values); err != nil {
		return fmt.Errorf("labtest: %s: %w", l.valuesPath(), err)
	}
	return nil
}

// HTTP returns a lab HTTP client that trusts <CADir>/ca.crt when it exists
// and the value "platformCA" when it is set.
func (l *Lab) HTTP() *http.Client {
	var pems [][]byte
	if ca, err := os.ReadFile(filepath.Join(l.State.CADir(), "ca.crt")); err == nil {
		pems = append(pems, ca)
	}
	if ca, ok := l.Get("platformCA"); ok && ca != "" {
		pems = append(pems, []byte(ca))
	}
	return labenv.NewHTTPClient(pems...)
}

// Set stores a shared value and persists all values to <state>/values.json
// (mode 0600), which checkpoints copy.
func (l *Lab) Set(key, value string) error {
	if key == "" {
		return errors.New("labtest: empty value key")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := maps.Clone(l.values)
	next[key] = value
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := labenv.WriteFileAtomic(l.valuesPath(), append(data, '\n'), 0o600); err != nil {
		return err
	}
	l.values = next
	return nil
}

// Get returns a shared value.
func (l *Lab) Get(key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v, ok := l.values[key]
	return v, ok
}

// Note adds a run-level note to the report.
func (l *Lab) Note(format string, args ...any) {
	l.Run.Note(format, args...)
}
