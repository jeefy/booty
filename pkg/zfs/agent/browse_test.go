package agent

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func browseAgent(t *testing.T) (*Agent, http.Handler) {
	t.Helper()
	root := t.TempDir()
	snap := filepath.Join(root, "mnt/a/.zfs/snapshot/s1")
	if err := os.MkdirAll(filepath.Join(snap, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(snap, "dir/f.txt"), []byte("hello"), 0o644)
	_ = os.WriteFile(filepath.Join(snap, "big"), make([]byte, 100), 0o644)
	_ = os.WriteFile(filepath.Join(root, "secret"), []byte("no"), 0o644)
	_ = os.Symlink("/secret", filepath.Join(snap, "escape"))
	r := zexec.NewFakeRunner()
	r.Set("zfs get -H -p -o value type,mountpoint,mounted tank/a", []byte("filesystem\n/mnt/a\nyes\n"), nil)
	r.Set("zfs "+strings.Join(zexec.SnapshotArgs("tank/a", ""), " "), []byte("tank/a@s1\t1\t1796119200\t-\ntank/a@s2\t2\t1796119300\t-\n"), nil)
	r.Set("zfs diff -FHt tank/a@s1 tank/a@s2", []byte("1796119300.1\t+\tF\t/mnt/a/new\n"), nil)
	a := &Agent{Node: "n1", Runner: r, Host: Host{Root: root}}
	return a, a.BrowseHandler(50)
}

func get(h http.Handler, u string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", u, nil))
	return w
}

func TestBrowse(t *testing.T) {
	_, h := browseAgent(t)
	cases := []struct {
		url  string
		code int
		body string
	}{
		{"/api/v1/snapshots?dataset=tank/a", 200, `"s2"`},
		{"/api/v1/snapshots/browse?dataset=tank/a&snapshot=s1&path=/", 200, `"dir"`},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=s1&path=dir/f.txt", 200, "hello"},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=s1&path=../../../../secret", 404, ""},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=s1&path=escape", 0, ""},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=s1&path=big", 413, ""},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=nope&path=big", 404, ""},
		{"/api/v1/snapshots/file?dataset=tank/../x&snapshot=s1&path=big", 400, ""},
		{"/api/v1/snapshots/file?dataset=tank/a&snapshot=..&path=big", 400, ""},
		{"/api/v1/snapshots/diff?dataset=tank/a&from=s1&to=s2", 200, `"/mnt/a/new"`},
	}
	for _, c := range cases {
		w := get(h, c.url)
		if c.code == 0 { // symlink escape: anything but success
			if w.Code == 200 || strings.Contains(w.Body.String(), "no") && w.Code == 200 {
				t.Errorf("%s escaped: %d %s", c.url, w.Code, w.Body)
			}
			continue
		}
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: %d %s", c.url, w.Code, w.Body)
		}
	}
}

func TestRequireBrowseToken(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	h := RequireBrowseToken(tokenFile, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	get := func(tok string) int {
		req := httptest.NewRequest("GET", "/api/v1/snapshots?dataset=tank", nil)
		if tok != "" {
			req.Header.Set(BrowseTokenHeader, tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := get("anything"); c != http.StatusServiceUnavailable {
		t.Fatalf("no token file: %d, want 503", c)
	}
	if err := os.WriteFile(tokenFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for tok, want := range map[string]int{"": http.StatusUnauthorized, "wrong": http.StatusUnauthorized, "s3cret": http.StatusTeapot} {
		if c := get(tok); c != want {
			t.Errorf("token %q: %d, want %d", tok, c, want)
		}
	}
}
