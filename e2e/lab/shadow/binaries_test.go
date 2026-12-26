package shadow

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func tarOf(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, h := range entries {
		body := []byte(h.Linkname)
		if h.Typeflag == tar.TypeReg {
			body = []byte("binary:" + h.Name)
			h.Size = int64(len(body))
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := w.Write(body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sumOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestExtractBinary(t *testing.T) {
	// `podman cp <ctr>:/booty -` streams a tar with the single entry "booty".
	stream := tarOf(t,
		&tar.Header{Name: "other", Typeflag: tar.TypeReg, Mode: 0o644},
		&tar.Header{Name: "booty", Typeflag: tar.TypeReg, Mode: 0o755, Uid: 65532},
	)
	dst := filepath.Join(t.TempDir(), "booty-v1.1.0")
	if err := ExtractBinary(bytes.NewReader(stream), "booty", dst, sumOf("binary:booty")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "binary:booty" {
		t.Fatalf("dst = %q, %v", data, err)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	if err := VerifySHA256(dst, sumOf("binary:booty")); err != nil {
		t.Fatal(err)
	}
	if err := VerifySHA256(dst, sumOf("other")); err == nil {
		t.Fatal("VerifySHA256 accepted a wrong sum")
	}

	for name, tc := range map[string]struct {
		stream []byte
		sum    string
	}{
		"wrong sum": {stream, sumOf("tampered")},
		"missing":   {tarOf(t, &tar.Header{Name: "other", Typeflag: tar.TypeReg, Mode: 0o644}), sumOf("binary:booty")},
		"symlink":   {tarOf(t, &tar.Header{Name: "booty", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}), sumOf("binary:booty")},
		"not a tar": {[]byte("Error: no container with name or ID"), sumOf("binary:booty")},
		// A link has an empty body, so with the empty sum only the
		// regular-file check refuses it.
		"symlink, empty sum": {tarOf(t, &tar.Header{Name: "booty", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}), sumOf("")},
	} {
		dst := filepath.Join(t.TempDir(), "booty")
		if err := ExtractBinary(bytes.NewReader(tc.stream), "booty", dst, tc.sum); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Errorf("%s: left %s behind", name, dst)
		}
	}
}

func TestReleases(t *testing.T) {
	const (
		img110 = "ghcr.io/jeefy/booty:v1.1.0@sha256:66f5f8a6d3140d8673bd9e6adc7a8d38dd9ff635668307f6a9f896bbe4bf5958"
		sum110 = "6593db4aac1bd3a0b9d9f20086e1dd2bb102af3af8d18cebb23e5a1df3fbba4c"
		img111 = "ghcr.io/jeefy/booty:v1.1.1@sha256:0000000000000000000000000000000000000000000000000000000000000001"
	)
	st := labenv.State{Root: "/s"}
	sum111 := sumOf("x")
	rels, err := Releases(labenv.Versions{V110ImageKey: img110, V110SHA256Key: sum110, V111ImageKey: img111, V111SHA256Key: sum111})
	if err != nil {
		t.Fatal(err)
	}
	want := []Release{{Version: "v1.1.0", Image: img110, SHA256: sum110}, {Version: "v1.1.1", Image: img111, SHA256: sum111}}
	if !slices.Equal(rels, want) {
		t.Fatalf("rels = %+v, want %+v", rels, want)
	}
	if got := ReleaseBinary(st, rels[0]); got != "/s/shadow/bin/booty-v1.1.0" {
		t.Fatalf("ReleaseBinary = %s", got)
	}
	if got := PRBinary(st); got != "/s/shadow/bin/booty" {
		t.Fatalf("PRBinary = %s", got)
	}

	for name, v := range map[string]labenv.Versions{
		"no v1.1.0":        {V111ImageKey: img111, V111SHA256Key: sum111},
		"v1.1.0 no sum":    {V110ImageKey: img110, V111ImageKey: img111, V111SHA256Key: sum111},
		"short sum":        {V110ImageKey: img110, V110SHA256Key: "abc", V111ImageKey: img111, V111SHA256Key: sum111},
		"wrong tag":        {V110ImageKey: strings.Replace(img110, ":v1.1.0@", ":v1.0.0@", 1), V110SHA256Key: sum110, V111ImageKey: img111, V111SHA256Key: sum111},
		"unpinned":         {V110ImageKey: "ghcr.io/jeefy/booty:v1.1.0", V110SHA256Key: sum110, V111ImageKey: img111, V111SHA256Key: sum111},
		"v1.1.1 unpinned":  {V110ImageKey: img110, V110SHA256Key: sum110},
		"v1.1.1 half pin":  {V110ImageKey: img110, V110SHA256Key: sum110, V111ImageKey: img111},
		"v1.1.1 sum alone": {V110ImageKey: img110, V110SHA256Key: sum110, V111SHA256Key: sum110},
		"v1.1.1 wrong tag": {V110ImageKey: img110, V110SHA256Key: sum110, V111ImageKey: img110, V111SHA256Key: sum111},
	} {
		if _, err := Releases(v); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestPinnedReleases checks that hack/lab/versions.env pins both released
// binaries the shadow run starts.
func TestPinnedReleases(t *testing.T) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	v, err := labenv.LoadVersions(filepath.Join(repo, "hack", "lab", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	rels, err := Releases(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 2 {
		t.Fatalf("versions.env pins %d releases, want v1.1.0 and v1.1.1", len(rels))
	}
}

func TestBuildArgs(t *testing.T) {
	got := BuildArgs("/s/shadow/bin/booty", "v1.1.0-170-ged5a92e", "2026-12-21T00:00:00Z")
	want := []string{"build", "-trimpath", "-ldflags",
		"-s -w -X main.version=v1.1.0-170-ged5a92e -X main.timestamp=2026-12-21T00:00:00Z",
		"-o", "/s/shadow/bin/booty", "./cmd"}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildArgs =\n%q\nwant\n%q", got, want)
	}
}

// fakeBuildTools makes git, make and go the only commands on PATH. Each
// appends what it was run with to the returned log: git its arguments, make
// its directory and arguments, go its directory, CGO_ENABLED and then one
// "arg <a>" line per argument. git describe prints version.
func fakeBuildTools(t *testing.T, version string) string {
	t.Helper()
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	q := labenv.ShellQuote(log)
	for name, body := range map[string]string{
		"git":  `printf 'git %s\n' "$*" >>` + q + "\nprintf '%s\\n' " + labenv.ShellQuote(version) + "\n",
		"make": `printf 'make %s %s\n' "$(pwd -P)" "$*" >>` + q + "\n",
		"go":   `{ printf 'go %s CGO_ENABLED=%s\n' "$(pwd -P)" "${CGO_ENABLED-unset}"; printf 'arg %s\n' "$@"; } >>` + q + "\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return log
}

// BuildPR builds the way the release image does: CGO_ENABLED=0, BuildArgs
// with git describe's version and an RFC 3339 UTC timestamp, in the repo,
// after `make web` when the embedded UI is missing.
func TestBuildPR(t *testing.T) {
	const version = "v1.1.0-170-ged5a92e"
	for _, uiBuilt := range []bool{true, false} {
		t.Run(fmt.Sprintf("ui built %v", uiBuilt), func(t *testing.T) {
			log := fakeBuildTools(t, version)
			repo := t.TempDir()
			if uiBuilt {
				if err := os.MkdirAll(filepath.Join(repo, "web", "dist"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, "web", "dist", "index.html"), []byte("<html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			realRepo, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatal(err)
			}
			st := labenv.State{Root: t.TempDir()}
			env := labenv.Env{State: st, Extra: map[string]string{"CGO_ENABLED": "1"}}
			dst := PRBinary(st)

			before := time.Now().UTC().Truncate(time.Second)
			got, err := BuildPR(context.Background(), env, repo, dst)
			after := time.Now().UTC()
			if err != nil {
				t.Fatal(err)
			}
			if got != version {
				t.Fatalf("version = %q, want %q", got, version)
			}
			if env.Extra["CGO_ENABLED"] != "1" {
				t.Fatalf("BuildPR changed the caller's env: CGO_ENABLED=%s", env.Extra["CGO_ENABLED"])
			}

			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			var want []string
			if !uiBuilt {
				want = append(want, "make "+realRepo+" web")
			}
			want = append(want, "git -C "+repo+" describe --tags --always --dirty", "go "+realRepo+" CGO_ENABLED=0")
			if len(lines) < len(want) || !slices.Equal(lines[:len(want)], want) {
				t.Fatalf("calls =\n%s\nwant them to start with\n%s", data, strings.Join(want, "\n"))
			}
			var args []string
			for _, l := range lines[len(want):] {
				a, ok := strings.CutPrefix(l, "arg ")
				if !ok {
					t.Fatalf("unexpected call after go: %q", l)
				}
				args = append(args, a)
			}
			if len(args) < 4 {
				t.Fatalf("go args = %q", args)
			}
			_, ts, _ := strings.Cut(args[3], " -X main.timestamp=")
			at, err := time.Parse(time.RFC3339, ts)
			if err != nil || !strings.HasSuffix(ts, "Z") || at.Before(before) || at.After(after) {
				t.Fatalf("timestamp %q (%v) is not RFC 3339 UTC between %s and %s", ts, err, before, after)
			}
			if wantArgs := BuildArgs(dst, version, ts); !slices.Equal(args, wantArgs) {
				t.Fatalf("go args =\n%q\nwant\n%q", args, wantArgs)
			}
		})
	}
}
