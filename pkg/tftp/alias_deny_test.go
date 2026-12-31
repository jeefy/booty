package tftp

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pin/tftp/v3"
)

// plantDeniedAliases adds to setupDataDir's data dir files in denied trees
// and names that reach them, the hardware map or the pin file under another
// spelling (A14). A filesystem that folds case or normalizes names makes
// such aliases itself; here a symlink stands in for the alias of a
// directory and a hard link for that of a file. Every alias exists, so
// before the fix TFTP served it. On a filesystem that ignores letter case,
// where AUTH cannot sit next to auth, the test is skipped.
func plantDeniedAliases(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"auth/session.key", "auth/sub/keep", "cluster/pki/ca.key", "flatcar_pin.txt", "x.TMP"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "AUTH")); err == nil {
		t.Skip("the data dir's filesystem ignores letter case")
	}
	for link, target := range map[string]string{
		"AUTH":                     "auth",               // a case alias
		"clu\u017Fter":             "cluster",            // U+017F folds to s
		"\uff41\uff55\uff54\uff48": "auth",               // fullwidth "auth": an NFKC alias
		"pki":                      "cluster/pki",        // a symlink into a denied tree
		"ca.pem":                   "cluster/pki/ca.key", // a symlink to a file in one
		"up":                       "auth/sub",
		"sub/rel":                  "../sub",
		"upload.bin":               "x.TMP", // a symlink to a temp file
	} {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"HARDWARE.JSON": "hardware.json", // a case alias of a file
		"hw-alias.json": "hardware.json", // another name of the same file
		"pin-alias.txt": "flatcar_pin.txt",
	} {
		if err := os.Link(filepath.Join(dir, target), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
}

// deniedAliasNames reach a denied file through an alias plantDeniedAliases
// makes. TFTP opens the name as the client sent it, and os.Root resolves
// ".." after a symlink: up/../session.key is auth/session.key, and so is
// sub/rel/../auth/session.key, which cleans to sub/auth/session.key.
var deniedAliasNames = []string{
	"AUTH/session.key",
	"clu\u017Fter/pki/ca.key",
	"\uff41\uff55\uff54\uff48/session.key",
	"pki/ca.key",
	"ca.pem",
	"up/../session.key",
	"sub/rel/../auth/session.key",
	"HARDWARE.JSON",
	"hw-alias.json",
	"pin-alias.txt",
	"x.TMP",
	"upload.bin",
}

// TestOpenRequestDeniesAliases: TFTP refuses a denied file under each
// alias, by its folded name or because it resolves to a denied tree or
// file (A14), with the deny list's error.
func TestOpenRequestDeniesAliases(t *testing.T) {
	dir := setupDataDir(t)
	plantDeniedAliases(t, dir)
	h := newHandler(Config{})
	for _, name := range deniedAliasNames {
		if r, err := h.open(name); err == nil {
			readAll(t, r)
			t.Errorf("%s must not be served over TFTP", name)
		} else if !strings.Contains(err.Error(), "is not served") {
			t.Errorf("%s: error %q, want the deny list's \"is not served\"", name, err)
		}
	}
	for name, want := range map[string]string{"plain.txt": "plain", "sub/inner.txt": "inner", "sub/../plain.txt": "plain"} {
		r, err := h.open(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// TestServerDeniesAliases: the same on the wire, through a running server.
func TestServerDeniesAliases(t *testing.T) {
	dir := setupDataDir(t)
	plantDeniedAliases(t, dir)
	s, err := Start(Config{Port: 0, DataDir: dir}, make(chan error, 1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(2 * time.Second) })
	c, err := tftp.NewClient(fmt.Sprintf("127.0.0.1:%d", s.Addr().Port))
	if err != nil {
		t.Fatal(err)
	}
	c.SetTimeout(2 * time.Second)
	c.SetRetries(2)
	for _, name := range deniedAliasNames {
		wt, err := c.Receive(name, "octet")
		if err != nil {
			continue
		}
		var buf bytes.Buffer
		_, _ = wt.WriteTo(&buf)
		t.Errorf("%s is served over TFTP (%d bytes)", name, buf.Len())
	}
	if got := tftpGet(t, s, "plain.txt"); got != "plain" {
		t.Errorf("plain.txt = %q, want %q", got, "plain")
	}
}
