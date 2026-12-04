// Package gitea provides a lightweight stdlib net/http client for Gitea's REST
// API v1: health probes, org/repo creation, scoped access token minting,
// atomic multi-file commits (change_files), file reads, pull request listing,
// labels/comments, commit statuses, and commit history.
package gitea

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNotFound is returned when Gitea answers HTTP 404.
var ErrNotFound = errors.New("gitea resource not found")

// APIError captures a non-2xx response from Gitea.
type APIError struct {
	Status int
	Method string
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gitea %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, strings.TrimSpace(e.Body))
}

func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// Client talks to one Gitea server using either a personal access token or
// HTTP Basic Auth (during initial Day-0 bootstrap before tokens are minted).
type Client struct {
	BaseURL    string
	Token      string
	Username   string
	Password   string
	HTTPClient *http.Client
}

// New creates a token-authenticated Gitea client.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:      strings.TrimSpace(token),
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}
}

// NewBasic creates a basic-auth Gitea client (used during Day-0 bootstrap).
func NewBasic(baseURL, username, password string) *Client {
	return &Client{
		BaseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Username:   username,
		Password:   password,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	fullURL := c.BaseURL + path
	var lastErr error
	// Only idempotent methods are retried: a POST that timed out may already
	// have committed/created on the server.
	attempts := 2
	if method == http.MethodPost || method == http.MethodPatch {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		if in != nil && attempt > 0 {
			b, _ := json.Marshal(in)
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "token "+c.Token)
		} else if c.Username != "" {
			req.SetBasicAuth(c.Username, c.Password)
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = &APIError{Status: resp.StatusCode, Method: method, Path: path, Body: string(raw)}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &APIError{Status: resp.StatusCode, Method: method, Path: path, Body: string(raw)}
		}
		if out != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("decoding gitea %s %s: %w", method, path, err)
			}
		}
		return nil
	}
	return lastErr
}

// Healthz checks Gitea's /api/healthz endpoint.
func (c *Client) Healthz(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/api/healthz", nil, nil)
}

// CreateToken mints a personal access token for username with the given scopes
// (requires basic auth on Client).
func (c *Client) CreateToken(ctx context.Context, username, name string, scopes []string) (string, error) {
	var resp struct {
		SHA1 string `json:"sha1"`
	}
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/users/%s/tokens", url.PathEscape(username)), map[string]any{
		"name":   name,
		"scopes": scopes,
	}, &resp)
	if err != nil {
		return "", err
	}
	if resp.SHA1 == "" {
		return "", errors.New("gitea returned empty token")
	}
	return resp.SHA1, nil
}

// EnsureOrg ensures org exists, creating it if 404.
func (c *Client) EnsureOrg(ctx context.Context, org, description string) error {
	err := c.do(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(org), nil, nil)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	return c.do(ctx, http.MethodPost, "/api/v1/orgs", map[string]any{
		"username":    org,
		"description": description,
		"visibility":  "public",
	}, nil)
}

// EnsureRepo ensures owner/repo exists under an organization, creating it if 404.
func (c *Client) EnsureRepo(ctx context.Context, org, repo, description string) (created bool, err error) {
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s", url.PathEscape(org), url.PathEscape(repo)), nil, nil)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	err = c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/orgs/%s/repos", url.PathEscape(org)), map[string]any{
		"name":           repo,
		"description":    description,
		"private":        true, // GitOps inventory: Argo CD and Renovate authenticate with a token
		"auto_init":      true,
		"default_branch": "main",
	}, nil)
	if err != nil {
		return false, err
	}
	return true, nil
}

// ContentEntry represents a file read from Gitea's contents API.
type ContentEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	SHA     string `json:"sha"`
	Content string `json:"content"` // base64
}

// Decoded returns the raw bytes of a ContentEntry.
func (e *ContentEntry) Decoded() ([]byte, error) {
	clean := strings.ReplaceAll(e.Content, "\n", "")
	return base64.StdEncoding.DecodeString(clean)
}

// GetFile fetches a single file at ref (branch or commit SHA). Returns
// ErrNotFound when absent.
func (c *Client) GetFile(ctx context.Context, repo, filePath, ref string) (*ContentEntry, error) {
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	var entry ContentEntry
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/contents/%s%s", repo, escapePath(filePath), q), nil, &entry)
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// FileChange describes one file mutation in an atomic ChangeFiles commit.
type FileChange struct {
	Operation string `json:"operation"` // create, update, delete
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"` // base64 for create/update
	SHA       string `json:"sha,omitempty"`     // required for update/delete
}

// Author identifies the Git commit author.
type Author struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// ChangeFilesResponse captures the commit SHA created by ChangeFiles.
type ChangeFilesResponse struct {
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

// ChangeFiles atomically creates, updates, and/or deletes multiple files in a
// single commit on branch via Gitea's POST /contents batch endpoint.
func (c *Client) ChangeFiles(ctx context.Context, repo, branch, message string, author Author, files []FileChange) (string, error) {
	if branch == "" {
		branch = "main"
	}
	if author.Name == "" {
		author = Author{Name: "booty", Email: "booty@homelab.local"}
	}
	var resp ChangeFilesResponse
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/contents", repo), map[string]any{
		"branch":  branch,
		"message": message,
		"author":  author,
		"files":   files,
	}, &resp)
	if err != nil {
		return "", err
	}
	return resp.Commit.SHA, nil
}

// UpsertFiles commits a map of path -> raw content onto branch, automatically
// resolving whether each file needs a "create" or "update" operation (fetching
// current SHA when present). Identical files are skipped; if nothing changed it
// returns "", nil.
func (c *Client) UpsertFiles(ctx context.Context, repo, branch, message string, author Author, desired map[string][]byte, deletePaths []string) (string, error) {
	if branch == "" {
		branch = "main"
	}
	var changes []FileChange
	for p, raw := range desired {
		existing, err := c.GetFile(ctx, repo, p, branch)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", fmt.Errorf("checking %s: %w", p, err)
		}
		if existing != nil {
			cur, decErr := existing.Decoded()
			if decErr == nil && bytes.Equal(cur, raw) {
				continue
			}
			changes = append(changes, FileChange{
				Operation: "update",
				Path:      p,
				SHA:       existing.SHA,
				Content:   base64.StdEncoding.EncodeToString(raw),
			})
		} else {
			changes = append(changes, FileChange{
				Operation: "create",
				Path:      p,
				Content:   base64.StdEncoding.EncodeToString(raw),
			})
		}
	}
	for _, p := range deletePaths {
		existing, err := c.GetFile(ctx, repo, p, branch)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("checking delete %s: %w", p, err)
		}
		changes = append(changes, FileChange{
			Operation: "delete",
			Path:      p,
			SHA:       existing.SHA,
		})
	}
	if len(changes) == 0 {
		return "", nil
	}
	return c.ChangeFiles(ctx, repo, branch, message, author, changes)
}

// Label is a Gitea repository/PR label.
type Label struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

// PullRequest is a subset of Gitea's PR payload used by Booty, pr-gate, and
// deploy-watchdog.
type PullRequest struct {
	Number    int64   `json:"number"`
	Title     string  `json:"title"`
	Body      string  `json:"body"`
	State     string  `json:"state"`
	HTMLURL   string  `json:"html_url"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
	Labels    []Label `json:"labels"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
}

// ListPullRequests lists PRs in state ("open", "closed", "all").
func (c *Client) ListPullRequests(ctx context.Context, repo, state string, labelID int64) ([]PullRequest, error) {
	if state == "" {
		state = "open"
	}
	var all []PullRequest
	for page := 1; page <= 20; page++ {
		q := fmt.Sprintf("/api/v1/repos/%s/pulls?state=%s&limit=50&page=%d", repo, url.QueryEscape(state), page)
		if labelID > 0 {
			q += fmt.Sprintf("&labels=%d", labelID)
		}
		var batch []PullRequest
		if err := c.do(ctx, http.MethodGet, q, nil, &batch); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		all = append(all, batch...)
		if len(batch) < 50 {
			break
		}
	}
	return all, nil
}

// EnsureLabel finds or creates a repo label and returns its ID.
func (c *Client) EnsureLabel(ctx context.Context, repo, name, color, description string) (int64, error) {
	var labels []Label
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/labels?limit=100", repo), nil, &labels); err != nil {
		return 0, err
	}
	for _, l := range labels {
		if l.Name == name {
			return l.ID, nil
		}
	}
	var created Label
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/labels", repo), map[string]any{
		"name":        name,
		"color":       color,
		"description": description,
	}, &created)
	if err != nil {
		return 0, err
	}
	return created.ID, nil
}

// AddLabels attaches labelIDs to issue/PR number.
func (c *Client) AddLabels(ctx context.Context, repo string, number int64, labelIDs []int64) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/issues/%d/labels", repo, number), map[string]any{
		"labels": labelIDs,
	}, nil)
}

// Comment posts a comment on issue/PR number.
func (c *Client) Comment(ctx context.Context, repo string, number int64, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/issues/%d/comments", repo, number), map[string]any{
		"body": body,
	}, nil)
}

// ClosePR closes a pull request.
func (c *Client) ClosePR(ctx context.Context, repo string, number int64) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/repos/%s/pulls/%d", repo, number), map[string]any{
		"state": "closed",
	}, nil)
}

// MergePR squash-merges a pull request.
func (c *Client) MergePR(ctx context.Context, repo string, number int64) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/pulls/%d/merge", repo, number), map[string]any{
		"Do": "squash",
	}, nil)
}

// CommitInfo is a Gitea commit summary/detail.
type CommitInfo struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name  string `json:"name"`
			Email string `json:"email"`
			Date  string `json:"date"`
		} `json:"author"`
		Committer struct {
			Name  string `json:"name"`
			Email string `json:"email"`
			Date  string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Files []struct {
		Filename string `json:"filename"`
		Status   string `json:"status"`
	} `json:"files"`
}

// ListCommits lists recent commits on branch (default main).
func (c *Client) ListCommits(ctx context.Context, repo, branch string, limit int) ([]CommitInfo, error) {
	if branch == "" {
		branch = "main"
	}
	if limit <= 0 {
		limit = 50
	}
	var out []CommitInfo
	for page := 1; len(out) < limit && page <= 10; page++ {
		var batch []CommitInfo
		q := fmt.Sprintf("/api/v1/repos/%s/commits?sha=%s&limit=50&page=%d&stat=false&verification=false&files=false", repo, url.QueryEscape(branch), page)
		if err := c.do(ctx, http.MethodGet, q, nil, &batch); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		out = append(out, batch...)
		if len(batch) < 50 {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// GetCommit fetches commit detail including changed files and parents.
func (c *Client) GetCommit(ctx context.Context, repo, sha string) (*CommitInfo, error) {
	var ci CommitInfo
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/git/commits/%s?files=true&stat=false&verification=false", repo, url.PathEscape(sha)), nil, &ci)
	if err != nil {
		return nil, err
	}
	return &ci, nil
}

// CommitStatus is a single commit status check.
type CommitStatus struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

// GetCommitStatuses fetches combined statuses for sha.
func (c *Client) GetCommitStatuses(ctx context.Context, repo, sha string) ([]CommitStatus, error) {
	var resp struct {
		Statuses []CommitStatus `json:"statuses"`
	}
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/commits/%s/status", repo, url.PathEscape(sha)), nil, &resp)
	if err != nil {
		return nil, err
	}
	return resp.Statuses, nil
}

// PostCommitStatus posts a commit status check on sha.
func (c *Client) PostCommitStatus(ctx context.Context, repo, sha, state, statusContext, description string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/statuses/%s", repo, url.PathEscape(sha)), map[string]any{
		"state":       state,
		"context":     statusContext,
		"description": description,
	}, nil)
}

func escapePath(p string) string {
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
