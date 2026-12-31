package labenv

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/imagecheck"
	"github.com/jeefy/booty/pkg/platform"
)

func writeVersions(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "versions.env")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const pin = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func completeVersions() string {
	var b strings.Builder
	b.WriteString("# comment\n\n")
	for _, k := range RequiredVersionKeys {
		v := "1.2.3"
		if strings.HasSuffix(k, "_IMAGE") {
			v = "registry.example/ns/img:v1" + pin
		}
		b.WriteString(k + "=" + v + "\n")
	}
	return b.String()
}

func TestLoadVersions(t *testing.T) {
	v, err := LoadVersions(writeVersions(t, completeVersions()+"EXTRA_KEY = spaced value \n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Get("EXTRA_KEY"); got != "spaced value" {
		t.Fatalf("EXTRA_KEY = %q", got)
	}
	if got := v.Get("BLUEFIN_VERSION"); got != "1.2.3" {
		t.Fatalf("BLUEFIN_VERSION = %q", got)
	}
}

func TestLoadVersionsErrors(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"missing key":    {strings.Replace(completeVersions(), "ZBAR_IMAGE=", "#ZBAR_IMAGE=", 1), "ZBAR_IMAGE is missing or empty"},
		"empty value":    {strings.Replace(completeVersions(), "BLUEFIN_VERSION=1.2.3", "BLUEFIN_VERSION=", 1), "BLUEFIN_VERSION is missing or empty"},
		"duplicate":      {completeVersions() + "BLUEFIN_VERSION=9\n", "duplicate key BLUEFIN_VERSION"},
		"not key=value":  {completeVersions() + "just words\n", "want KEY=VALUE"},
		"unpinned image": {strings.Replace(completeVersions(), "img:v1"+pin, "img:v1", 1), "must be pinned as ref:tag@sha256:<digest>"},
		"digest only":    {strings.Replace(completeVersions(), "img:v1"+pin, "img"+pin, 1), "must be pinned as ref:tag@sha256:<digest>"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadVersions(writeVersions(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestVersionsGetPanicsOnMissingKey(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Get of a missing key did not panic")
		}
	}()
	Versions{}.Get("NOPE")
}

func TestRepoRoot(t *testing.T) {
	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "e2e", "lab", "labenv", "versions.go")); err != nil {
		t.Fatalf("RepoRoot() = %q does not hold e2e/lab: %v", root, err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "go.mod"), []byte("module example.com/other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(other)
	if got, err := RepoRoot(); err == nil {
		t.Fatalf("RepoRoot() outside the repo = %q, want an error", got)
	}
}

// TestPinnedVersions checks hack/lab/versions.env against the code it must agree with.
func TestPinnedVersions(t *testing.T) {
	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	v, err := LoadVersions(filepath.Join(root, "hack", "lab", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(v.Get("BLUEFIN_VERSION")) {
		t.Errorf("BLUEFIN_VERSION %q is not a projectbluefin/server release version", v.Get("BLUEFIN_VERSION"))
	}
	if want := imagecheck.DefaultCosignImage + "@sha256:"; !strings.HasPrefix(v.Get("COSIGN_IMAGE"), want) {
		t.Errorf("COSIGN_IMAGE %q does not pin the scan pods' %s", v.Get("COSIGN_IMAGE"), imagecheck.DefaultCosignImage)
	}
	if want := ":v" + v.Get("PLAYWRIGHT_VERSION") + "-"; !strings.Contains(v.Get("PLAYWRIGHT_IMAGE"), want) {
		t.Errorf("PLAYWRIGHT_IMAGE %q does not match PLAYWRIGHT_VERSION %s", v.Get("PLAYWRIGHT_IMAGE"), v.Get("PLAYWRIGHT_VERSION"))
	}
	minor := platform.FleetChartVersion[:strings.LastIndex(platform.FleetChartVersion, ".")+1]
	if !strings.HasPrefix(v.Get("FLIGHTCTL_AGENT_VERSION"), minor) {
		t.Errorf("FLIGHTCTL_AGENT_VERSION %q is not in the %sx line of FleetChartVersion %s", v.Get("FLIGHTCTL_AGENT_VERSION"), minor, platform.FleetChartVersion)
	}
}
