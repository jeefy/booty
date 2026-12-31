package labtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// pwResults is where the container sees <run>/playwright.
const pwResults = "/results"

var (
	pwSpecRe = regexp.MustCompile(`^specs/[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*\.spec\.ts$`)
	pwEnvRe  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	pwSlugRe = regexp.MustCompile(`[^a-z0-9]+`)
	ansiRe   = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")
)

// PlaywrightResult is one run of a spec file. Passed means the run exited 0,
// reported no global errors, and every test passed or was skipped.
type PlaywrightResult struct {
	Passed  bool
	Tests   []PlaywrightTest
	RawJSON []byte

	dir string // the call's directory, relative to the run dir
}

// PlaywrightTest is one test of the spec. Status is the last attempt's status
// (passed, failed, timedOut, skipped or interrupted). Attachments are paths
// relative to the run dir.
type PlaywrightTest struct {
	Title       string
	Status      string
	Error       string
	Attachments []string
}

// Playwright runs one spec of hack/lab/playwright in the pinned Playwright
// container:
//
//	podman run --rm --network=host --init -v <repo>/hack/lab/playwright:/work:Z
//	  -v <run>/playwright:/results:Z -w /work -e NAME... <PLAYWRIGHT_IMAGE>
//	  sh -c 'npm ci --no-audit --no-fund && npx playwright test <spec> --reporter=json'
//
// --init makes catatonit PID 1, so the SIGTERM that cancelling ctx sends to
// podman reaches sh and stops the container; as PID 1, sh would ignore it and
// the container would outlive the call.
//
// env goes to the container by name only (-e NAME); the values travel in
// podman's environment, so they never appear in an argv. Each call gets
// <run>/playwright/NNN-<spec>, holding report.json, podman.log and the
// test-results with traces and screenshots of failed tests. A spec whose
// tests fail is not an error: check Passed. The error is for a run that
// produced no usable report.
func (l *Lab) Playwright(ctx context.Context, spec string, env map[string]string) (PlaywrightResult, error) {
	work := filepath.Join(l.repo, "hack", "lab", "playwright")
	if !pwSpecRe.MatchString(spec) {
		return PlaywrightResult{}, fmt.Errorf("playwright: spec %q must match %s", spec, pwSpecRe)
	}
	if _, err := os.Stat(filepath.Join(work, filepath.FromSlash(spec))); err != nil {
		return PlaywrightResult{}, fmt.Errorf("playwright: %w", err)
	}
	labEnv := l.Env.Environ()
	for name := range env {
		switch {
		case !pwEnvRe.MatchString(name):
			return PlaywrightResult{}, fmt.Errorf("playwright: env name %q must match %s", name, pwEnvRe)
		case name == "PLAYWRIGHT_JSON_OUTPUT_FILE" || name == "LAB_PW_OUTPUT_DIR":
			return PlaywrightResult{}, fmt.Errorf("playwright: %s is set by the runner", name)
		case slices.ContainsFunc(labEnv, func(kv string) bool { return strings.HasPrefix(kv, name+"=") }):
			return PlaywrightResult{}, fmt.Errorf("playwright: %s would override the lab environment", name)
		}
	}

	l.mu.Lock()
	l.pwSeq++
	name := fmt.Sprintf("%03d-%s", l.pwSeq, strings.Trim(pwSlugRe.ReplaceAllString(strings.ToLower(spec), "-"), "-"))
	l.mu.Unlock()
	results := filepath.Join(l.Run.Dir, "playwright")
	dir := filepath.Join(results, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return PlaywrightResult{}, err
	}
	rel := path.Join("playwright", name)
	if err := os.Remove(filepath.Join(dir, "report.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return PlaywrightResult{}, err // a report left by an earlier run in a reused run dir
	}

	vars := maps.Clone(env)
	if vars == nil {
		vars = map[string]string{}
	}
	vars["PLAYWRIGHT_JSON_OUTPUT_FILE"] = path.Join(pwResults, name, "report.json")
	vars["LAB_PW_OUTPUT_DIR"] = path.Join(pwResults, name, "test-results")
	names := slices.Sorted(maps.Keys(vars))
	args := []string{"run", "--rm", "--network=host", "--init",
		"-v", work + ":/work:Z", "-v", results + ":" + pwResults + ":Z", "-w", "/work"}
	for _, k := range names {
		args = append(args, "-e", k)
	}
	args = append(args, l.Versions.Get("PLAYWRIGHT_IMAGE"), "sh", "-c",
		"npm ci --no-audit --no-fund && npx playwright test "+labenv.ShellQuote(spec)+" --reporter=json")
	cmd := l.Env.Command(ctx, "podman", args...)
	for _, k := range names {
		cmd.Env = append(cmd.Env, k+"="+vars[k])
	}

	log, err := os.OpenFile(filepath.Join(dir, "podman.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return PlaywrightResult{}, err
	}
	cmd.Stdout, cmd.Stderr = log, log
	runErr := cmd.Run()
	if err := log.Close(); err != nil {
		return PlaywrightResult{}, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		return PlaywrightResult{dir: rel}, fmt.Errorf("playwright %s: no JSON report, see %s/podman.log: %w", spec, rel, errors.Join(runErr, err))
	}
	res, err := parsePlaywrightReport(raw)
	res.dir = rel
	res.Passed = res.Passed && runErr == nil
	if err != nil {
		return res, fmt.Errorf("playwright %s: %w", spec, err)
	}
	return res, nil
}

// Playwright runs spec with Lab.Playwright under the item's context. It lists
// the call's report.json, podman.log and every test attachment as the item's
// artifacts, and records a failure for each test that neither passed nor was
// skipped, and for a run that did not pass.
func (c *C) Playwright(spec string, env map[string]string) PlaywrightResult {
	res, err := c.lab.Playwright(c.ctx, spec, env)
	if res.dir != "" {
		c.addArtifacts(res.dir+"/report.json", res.dir+"/podman.log")
	}
	testFailed := false
	for _, t := range res.Tests {
		c.addArtifacts(t.Attachments...)
		if t.Status != "passed" && t.Status != "skipped" {
			testFailed = true
			c.Errorf("playwright %s: %s: %s\n%s", spec, t.Title, t.Status, t.Error)
		}
	}
	switch {
	case err != nil:
		c.Errorf("%v", err)
	case !res.Passed && !testFailed:
		c.Errorf("playwright %s did not pass; see %s/podman.log", spec, res.dir)
	}
	return res
}

type pwReport struct {
	Suites []pwSuite `json:"suites"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type pwSuite struct {
	Title  string    `json:"title"`
	Suites []pwSuite `json:"suites"`
	Specs  []struct {
		Title string `json:"title"`
		Tests []struct {
			Results []struct {
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
				Attachments []struct {
					Path string `json:"path"`
				} `json:"attachments"`
			} `json:"results"`
		} `json:"tests"`
	} `json:"specs"`
}

// parsePlaywrightReport reads the JSON reporter's output. Titles join the
// describe blocks and the test title with " > " (the file is left out),
// errors lose their ANSI colours, and attachment paths under /results become
// run-relative playwright/... paths.
func parsePlaywrightReport(raw []byte) (PlaywrightResult, error) {
	var r pwReport
	if err := json.Unmarshal(raw, &r); err != nil {
		return PlaywrightResult{}, fmt.Errorf("playwright JSON report: %w", err)
	}
	res := PlaywrightResult{RawJSON: raw}
	var walk func(s pwSuite, titles []string)
	walk = func(s pwSuite, titles []string) {
		for _, spec := range s.Specs {
			for _, test := range spec.Tests {
				pt := PlaywrightTest{Title: strings.Join(append(slices.Clone(titles), spec.Title), " > "), Status: "not run"}
				for _, result := range test.Results {
					pt.Status = result.Status
					pt.Error = ""
					if result.Error != nil {
						pt.Error = ansiRe.ReplaceAllString(result.Error.Message, "")
					}
					for _, a := range result.Attachments {
						if p, ok := strings.CutPrefix(a.Path, pwResults+"/"); ok {
							pt.Attachments = append(pt.Attachments, path.Join("playwright", p))
						}
					}
				}
				res.Tests = append(res.Tests, pt)
			}
		}
		for _, child := range s.Suites {
			walk(child, append(slices.Clone(titles), child.Title))
		}
	}
	for _, file := range r.Suites {
		walk(file, nil)
	}
	res.Passed = len(res.Tests) > 0 && len(r.Errors) == 0 && !slices.ContainsFunc(res.Tests, func(t PlaywrightTest) bool {
		return t.Status != "passed" && t.Status != "skipped"
	})
	if len(r.Errors) > 0 {
		msgs := make([]string, 0, len(r.Errors))
		for _, e := range r.Errors {
			msgs = append(msgs, ansiRe.ReplaceAllString(e.Message, ""))
		}
		return res, fmt.Errorf("playwright reported errors: %s", strings.Join(msgs, "; "))
	}
	return res, nil
}
