package zfslab

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/gitea"
)

func TestGitOpsPath(t *testing.T) {
	if got, want := GitOpsPath("tank-gitops"), "zfs/resources/zfsdatasets/tank-gitops.yaml"; got != want {
		t.Errorf("GitOpsPath() = %q, want %q", got, want)
	}
}

func TestParseCommitted(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	out := "committed zfs/resources/zfsdatasets/tank-gitops.yaml (" + sha + "); Argo CD syncs it\n"
	path, gotSHA, err := ParseCommitted(out)
	if err != nil || path != "zfs/resources/zfsdatasets/tank-gitops.yaml" || gotSHA != sha {
		t.Errorf("ParseCommitted() = %q, %q, %v", path, gotSHA, err)
	}
	for _, bad := range []string{
		"applied ZFSDataset tank-gitops\n",
		"ZFSDataset tank-gitops is managed by booty-zfs; nothing changed. Commit this patch to its source:\nspec: {}\n",
		"committed zfs/resources/zfsdatasets/tank-gitops.yaml (); Argo CD syncs it\n",
	} {
		if _, _, err := ParseCommitted(bad); err == nil {
			t.Errorf("ParseCommitted(%q) = nil error", bad)
		}
	}
}

func TestParseGitOps(t *testing.T) {
	cases := []struct {
		name, out      string
		instance, path string
		ok             bool
	}{
		{"committable", "ZFSDataset tank-gitops on node1\n\nCommands:\n  zfs create tank/gitops\n\nGitOps-managed by booty-zfs; Booty commits zfs/resources/zfsdatasets/tank-gitops.yaml.\n\nConfirm with: --confirm \"tank/gitops\"\n",
			"booty-zfs", "zfs/resources/zfsdatasets/tank-gitops.yaml", true},
		{"patch", "ZFSDataset tank-gitops on node1\n\nCommands:\n  # no changes\n\nGitOps-managed by other-app; commit this patch to its source:\n  {}\n",
			"other-app", "", true},
		{"not managed", "ZFSDataset tank-gitops on node1\n\nCommands:\n  # no changes\n\nConfirm with: --confirm \"tank/gitops\"\n", "", "", false},
	}
	for _, tc := range cases {
		inst, path, ok := ParseGitOps(tc.out)
		if inst != tc.instance || path != tc.path || ok != tc.ok {
			t.Errorf("%s: ParseGitOps() = %q, %q, %t, want %q, %q, %t", tc.name, inst, path, ok, tc.instance, tc.path, tc.ok)
		}
	}
}

func TestBootstrapRepo(t *testing.T) {
	for _, tc := range []struct{ json, want string }{
		{`{"state":{"mode":"solo","bootstrap":{"phase":"ready","repo":"lab/gitops"}},"canPromote":true}`, "lab/gitops"},
		{`{"state":{"mode":"solo","bootstrap":{"phase":"ready"}}}`, "homelab/homelab"},
	} {
		got, err := BootstrapRepo([]byte(tc.json))
		if err != nil || got != tc.want {
			t.Errorf("BootstrapRepo(%s) = %q, %v, want %q", tc.json, got, err, tc.want)
		}
	}
	if _, err := BootstrapRepo([]byte("Mode: solo\n")); err == nil {
		t.Error("BootstrapRepo(text) = nil error")
	}
}

func TestGiteaPaths(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	if got, want := GiteaCommitPath("homelab/homelab", sha),
		"/api/v1/repos/homelab/homelab/git/commits/"+sha+"?files=true&stat=false&verification=false"; got != want {
		t.Errorf("GiteaCommitPath() = %q, want %q", got, want)
	}
	if got, want := GiteaFilePath("homelab/homelab", "zfs/resources/zfsdatasets/a b.yaml", sha),
		"/api/v1/repos/homelab/homelab/contents/zfs/resources/zfsdatasets/a%20b.yaml?ref="+sha; got != want {
		t.Errorf("GiteaFilePath() = %q, want %q", got, want)
	}
}

func TestCheckCommit(t *testing.T) {
	const file = "zfs/resources/zfsdatasets/tank-gitops.yaml"
	commit := func(msg string, files ...string) gitea.CommitInfo {
		var ci gitea.CommitInfo
		ci.Commit.Message = msg
		var fs []map[string]string
		for _, f := range files {
			fs = append(fs, map[string]string{"filename": f, "status": "added"})
		}
		b, err := json.Marshal(map[string]any{"files": fs})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &ci); err != nil {
			t.Fatal(err)
		}
		return ci
	}
	subject := "feat(zfs): add ZFSDataset tank-gitops"
	if err := CheckCommit(commit(subject+"\n\nRequested-by: admin@lab.booty.test\n", "README.md", file), subject, file); err != nil {
		t.Errorf("CheckCommit() = %v", err)
	}
	for _, tc := range []struct {
		ci   gitea.CommitInfo
		want string
	}{
		{commit("feat(zfs): update ZFSDataset tank-gitops\n", file), `subject "feat(zfs): update ZFSDataset tank-gitops"`},
		{commit(subject, "README.md"), "does not touch " + file},
	} {
		err := CheckCommit(tc.ci, subject, file)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckCommit() = %v, want an error with %q", err, tc.want)
		}
	}
}
