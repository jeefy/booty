package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

// PRBranch is PR #104's branch. The lab branch is stacked on it and merges
// it, so their merge base is the #104 commit a build contains.
const PRBranch = "feat/homelab-platform"

// Build is <state>/build.json. It has no json tags: labtest reads the keys
// PRSHA and Image.
type Build struct {
	// PRSHA is the #104 commit under test: `git merge-base HEAD
	// feat/homelab-platform` (or origin/feat/homelab-platform), the newest
	// #104 commit the built tree contains.
	PRSHA string
	// Version is main.version, `git describe --tags --always --dirty` of the
	// lab checkout, as the Makefile computes it.
	Version string
	// Booty and Bootyctl are the binaries in <state>/bin.
	Booty, Bootyctl string
	// Image is 10.77.0.1:5000/booty:<lab HEAD SHA>, with "-dirty" appended
	// when the checkout has uncommitted changes. It is built from the lab
	// checkout, which is what the binaries are built from too. The ZFS
	// agent image, platform.ZFSAgentImage(Image), is built and pushed with
	// it.
	Image string
}

func buildPath(st labenv.State) string { return st.Path("build.json") }

// SaveBuild writes <state>/build.json.
func SaveBuild(st labenv.State, b Build) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return labenv.WriteFileAtomic(buildPath(st), append(data, '\n'), 0o644)
}

// LoadBuild reads <state>/build.json.
func LoadBuild(st labenv.State) (Build, error) {
	var b Build
	data, err := os.ReadFile(buildPath(st))
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("%s: %w", buildPath(st), err)
	}
	return b, nil
}

// releaseLDFlags are the Dockerfile's release ldflags (build-go stage).
func releaseLDFlags(version, timestamp string) string {
	return fmt.Sprintf("-s -w -X main.version=%s -X main.timestamp=%s", version, timestamp)
}

// imageRef is the tag the PR image is pushed under.
func imageRef(headSHA string, dirty bool) string {
	tag := headSHA
	if dirty {
		tag += "-dirty"
	}
	return labenv.RegistryAddr + "/booty:" + tag
}

// labImage is one image BuildArtifacts builds from the Dockerfile and
// pushes to the lab registry.
type labImage struct {
	// Target is the Dockerfile stage; "" builds the last one, the Booty
	// image.
	Target string
	Ref    string
}

// labImages are the Booty image and the ZFS agent image the rendered
// DaemonSet names (platform.ZFSAgentImage), built from the Dockerfile's
// zfs-agent stage. imageRef's tags always derive one. A ref that derives
// none, such as :latest, gets only the Booty image, which the DaemonSet
// then runs, so the agent never overwrites the Booty image's ref.
func labImages(image string) []labImage {
	ims := []labImage{{Ref: image}}
	if agent := platform.ZFSAgentImage(image); agent != image {
		ims = append(ims, labImage{Target: "zfs-agent", Ref: agent})
	}
	return ims
}

// buildArgs are the `podman build` arguments for im, with the release
// version and timestamp the Dockerfile stamps into the binaries.
func (im labImage) buildArgs(version, timestamp string) []string {
	args := []string{"build", "--file", "Dockerfile", "--build-arg", "BOOTY_VERSION=" + version, "--build-arg", "BOOTY_TIMESTAMP=" + timestamp}
	if im.Target != "" {
		args = append(args, "--target", im.Target)
	}
	return append(args, "--tag", im.Ref, ".")
}

func git(ctx context.Context, env labenv.Env, repo string, args ...string) (string, error) {
	out, err := labenv.Output(env.Command(ctx, "git", append([]string{"-C", repo}, args...)...))
	return strings.TrimSpace(out), err
}

// PRSHA is the merge base of HEAD and the #104 branch, local or origin:
// the newest #104 commit in the tested tree. The lab suite's and the
// shadow run's reports both record it as the PR SHA.
func PRSHA(ctx context.Context, env labenv.Env, repo string) (string, error) {
	for _, ref := range []string{PRBranch, "origin/" + PRBranch} {
		if _, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
			continue
		}
		return git(ctx, env, repo, "merge-base", "HEAD", ref)
	}
	return "", fmt.Errorf("neither %s nor origin/%s exists in %s; fetch the PR branch first", PRBranch, PRBranch, repo)
}

// BuildArtifacts builds what the lab runs from the checkout at repo, the
// way the Makefile and Dockerfile do: the web UI (npm ci, npm run build),
// booty and bootyctl with CGO_ENABLED=0, -trimpath and the release
// ldflags into <state>/bin, and the Dockerfile's Booty and ZFS agent
// images (labImages), which it pushes to the lab registry. It writes
// <state>/build.json and returns it.
func BuildArtifacts(ctx context.Context, env labenv.Env, repo string) (Build, error) {
	st := env.State
	head, err := git(ctx, env, repo, "rev-parse", "HEAD")
	if err != nil {
		return Build{}, err
	}
	pr, err := PRSHA(ctx, env, repo)
	if err != nil {
		return Build{}, err
	}
	version, err := git(ctx, env, repo, "describe", "--tags", "--always", "--dirty")
	if err != nil {
		return Build{}, err
	}
	status, err := git(ctx, env, repo, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return Build{}, err
	}
	timestamp := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	b := Build{
		PRSHA:    pr,
		Version:  version,
		Booty:    filepath.Join(st.BinDir(), "booty"),
		Bootyctl: filepath.Join(st.BinDir(), "bootyctl"),
		Image:    imageRef(head, status != ""),
	}

	web := env.Command(ctx, "npm", "ci", "--no-audit", "--no-fund")
	web.Dir = filepath.Join(repo, "web")
	if _, err := labenv.Output(web); err != nil {
		return b, fmt.Errorf("web: %w", err)
	}
	web = env.Command(ctx, "npm", "run", "build")
	web.Dir = filepath.Join(repo, "web")
	if _, err := labenv.Output(web); err != nil {
		return b, fmt.Errorf("web: %w", err)
	}

	if err := os.MkdirAll(st.BinDir(), 0o755); err != nil {
		return b, err
	}
	goEnv := env
	goEnv.Extra = map[string]string{"CGO_ENABLED": "0"}
	for k, v := range env.Extra {
		goEnv.Extra[k] = v
	}
	for out, pkg := range map[string]string{b.Booty: "./cmd", b.Bootyctl: "./cmd/bootyctl"} {
		cmd := goEnv.Command(ctx, "go", "build", "-trimpath", "-ldflags", releaseLDFlags(version, timestamp), "-o", out, pkg)
		cmd.Dir = repo
		if _, err := labenv.Output(cmd); err != nil {
			return b, err
		}
	}

	images := labImages(b.Image)
	for _, im := range images {
		build := env.Command(ctx, "podman", im.buildArgs(version, timestamp)...)
		build.Dir = repo
		if _, err := labenv.Output(build); err != nil {
			return b, fmt.Errorf("image %s: %w", im.Ref, err)
		}
	}
	certDir, err := pushCertDir(st)
	if err != nil {
		return b, err
	}
	for _, im := range images {
		if _, err := labenv.Output(env.Command(ctx, "podman", "push", "--cert-dir", certDir, im.Ref)); err != nil {
			return b, fmt.Errorf("push %s: %w", im.Ref, err)
		}
	}
	return b, SaveBuild(st, b)
}

// pushCertDir is a --cert-dir holding only the lab CA: podman treats every
// *.key in a cert dir as a client key, so the CA dir itself cannot be used.
func pushCertDir(st labenv.State) (string, error) {
	ca, err := os.ReadFile(filepath.Join(st.CADir(), "ca.crt"))
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("no lab CA yet; run EnsureCA first")
	}
	if err != nil {
		return "", err
	}
	dir := filepath.Join(st.CADir(), "push")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, labenv.WriteFileAtomic(filepath.Join(dir, "ca.crt"), ca, 0o644)
}
