package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	xf := &XFail{ID: "phase1/spegel-healthy", Defect: "B5", Reason: "Spegel on k0s"}
	for _, tc := range []struct {
		failed, skipped bool
		xf              *XFail
		want            Status
	}{
		{false, false, nil, Pass},
		{true, false, nil, Fail},
		{false, true, nil, Skip},
		{true, true, nil, Fail},
		{false, false, xf, UnexpectedPass},
		{true, false, xf, ExpectedFail},
		{false, true, xf, Skip},
		{true, true, xf, ExpectedFail},
	} {
		if got := Classify(tc.failed, tc.skipped, tc.xf); got != tc.want {
			t.Errorf("Classify(failed=%v, skipped=%v, xfail=%v) = %s, want %s", tc.failed, tc.skipped, tc.xf != nil, got, tc.want)
		}
	}
}

func writeXFail(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "xfail.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadXFail(t *testing.T) {
	m, err := LoadXFail(writeXFail(t, `# header
- id: phase1/spegel-healthy
  defect: B5
  reason: Spegel does not run on k0s
- id: phase2/logout
  defect: A2
  reason: logout is GET and the server wants POST
  issue: https://github.com/jeefy/booty/pull/104
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m["phase1/spegel-healthy"].Defect != "B5" || m["phase2/logout"].Issue == "" {
		t.Fatalf("LoadXFail = %+v", m)
	}
}

func TestLoadXFailEmptyFiles(t *testing.T) {
	for name, body := range map[string]string{
		"comments only": "# nothing yet\n",
		"empty list":    "[]\n",
		"empty file":    "",
	} {
		m, err := LoadXFail(writeXFail(t, body))
		if err != nil || len(m) != 0 {
			t.Errorf("%s: LoadXFail = %v, %v", name, m, err)
		}
	}
}

func TestLoadXFailErrors(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"duplicate id": {"- {id: phase1/a, defect: B5, reason: r}\n- {id: phase1/a, defect: B6, reason: r}\n", "duplicate id phase1/a"},
		"empty reason": {"- {id: phase1/a, defect: B5, reason: \"  \"}\n", "phase1/a: empty reason"},
		"no defect":    {"- {id: phase1/a, reason: r}\n", "phase1/a: empty defect"},
		"no id":        {"- {defect: B5, reason: r}\n", "entry 1: empty id"},
		"unknown key":  {"- {id: phase1/a, defect: B5, reason: r, owner: me}\n", "field owner not found"},
		"not a list":   {"id: phase1/a\n", "cannot unmarshal"},
	} {
		_, err := LoadXFail(writeXFail(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if _, err := LoadXFail(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: want an error")
	}
}
