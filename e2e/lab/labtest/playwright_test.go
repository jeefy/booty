package labtest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// fakePodman records its argv (NUL-separated) and environment, prints a
// line, copies $FAKE_PODMAN_REPORT to the host side of
// $PLAYWRIGHT_JSON_OUTPUT_FILE and exits with $FAKE_PODMAN_EXIT.
const fakePodman = `#!/bin/sh
printf '%s\0' "$@" > "$FAKE_PODMAN_ARGS"
env > "$FAKE_PODMAN_ENV"
for a in "$@"; do
	case "$a" in *:/results:Z) results=${a%:/results:Z} ;; esac
done
echo "fake podman output"
if [ -n "$FAKE_PODMAN_REPORT" ]; then
	cp "$FAKE_PODMAN_REPORT" "$results${PLAYWRIGHT_JSON_OUTPUT_FILE#/results}"
fi
exit "${FAKE_PODMAN_EXIT:-0}"
`

const (
	passReport = "testdata/playwright-pass.json"
	failReport = "testdata/playwright-fail.json"
)

func TestParsePlaywrightReport(t *testing.T) {
	raw, err := os.ReadFile(failReport)
	if err != nil {
		t.Fatal(err)
	}
	res, err := parsePlaywrightReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || len(res.Tests) != 2 || !bytes.Equal(res.RawJSON, raw) {
		t.Fatalf("result = %+v", res)
	}
	failed, passed := res.Tests[0], res.Tests[1]
	if failed.Title != "the Booty UI loads" || failed.Status != "failed" {
		t.Errorf("first test = %+v", failed)
	}
	if !strings.HasPrefix(failed.Error, "Error: expect(page).toHaveTitle(expected) failed") ||
		!strings.Contains(failed.Error, `Received string:  "Not the right page"`) || strings.Contains(failed.Error, "\x1b") {
		t.Errorf("error = %q", failed.Error)
	}
	dir := "playwright/002-specs-smoke-spec-ts/test-results/smoke-the-Booty-UI-loads-chromium/"
	want := []string{dir + "test-failed-1.png", dir + "error-context.md", dir + "trace.zip"}
	if !slices.Equal(failed.Attachments, want) {
		t.Errorf("attachments = %q, want %q", failed.Attachments, want)
	}
	if passed.Title != "https outside the lab is blocked" || passed.Status != "passed" || passed.Error != "" || len(passed.Attachments) != 0 {
		t.Errorf("second test = %+v", passed)
	}

	raw, err = os.ReadFile(passReport)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := parsePlaywrightReport(raw); err != nil || !res.Passed || len(res.Tests) != 2 {
		t.Fatalf("pass report = %+v, %v", res, err)
	}
}

func TestParsePlaywrightReportErrors(t *testing.T) {
	if _, err := parsePlaywrightReport([]byte("Running 2 tests")); err == nil {
		t.Error("non-JSON output parsed")
	}
	res, err := parsePlaywrightReport([]byte(`{"suites":[],"errors":[{"message":"\u001b[31mError: No tests found\u001b[39m"}]}`))
	if err == nil || !strings.Contains(err.Error(), "Error: No tests found") || strings.Contains(err.Error(), "\x1b") || res.Passed {
		t.Errorf("top-level errors: %+v, %v", res, err)
	}
	// A retried test takes its status and error from the last attempt and
	// keeps the attachments of every attempt.
	retried := `{"suites":[{"title":"a.spec.ts","specs":[` +
		`{"title":"flaky","tests":[{"results":[` +
		`{"status":"failed","error":{"message":"Error: first try"},"attachments":[{"path":"/results/001-a/test-results/flaky/trace.zip"}]},` +
		`{"status":"passed","attachments":[]}]}]},` +
		`{"title":"regressed","tests":[{"results":[` +
		`{"status":"passed","attachments":[]},` +
		`{"status":"failed","error":{"message":"Error: second try"},"attachments":[]}]}]}]}],"errors":[]}`
	res, err = parsePlaywrightReport([]byte(retried))
	if err != nil || res.Passed || len(res.Tests) != 2 {
		t.Fatalf("retried tests: %+v, %v", res, err)
	}
	if flaky := res.Tests[0]; flaky.Status != "passed" || flaky.Error != "" ||
		!slices.Equal(flaky.Attachments, []string{"playwright/001-a/test-results/flaky/trace.zip"}) {
		t.Errorf("flaky test = %+v", flaky)
	}
	if regressed := res.Tests[1]; regressed.Status != "failed" || regressed.Error != "Error: second try" {
		t.Errorf("regressed test = %+v", regressed)
	}
	nested := `{"suites":[{"title":"a.spec.ts","specs":[],"suites":[{"title":"group","specs":[{"title":"t","tests":[{"results":[{"status":"skipped","attachments":[]}]}]}]}]}],"errors":[]}`
	res, err = parsePlaywrightReport([]byte(nested))
	if err != nil || !res.Passed || len(res.Tests) != 1 || res.Tests[0].Title != "group > t" || res.Tests[0].Status != "skipped" {
		t.Errorf("nested suite: %+v, %v", res, err)
	}
	if res, _ := parsePlaywrightReport([]byte(`{"suites":[],"errors":[]}`)); res.Passed {
		t.Error("a run without tests passed")
	}
}

// usePodman points the lab at fakePodman and returns the files it writes.
func usePodman(t *testing.T, l *Lab, report string, exit string) (argsFile, envFile string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(fakePodman), 0o755); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		abs, err := filepath.Abs(report)
		if err != nil {
			t.Fatal(err)
		}
		report = abs
	}
	argsFile, envFile = filepath.Join(dir, "args"), filepath.Join(dir, "env")
	l.Env.Extra = map[string]string{
		"PATH":               dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_PODMAN_ARGS":   argsFile,
		"FAKE_PODMAN_ENV":    envFile,
		"FAKE_PODMAN_REPORT": report,
		"FAKE_PODMAN_EXIT":   exit,
	}
	return argsFile, envFile
}

func TestPlaywrightRunsTheContractCommand(t *testing.T) {
	l := newTestLab(t, "")
	argsFile, envFile := usePodman(t, l, passReport, "0")
	res, err := l.Playwright(context.Background(), "specs/smoke.spec.ts", map[string]string{
		"LAB_BOOTY_URL": "http://10.77.0.11:8080",
		"LAB_PASSWORD":  "s3cret value",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed || len(res.Tests) != 2 {
		t.Fatalf("result = %+v", res)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	want := []string{
		"run", "--rm", "--network=host", "--init",
		"-v", filepath.Join(l.repo, "hack", "lab", "playwright") + ":/work:Z",
		"-v", filepath.Join(l.Run.Dir, "playwright") + ":/results:Z",
		"-w", "/work",
		"-e", "LAB_BOOTY_URL", "-e", "LAB_PASSWORD", "-e", "LAB_PW_OUTPUT_DIR", "-e", "PLAYWRIGHT_JSON_OUTPUT_FILE",
		l.Versions.Get("PLAYWRIGHT_IMAGE"),
		"sh", "-c", "npm ci --no-audit --no-fund && npx playwright test specs/smoke.spec.ts --reporter=json",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("podman argv\n got %q\nwant %q", args, want)
	}
	env, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{
		"LAB_BOOTY_URL=http://10.77.0.11:8080",
		"LAB_PASSWORD=s3cret value",
		"PLAYWRIGHT_JSON_OUTPUT_FILE=/results/001-specs-smoke-spec-ts/report.json",
		"LAB_PW_OUTPUT_DIR=/results/001-specs-smoke-spec-ts/test-results",
		"KUBECONFIG=/dev/null",
	} {
		if !slices.Contains(strings.Split(string(env), "\n"), kv) {
			t.Errorf("podman env lacks %s", kv)
		}
	}
	call := filepath.Join(l.Run.Dir, "playwright", "001-specs-smoke-spec-ts")
	if log, err := os.ReadFile(filepath.Join(call, "podman.log")); err != nil || !strings.Contains(string(log), "fake podman output") {
		t.Errorf("podman.log = %q, %v", log, err)
	}
	if saved, err := os.ReadFile(filepath.Join(call, "report.json")); err != nil || !bytes.Equal(saved, res.RawJSON) {
		t.Errorf("report.json not kept: %v", err)
	}

	if _, err := l.Playwright(context.Background(), "specs/smoke.spec.ts", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.Run.Dir, "playwright", "002-specs-smoke-spec-ts", "report.json")); err != nil {
		t.Errorf("second call did not get its own directory: %v", err)
	}
}

func TestPlaywrightFailures(t *testing.T) {
	l := newTestLab(t, "")
	usePodman(t, l, failReport, "1")
	res, err := l.Playwright(context.Background(), "specs/smoke.spec.ts", nil)
	if err != nil || res.Passed || res.Tests[0].Status != "failed" {
		t.Fatalf("failing run = %+v, %v", res, err)
	}

	usePodman(t, l, passReport, "1")
	if res, err := l.Playwright(context.Background(), "specs/smoke.spec.ts", nil); err != nil || res.Passed {
		t.Errorf("non-zero exit with passing tests = %+v, %v", res, err)
	}

	// A report that an earlier run left in this call's directory (a reused
	// run dir) must not stand in for the missing one.
	stale := filepath.Join(l.Run.Dir, "playwright", "003-specs-smoke-spec-ts")
	passJSON, err := os.ReadFile(passReport)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "report.json"), passJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	usePodman(t, l, "", "125")
	if _, err := l.Playwright(context.Background(), "specs/smoke.spec.ts", nil); err == nil || !strings.Contains(err.Error(), "no JSON report") {
		t.Errorf("missing report: %v", err)
	}

	// Rejected input must stop the call before podman starts. The fake podman
	// passes, so a check that lets a call through shows as a nil error and as
	// an argv file.
	argsFile, _ := usePodman(t, l, passReport, "0")
	for name, call := range map[string]struct {
		spec string
		env  map[string]string
	}{
		"spec outside specs/": {"../../../etc/passwd", nil},
		"file outside specs/": {"lib/test.ts", nil},
		"missing spec":        {"specs/nope.spec.ts", nil},
		"bad env name":        {"specs/smoke.spec.ts", map[string]string{"lab-url": "x"}},
		"lab env clash":       {"specs/smoke.spec.ts", map[string]string{"PATH": "/tmp"}},
		"scrubbed env clash":  {"specs/smoke.spec.ts", map[string]string{"KUBECONFIG": "/home/u/.kube/config"}},
		"runner env clash":    {"specs/smoke.spec.ts", map[string]string{"PLAYWRIGHT_JSON_OUTPUT_FILE": "/tmp/x"}},
	} {
		_ = os.Remove(argsFile)
		if _, err := l.Playwright(context.Background(), call.spec, call.env); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := os.Stat(argsFile); err == nil {
			t.Errorf("%s: podman ran", name)
		}
	}
}

func TestCPlaywrightFoldsResultsIntoTheItem(t *testing.T) {
	l := newTestLab(t, "")
	usePodman(t, l, failReport, "1")
	c := &C{t: t, lab: l, id: "phase2/ui", ctx: context.Background()}
	res := c.Playwright("specs/smoke.spec.ts", map[string]string{"LAB_BOOTY_URL": "http://10.77.0.11:8080"})
	failed, _, msgs, artifacts := c.close()
	if res.Passed || !failed || len(msgs) != 1 || !strings.Contains(msgs[0], "the Booty UI loads: failed") {
		t.Fatalf("failed %v, msgs %q", failed, msgs)
	}
	dir := "playwright/002-specs-smoke-spec-ts/test-results/smoke-the-Booty-UI-loads-chromium/"
	want := []string{
		"playwright/001-specs-smoke-spec-ts/report.json",
		"playwright/001-specs-smoke-spec-ts/podman.log",
		dir + "test-failed-1.png", dir + "error-context.md", dir + "trace.zip",
	}
	if !slices.Equal(artifacts, want) {
		t.Fatalf("artifacts\n got %q\nwant %q", artifacts, want)
	}

	usePodman(t, l, passReport, "0")
	c = &C{t: t, lab: l, id: "phase2/ui2", ctx: context.Background()}
	if res := c.Playwright("specs/smoke.spec.ts", nil); !res.Passed {
		t.Fatal("passing run failed")
	}
	if failed, _, msgs, _ := c.close(); failed {
		t.Fatalf("passing run recorded %q", msgs)
	}

	// A run that exits non-zero fails the item even when every test passed.
	usePodman(t, l, passReport, "1")
	c = &C{t: t, lab: l, id: "phase2/ui3", ctx: context.Background()}
	if res := c.Playwright("specs/smoke.spec.ts", nil); res.Passed {
		t.Fatal("non-zero exit passed")
	}
	if failed, _, msgs, _ := c.close(); !failed || len(msgs) != 1 || !strings.Contains(msgs[0], "did not pass") {
		t.Fatalf("non-zero exit with passing tests: failed %v, msgs %q", failed, msgs)
	}

	// A run without a usable report (an image that cannot be pulled, a failed
	// npm ci) has no tests, so only Lab.Playwright's error can fail the item.
	usePodman(t, l, "", "125")
	c = &C{t: t, lab: l, id: "phase2/ui4", ctx: context.Background()}
	if res := c.Playwright("specs/smoke.spec.ts", nil); res.Passed {
		t.Fatal("run without a report passed")
	}
	failed, _, msgs, artifacts = c.close()
	if !failed || len(msgs) != 1 || !strings.Contains(msgs[0], "no JSON report") {
		t.Fatalf("run without a report: failed %v, msgs %q", failed, msgs)
	}
	want = []string{"playwright/004-specs-smoke-spec-ts/report.json", "playwright/004-specs-smoke-spec-ts/podman.log"}
	if !slices.Equal(artifacts, want) {
		t.Fatalf("run without a report: artifacts\n got %q\nwant %q", artifacts, want)
	}
}

// TestPlaywrightPins checks package.json and the lockfile against
// versions.env and the registry rule web/ follows.
func TestPlaywrightPins(t *testing.T) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	v, err := labenv.LoadVersions(filepath.Join(repo, "hack", "lab", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	version := v.Get("PLAYWRIGHT_VERSION")
	dir := filepath.Join(repo, "hack", "lab", "playwright")
	var pkg struct {
		DevDependencies map[string]string `json:"devDependencies"`
	}
	readJSON(t, filepath.Join(dir, "package.json"), &pkg)
	if pkg.DevDependencies["@playwright/test"] != version {
		t.Errorf("package.json pins @playwright/test %q, versions.env has %s", pkg.DevDependencies["@playwright/test"], version)
	}
	var lock struct {
		Packages map[string]struct {
			Version  string `json:"version"`
			Resolved string `json:"resolved"`
		} `json:"packages"`
	}
	readJSON(t, filepath.Join(dir, "package-lock.json"), &lock)
	for _, name := range []string{"node_modules/@playwright/test", "node_modules/playwright", "node_modules/playwright-core"} {
		if got := lock.Packages[name].Version; got != version {
			t.Errorf("package-lock.json %s = %q, want %s", name, got, version)
		}
	}
	for name, p := range lock.Packages {
		if name != "" && !strings.HasPrefix(p.Resolved, "https://registry.npmjs.org/") {
			t.Errorf("package-lock.json %s resolves from %q, want https://registry.npmjs.org/", name, p.Resolved)
		}
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}
