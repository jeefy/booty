package telemetrylab

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// GiteaBranch is the branch Booty commits its GitOps files to
// (pkg/platform/bootstrap.go SyncManagedFiles) and Argo CD follows.
const GiteaBranch = "main"

// GiteaContentsPath is the Gitea API path of file in repo, without a ref:
// the path Gitea's "update a file" PUT takes.
func GiteaContentsPath(repo, file string) string {
	parts := strings.Split(strings.TrimPrefix(file, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("/api/v1/repos/%s/contents/%s", repo, strings.Join(parts, "/"))
}

// GiteaPutBody is the JSON body of that PUT: it replaces the file whose
// current blob is sha with content, as one commit on branch.
func GiteaPutBody(content []byte, sha, branch, message string) ([]byte, error) {
	if sha == "" || branch == "" || message == "" {
		return nil, errors.New("gitea file update: sha, branch and message are required")
	}
	return json.Marshal(struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
		Branch  string `json:"branch"`
		Message string `json:"message"`
	}{base64.StdEncoding.EncodeToString(content), sha, branch, message})
}
