package labtest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/report"
)

func TestNewValidatesOptions(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for name, tc := range map[string]struct {
		mutate func(o *Options)
		want   string
	}{
		"empty state":   {func(o *Options) { o.State.Root = "" }, "State.Root is empty"},
		"bad mode":      {func(o *Options) { o.Mode = "quick" }, `mode "quick"`},
		"phase too big": {func(o *Options) { o.Mode, o.From = "resumed", 9 }, "phase 9"},
		"fresh from 3":  {func(o *Options) { o.From = 3 }, "a fresh run starts at phase 0"},
		"no xfail path": {func(o *Options) { o.XFailPath = "" }, "XFailPath"},
		"bad xfail":     {func(o *Options) { o.XFailPath = o.VersionsPath }, "xfail"},
	} {
		t.Run(name, func(t *testing.T) {
			o := testLabOptions(t, t.TempDir(), "")
			tc.mutate(&o)
			if _, err := New(o); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestNewFillsRunInfo(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	o := testLabOptions(t, t.TempDir(), "- {id: phase1/spegel-healthy, defect: B5, reason: Spegel on k0s}\n")
	o.RunDir = ""
	if err := os.MkdirAll(o.State.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	build := `{"PRSHA":"0cbd3ea","Version":"v1.1.0-42","Booty":"/x/booty","Bootyctl":"/x/bootyctl","Image":"10.77.0.1:5000/booty:0cbd3ea"}`
	if err := os.WriteFile(o.State.Path("build.json"), []byte(build), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	info := l.Run.Info
	if info.Mode != "fresh" || info.From != 0 || info.PRSHA != "0cbd3ea" || info.Images["booty"] != "10.77.0.1:5000/booty:0cbd3ea" {
		t.Fatalf("run info = %+v", info)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(info.LabSHA) {
		t.Fatalf("LabSHA = %q", info.LabSHA)
	}
	if info.Versions["BLUEFIN_VERSION"] == "" || info.Images["PLAYWRIGHT_IMAGE"] == "" || info.Versions["PLAYWRIGHT_IMAGE"] != "" {
		t.Fatalf("versions %v / images %v", info.Versions, info.Images)
	}
	if !regexp.MustCompile(`/runs/\d{8}T\d{6}Z$`).MatchString(l.Run.Dir) {
		t.Fatalf("default run dir = %q", l.Run.Dir)
	}
	if l.Node1.Machine.Name != "node1" || l.WS2.Machine.IP != labenv.WS2.IP || l.Node1.User != "root" {
		t.Fatalf("remotes = %+v %+v", l.Node1, l.WS2)
	}
	if l.XFail["phase1/spegel-healthy"].Defect != "B5" || l.Hooks.Checkpoint != nil {
		t.Fatal("xfail or hooks not set up")
	}
	if fi, err := os.Stat(l.State.Path("ssh")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state layout not created: %v %v", fi, err)
	}
}

func TestNewWithoutBuildJSONNotesIt(t *testing.T) {
	l := newTestLab(t, "")
	if l.Run.Info.PRSHA != "" || len(l.Run.Info.Notes) != 1 || !strings.Contains(l.Run.Info.Notes[0], "build.json") {
		t.Fatalf("info = %+v", l.Run.Info)
	}
}

func TestValuesPersist(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	o := testLabOptions(t, t.TempDir(), "")
	l, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l.Get("notifyToken"); ok {
		t.Fatal("Get of an unset key reported ok")
	}
	if err := l.Set("notifyToken", "tok-1"); err != nil {
		t.Fatal(err)
	}
	if err := l.Set("", "x"); err == nil {
		t.Fatal("Set with an empty key succeeded")
	}
	fi, err := os.Stat(o.State.Path("values.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("values.json: %v %v", fi, err)
	}
	o.Mode, o.From, o.RunDir = "resumed", 2, filepath.Join(t.TempDir(), "run2")
	l2, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := l2.Get("notifyToken"); !ok || v != "tok-1" {
		t.Fatalf("after reload Get = %q, %v", v, ok)
	}
}

func TestHTTPTrustsLabAndPlatformCAs(t *testing.T) {
	l := newTestLab(t, "")
	labSrv, labCA := tlsServer(t)
	platSrv, platCA := tlsServer(t)
	if _, err := l.HTTP().Get(labSrv.URL); err == nil {
		t.Fatal("trusted the lab server without ca.crt")
	}
	if err := os.WriteFile(filepath.Join(l.State.CADir(), "ca.crt"), labCA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Set("platformCA", string(platCA)); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{labSrv.URL, platSrv.URL} {
		resp, err := l.HTTP().Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		_ = resp.Body.Close()
	}
}

func TestRepoXFailLoads(t *testing.T) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := report.LoadXFail(filepath.Join(repo, "e2e", "lab", "xfail.yaml")); err != nil {
		t.Fatal(err)
	}
}
