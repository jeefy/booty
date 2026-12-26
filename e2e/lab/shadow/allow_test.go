package shadow

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The committed allow-list must load strictly.
func TestLoadAllowRepoFile(t *testing.T) {
	a, err := LoadAllow("../shadow-allow.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.DataDir) == 0 || len(a.Logs) == 0 || len(a.Renders) == 0 {
		t.Fatalf("allow-list = %+v", a)
	}
}

func TestLoadAllowRejects(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown key":    "dataDir:\n  - path: platform\n    kind: added\n    reason: r\n    note: x\n",
		"no reason":      "logs:\n  - msg: '^x$'\n",
		"blank reason":   "logs:\n  - msg: '^x$'\n    reason: ' '\n",
		"dataDir reason": "dataDir:\n  - path: platform\n    kind: added\n",
		"renders reason": "renders:\n  - path: /info\n    ignoreJSON: [a]\n",
		"bad regexp":     "logs:\n  - msg: '('\n    reason: r\n",
		"bad kind":       "dataDir:\n  - path: platform\n    kind: created\n    reason: r\n",
		"bad pattern":    "dataDir:\n  - path: '['\n    kind: added\n    reason: r\n",
		"auth":           "dataDir:\n  - path: auth/*\n    kind: added\n    reason: r\n",
		"absolute":       "dataDir:\n  - path: /platform\n    kind: added\n    reason: r\n",
		"relative route": "renders:\n  - path: info\n    ignoreJSON: [a]\n    reason: r\n",
		"query":          "renders:\n  - path: /info?mac=x\n    ignoreJSON: [a]\n    reason: r\n",
		"no fields":      "renders:\n  - path: /info\n    reason: r\n",
		"empty segment":  "renders:\n  - path: /info\n    ignoreJSON: [a..b]\n    reason: r\n",
		"duplicate path": "renders:\n  - path: /info\n    ignoreJSON: [a]\n    reason: r\n  - path: /info\n    ignoreJSON: [b]\n    reason: r\n",
	} {
		p := filepath.Join(t.TempDir(), "allow.yaml")
		if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadAllow(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDataDirViolations(t *testing.T) {
	a := &Allow{DataDir: []AllowDataDir{
		{Path: "platform", Kind: Added, Reason: "r"},
		{Path: "flatcar/*/version.txt", Kind: Changed, Reason: "r"},
	}}
	if err := a.compile(); err != nil {
		t.Fatal(err)
	}
	got := a.DataDirViolations([]Change{
		{"platform", Added},
		{"platform", Removed},
		{"platform/state.json", Added},
		{"flatcar/4230.2.0/version.txt", Changed},
		{"hardware.json.bak", Added},
	})
	want := []Change{{"platform", Removed}, {"platform/state.json", Added}, {"hardware.json.bak", Added}}
	if !slices.Equal(got, want) {
		t.Fatalf("DataDirViolations = %v, want %v", got, want)
	}
}

func TestLoadAllowEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allow.yaml")
	if err := os.WriteFile(p, []byte("# nothing allowed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := LoadAllow(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.UnexpectedLogs([]LogRecord{{"WARN", "x"}}, nil); len(got) != 1 {
		t.Fatalf("UnexpectedLogs = %v", got)
	}
	if d := a.CompareRender("/info", Response{Status: 200}, Response{Status: 500}); !strings.Contains(d, "500") {
		t.Fatalf("CompareRender = %q", d)
	}
}
