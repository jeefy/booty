package shadow

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// versions.env keys of the released binaries. v1.1.0 is required. v1.1.1
// (the M0b backport) is optional until it is published; without it the
// shadow/rollback-v111 item is skipped.
const (
	V110ImageKey  = "SHADOW_V110_IMAGE"
	V110SHA256Key = "SHADOW_V110_SHA256"
	V111ImageKey  = "SHADOW_V111_IMAGE"
	V111SHA256Key = "SHADOW_V111_SHA256"
)

// ExtractContainer is the podman container PullRelease copies /booty out of.
const ExtractContainer = labenv.Prefix + "-shadow-extract"

// Release is a released Booty binary taken from its digest-pinned image.
type Release struct {
	Version string // image tag, e.g. "v1.1.0"
	Image   string // ref:tag@sha256:<digest>
	SHA256  string // sha256 of /booty in the image
}

var (
	sha256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	imageTagRe = regexp.MustCompile(`^[^@]+:([A-Za-z0-9_][A-Za-z0-9_.-]*)@sha256:[0-9a-f]{64}$`)
)

// Releases returns v1.1.0 and, when both its keys are set, v1.1.1.
func Releases(v labenv.Versions) ([]Release, error) {
	r110, err := release(v, "v1.1.0", V110ImageKey, V110SHA256Key)
	if err != nil {
		return nil, err
	}
	rels := []Release{r110}
	if v[V111ImageKey] == "" && v[V111SHA256Key] == "" {
		return rels, nil
	}
	r111, err := release(v, "v1.1.1", V111ImageKey, V111SHA256Key)
	if err != nil {
		return nil, err
	}
	return append(rels, r111), nil
}

func release(v labenv.Versions, version, imageKey, sumKey string) (Release, error) {
	img, sum := v[imageKey], v[sumKey]
	m := imageTagRe.FindStringSubmatch(img)
	switch {
	case m == nil:
		return Release{}, fmt.Errorf("versions.env: %s=%q must be ref:%s@sha256:<digest>", imageKey, img, version)
	case m[1] != version:
		return Release{}, fmt.Errorf("versions.env: %s has tag %s, want %s", imageKey, m[1], version)
	case !sha256Re.MatchString(sum):
		return Release{}, fmt.Errorf("versions.env: %s=%q must be the 64-hex sha256 of /booty in %s", sumKey, sum, img)
	}
	return Release{Version: version, Image: img, SHA256: sum}, nil
}

// BinDir holds the binaries the shadow run compares.
func BinDir(st labenv.State) string { return st.Path("shadow", "bin") }

// PRBinary is the #104 build.
func PRBinary(st labenv.State) string { return filepath.Join(BinDir(st), "booty") }

// ReleaseBinary is where PullRelease puts rel.
func ReleaseBinary(st labenv.State, rel Release) string {
	return filepath.Join(BinDir(st), "booty-"+rel.Version)
}

// VerifySHA256 checks the sha256 of the file at path.
func VerifySHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s: sha256 %s, want %s", path, got, want)
	}
	return nil
}

// ExtractBinary reads a tar stream, writes the regular file member to dst
// with mode 0755 and checks its sha256. Writing the bytes ourselves drops
// the image's file capabilities (setcap on /booty), which an unprivileged
// exec could not honour. dst is left untouched on any error.
func ExtractBinary(r io.Reader, member, dst, wantSHA256 string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("tar stream has no %s", member)
		}
		if err != nil {
			return fmt.Errorf("reading tar stream: %w", err)
		}
		if strings.TrimPrefix(h.Name, "./") != member {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s in the tar stream is not a regular file", member)
		}
		return writeVerified(tr, dst, wantSHA256)
	}
}

func writeVerified(r io.Reader, dst, want string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("extracted binary has sha256 %s, want %s", got, want)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// PullRelease puts rel's /booty at dst. The image is pinned by digest and
// the binary by sha256, so dst is exactly the released binary. It uses
// rootless podman (pull, create, cp to a tar stream, rm) and does nothing
// when dst already has the right sum.
func PullRelease(ctx context.Context, env labenv.Env, rel Release, dst string) error {
	if VerifySHA256(dst, rel.SHA256) == nil {
		return nil
	}
	rm := func() {
		_, _ = labenv.Output(env.Command(context.Background(), "podman", "rm", "--force", "--ignore", ExtractContainer))
	}
	rm()
	defer rm()
	if _, err := labenv.Output(env.Command(ctx, "podman", "create", "--pull=missing", "--platform=linux/amd64",
		"--name", ExtractContainer, rel.Image)); err != nil {
		return err
	}
	cmd := env.Command(ctx, "podman", "cp", ExtractContainer+":/booty", "-")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	extractErr := ExtractBinary(stdout, "booty", dst, rel.SHA256)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("podman cp: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if extractErr != nil {
		return fmt.Errorf("%s: %w", rel.Image, extractErr)
	}
	return nil
}

// BuildArgs are the `go` arguments for the #104 build, with the release
// Dockerfile's flags (Dockerfile:34-36).
func BuildArgs(dst, version, timestamp string) []string {
	return []string{"build", "-trimpath", "-ldflags",
		fmt.Sprintf("-s -w -X main.version=%s -X main.timestamp=%s", version, timestamp),
		"-o", dst, "./cmd"}
}

// BuildPR builds Booty from the tree at repo into dst with CGO_ENABLED=0,
// as the release image does, and returns the version it stamped. It runs
// `make web` first when the embedded UI is missing, so the binary and its
// memory use match a release build.
func BuildPR(ctx context.Context, env labenv.Env, repo, dst string) (string, error) {
	if _, err := os.Stat(filepath.Join(repo, "web", "dist", "index.html")); err != nil {
		mk := env.Command(ctx, "make", "web")
		mk.Dir = repo
		if _, err := labenv.Output(mk); err != nil {
			return "", err
		}
	}
	version, err := labenv.Output(env.Command(ctx, "git", "-C", repo, "describe", "--tags", "--always", "--dirty"))
	if err != nil {
		return "", err
	}
	version = strings.TrimSpace(version)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	benv := labenv.Env{State: env.State, Extra: maps.Clone(env.Extra)}
	if benv.Extra == nil {
		benv.Extra = map[string]string{}
	}
	benv.Extra["CGO_ENABLED"] = "0"
	build := benv.Command(ctx, "go", BuildArgs(dst, version, time.Now().UTC().Format(time.RFC3339))...)
	build.Dir = repo
	if _, err := labenv.Output(build); err != nil {
		return "", err
	}
	return version, nil
}
