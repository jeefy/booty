package infra

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestBuildJSONKeys(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	b := Build{PRSHA: "abc", Version: "v1.1.0-9-gabc", Booty: "/s/bin/booty", Bootyctl: "/s/bin/bootyctl", Image: "10.77.0.1:5000/booty:def"}
	if err := SaveBuild(st, b); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(st.Root, "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if strings.Join(keys, ",") != "Booty,Bootyctl,Image,PRSHA,Version" {
		t.Errorf("build.json keys = %v", keys)
	}
	got, err := LoadBuild(st)
	if err != nil || got != b {
		t.Errorf("LoadBuild = %+v, %v; want %+v", got, err, b)
	}
}

func TestReleaseLDFlags(t *testing.T) {
	got := releaseLDFlags("v1.1.0-3-gabc", "2026-12-21T10:00:00Z")
	if got != "-s -w -X main.version=v1.1.0-3-gabc -X main.timestamp=2026-12-21T10:00:00Z" {
		t.Errorf("releaseLDFlags = %q", got)
	}
}

func TestImageRef(t *testing.T) {
	if got := imageRef("0123abcd", false); got != "10.77.0.1:5000/booty:0123abcd" {
		t.Errorf("clean = %s", got)
	}
	if got := imageRef("0123abcd", true); got != "10.77.0.1:5000/booty:0123abcd-dirty" {
		t.Errorf("dirty = %s", got)
	}
}

// The lab builds and pushes the ZFS agent image next to the Booty image,
// under the name the rendered DaemonSet uses (platform.ZFSAgentImage).
func TestLabImages(t *testing.T) {
	ims := labImages("10.77.0.1:5000/booty:0123abcd")
	want := []labImage{{Ref: "10.77.0.1:5000/booty:0123abcd"}, {Target: "zfs-agent", Ref: "10.77.0.1:5000/booty:0123abcd-zfs-agent"}}
	if !slices.Equal(ims, want) {
		t.Fatalf("labImages = %+v, want %+v", ims, want)
	}
	common := "build --file Dockerfile --build-arg BOOTY_VERSION=v1.1.0-3-gabc --build-arg BOOTY_TIMESTAMP=2026-12-21T10:00:00Z"
	for i, wantArgs := range []string{
		common + " --tag 10.77.0.1:5000/booty:0123abcd .",
		common + " --target zfs-agent --tag 10.77.0.1:5000/booty:0123abcd-zfs-agent .",
	} {
		if got := strings.Join(ims[i].buildArgs("v1.1.0-3-gabc", "2026-12-21T10:00:00Z"), " "); got != wantArgs {
			t.Errorf("podman %s\nwant podman %s", got, wantArgs)
		}
	}
	// :latest derives no agent tag. Never build the agent under the Booty
	// image's own ref.
	if ims, want := labImages("10.77.0.1:5000/booty:latest"), []labImage{{Ref: "10.77.0.1:5000/booty:latest"}}; !slices.Equal(ims, want) {
		t.Errorf("labImages(:latest) = %+v, want %+v (only the Booty image)", ims, want)
	}
}

// gitT runs git in the fixture repo dir with the scrubbed environment and
// no hooks. An inherited GIT_DIR, GIT_WORK_TREE or GIT_INDEX_FILE (a hook
// or `git rebase -x` in a linked worktree exports them) would win over -C
// and send these commits and ref updates to the developer's repository.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	env := labenv.NewEnv(labenv.State{})
	cmd := env.Command(context.Background(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// hostileGit sets up what a git hook or `git rebase -x` in a linked
// worktree leaves for the tests it runs: GIT_DIR, GIT_WORK_TREE and
// GIT_INDEX_FILE, which win over -C, and a global core.hooksPath. All of
// them point into a decoy directory, which must still be empty when the
// test ends: the fixture must never write outside its temp repo.
func hostileGit(t *testing.T) {
	t.Helper()
	decoy, home := t.TempDir(), t.TempDir()
	hooks := filepath.Join(home, "hooks")
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec touch " + labenv.ShellQuote(filepath.Join(decoy, "hook-ran")) + "\n"
	for _, h := range []string{"post-checkout", "post-commit", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(hooks, h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\thooksPath = "+hooks+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_DIR", filepath.Join(decoy, "git-dir"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(decoy, "work-tree"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(decoy, "index"))
	t.Cleanup(func() {
		entries, err := os.ReadDir(decoy)
		if err != nil || len(entries) != 0 {
			t.Errorf("the git fixture wrote outside its temp repo: decoy holds %v (err %v)", entries, err)
		}
	})
}

func TestPRSHAIsMergeBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	hostileGit(t)
	repo := t.TempDir()
	gitT(t, repo, "init", "-q", "-b", "main")
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gitT(t, repo, "checkout", "-q", "-b", PRBranch)
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "pr 1")
	pr1 := gitT(t, repo, "rev-parse", "HEAD")
	gitT(t, repo, "checkout", "-q", "-b", "feat/homelab-lab")
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "lab")
	gitT(t, repo, "checkout", "-q", PRBranch)
	gitT(t, repo, "commit", "-q", "--allow-empty", "-m", "pr 2, not merged into the lab yet")
	gitT(t, repo, "checkout", "-q", "feat/homelab-lab")
	// origin lags the local branch (pr 1 is not pushed yet). The local
	// branch wins, so its merge base pr 1 is the answer, not base.
	gitT(t, repo, "update-ref", "refs/remotes/origin/"+PRBranch, "main")

	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	got, err := PRSHA(context.Background(), env, repo)
	if err != nil || got != pr1 {
		t.Errorf("PRSHA = %s, %v; want %s (the #104 commit the lab contains, from the local branch)", got, err, pr1)
	}

	gitT(t, repo, "update-ref", "refs/remotes/origin/"+PRBranch, PRBranch)
	gitT(t, repo, "branch", "-q", "-D", PRBranch)
	if got, err := PRSHA(context.Background(), env, repo); err != nil || got != pr1 {
		t.Errorf("PRSHA via origin = %s, %v; want %s", got, err, pr1)
	}

	gitT(t, repo, "update-ref", "-d", "refs/remotes/origin/"+PRBranch)
	if _, err := PRSHA(context.Background(), env, repo); err == nil || !strings.Contains(err.Error(), PRBranch) || !strings.Contains(err.Error(), "fetch the PR branch first") {
		t.Errorf("no PR branch: err = %v", err)
	}
}

func TestPushCertDir(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	if _, err := pushCertDir(st); err == nil {
		t.Error("pushCertDir without a CA succeeded")
	}
	if _, err := EnsureCA(st); err != nil {
		t.Fatal(err)
	}
	dir, err := pushCertDir(st)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "ca.crt" {
		t.Errorf("cert dir holds %v, want only ca.crt", entries)
	}
	want, err := os.ReadFile(filepath.Join(st.CADir(), "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "ca.crt")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("cert dir ca.crt is not the lab CA certificate (err %v)", err)
	}
}
