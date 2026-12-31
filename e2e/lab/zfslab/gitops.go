package zfslab

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/zfs/service"
)

// GitOpsPath is the file `bootyctl zfs apply --gitops` commits a new
// ZFSDataset to: <platform.ZFSResourcesDir>/<plural>/<name>.yaml
// (Service.gitPath, pkg/zfs/service/preview.go:208-213, with the
// ResourcesDir the server sets at pkg/server/zfs.go:241).
func GitOpsPath(name string) string {
	k, _ := service.KindByName("ZFSDataset")
	return path.Join(platform.ZFSResourcesDir, k.Plural, name+".yaml")
}

var (
	committedRe = regexp.MustCompile(`(?m)^committed (\S+) \(([0-9a-f]+)\); Argo CD syncs it$`)
	gitopsRe    = regexp.MustCompile(`(?m)^GitOps-managed by (\S+); (?:Booty commits (\S+)\.|commit this patch to its source:)$`)
)

// ParseCommitted reads the line `bootyctl zfs apply --gitops` prints once
// Booty committed the object (cmd/bootyctl/zfs.go:266).
func ParseCommitted(out string) (file, sha string, err error) {
	m := committedRe.FindStringSubmatch(out)
	if m == nil {
		return "", "", fmt.Errorf(`no "committed <path> (<sha>); Argo CD syncs it" line in %q`, out)
	}
	return m[1], m[2], nil
}

// ParseGitOps reads the GitOps line of a preview (printPreview,
// cmd/bootyctl/zfs.go:179-185). ok is false when the preview has none;
// file is "" when Booty cannot commit the change to its own repo.
func ParseGitOps(out string) (instance, file string, ok bool) {
	m := gitopsRe.FindStringSubmatch(out)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// BootstrapRepo is the Gitea repo Booty commits to, from `bootyctl
// platform status --json`: state.bootstrap.repo, else
// platform.DefaultGiteaRepo (pkg/server/zfs.go:243-247).
func BootstrapRepo(statusJSON []byte) (string, error) {
	var st struct {
		State struct {
			Bootstrap platform.BootstrapState `json:"bootstrap"`
		} `json:"state"`
	}
	if err := json.Unmarshal(statusJSON, &st); err != nil {
		return "", fmt.Errorf("platform status: %w", err)
	}
	if r := st.State.Bootstrap.Repo; r != "" {
		return r, nil
	}
	return platform.DefaultGiteaRepo, nil
}

// GiteaCommitPath is the Gitea API path of one commit with its files, as
// gitea.Client.GetCommit requests it (pkg/gitea/client.go:493-495).
func GiteaCommitPath(repo, sha string) string {
	return fmt.Sprintf("/api/v1/repos/%s/git/commits/%s?files=true&stat=false&verification=false", repo, url.PathEscape(sha))
}

// GiteaFilePath is the Gitea API path of a file at ref, as
// gitea.Client.GetFile requests it (pkg/gitea/client.go:224-230).
func GiteaFilePath(repo, file, ref string) string {
	parts := strings.Split(strings.TrimPrefix(file, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("/api/v1/repos/%s/contents/%s?ref=%s", repo, strings.Join(parts, "/"), url.QueryEscape(ref))
}

// CheckCommit checks a commit's subject line and that it touches file.
func CheckCommit(ci gitea.CommitInfo, subject, file string) error {
	if got, _, _ := strings.Cut(ci.Commit.Message, "\n"); got != subject {
		return fmt.Errorf("commit %s has subject %q, want %q", ci.SHA, got, subject)
	}
	var files []string
	for _, f := range ci.Files {
		if f.Filename == file {
			return nil
		}
		files = append(files, f.Filename)
	}
	return fmt.Errorf("commit %s does not touch %s; it changes %v", ci.SHA, file, files)
}

// GiteaBranch is the branch bootstrap syncs the GitOps repo on
// (syncManagedGitOps in pkg/platform/bootstrap.go passes it to
// gitea.Client.SyncManagedFiles) and Argo CD follows.
const GiteaBranch = "main"
