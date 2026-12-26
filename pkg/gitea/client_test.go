package gitea

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientUpsertAndPRHelpers(t *testing.T) {
	files := map[string]string{
		"existing.yaml": "old: 1\n",
		"delete.yaml":   "bye: true\n",
	}
	var lastBatch struct {
		Branch  string       `json:"branch"`
		Message string       `json:"message"`
		Files   []FileChange `json:"files"`
	}
	var statusPosted map[string]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/healthz":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/"):
			p := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/")
			raw, ok := files[p]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(ContentEntry{
				Path:    p,
				SHA:     "sha-" + p,
				Content: base64.StdEncoding.EncodeToString([]byte(raw)),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			_ = json.NewDecoder(r.Body).Decode(&lastBatch)
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "abc123"}})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/statuses/"):
			_ = json.NewDecoder(r.Body).Decode(&statusPosted)
			w.WriteHeader(http.StatusCreated)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok123")
	ctx := context.Background()
	if err := c.Healthz(ctx); err != nil {
		t.Fatalf("Healthz: %v", err)
	}

	sha, err := c.UpsertFiles(ctx, "homelab/homelab", "main", "sync", Author{}, map[string][]byte{
		"existing.yaml": []byte("old: 1\n"), // unchanged -> skipped
		"new.yaml":      []byte("hello: world\n"),
	}, []string{"delete.yaml", "missing.yaml"})
	if err != nil {
		t.Fatalf("UpsertFiles: %v", err)
	}
	if sha != "abc123" {
		t.Fatalf("sha = %q, want abc123", sha)
	}
	if len(lastBatch.Files) != 2 {
		t.Fatalf("expected 2 changes (create new.yaml + delete delete.yaml), got %+v", lastBatch.Files)
	}

	if err := c.PostCommitStatus(ctx, "homelab/homelab", "deadbeef", "success", "pr-gate/soak", "soaked 3 days"); err != nil {
		t.Fatalf("PostCommitStatus: %v", err)
	}
	if statusPosted["state"] != "success" || statusPosted["context"] != "pr-gate/soak" {
		t.Fatalf("unexpected posted status: %+v", statusPosted)
	}
}

func TestClientBasicAuthBootstrapAndPRWorkflow(t *testing.T) {
	var (
		orgCreated  bool
		repoCreated bool
		labels      = []Label{{ID: 10, Name: "existing"}}
		addedLabels []int64
		commentBody string
		prClosed    bool
		prMerged    bool
		basicAuthOK bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); ok && u == "booty" && p == "pass123" {
			basicAuthOK = true
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/users/booty/tokens":
			_ = json.NewEncoder(w).Encode(map[string]string{"sha1": "minted-sha1-token"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/homelab":
			if !orgCreated {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs":
			orgCreated = true
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra":
			if !repoCreated {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs/homelab/repos":
			repoCreated = true
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra/pulls":
			_ = json.NewEncoder(w).Encode([]PullRequest{{Number: 7, Title: "chore: bump"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra/labels":
			_ = json.NewEncoder(w).Encode(labels)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/infra/labels":
			created := Label{ID: 11, Name: "pr-gate/flagged"}
			labels = append(labels, created)
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/infra/issues/7/labels":
			var body struct {
				Labels []int64 `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			addedLabels = body.Labels
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/infra/issues/7/comments":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			commentBody = body.Body
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/homelab/infra/pulls/7":
			prClosed = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/infra/pulls/7/merge":
			prMerged = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra/commits":
			_ = json.NewEncoder(w).Encode([]CommitInfo{{SHA: "c1"}, {SHA: "c2"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra/git/commits/c1":
			_ = json.NewEncoder(w).Encode(CommitInfo{SHA: "c1"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/infra/commits/c1/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []CommitStatus{{Context: "pr-gate/soak", Status: "success"}},
			})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	basic := NewBasic(srv.URL, "booty", "pass123")
	tok, err := basic.CreateToken(ctx, "booty", "booty-platform", []string{"write:repository"})
	if err != nil || tok != "minted-sha1-token" || !basicAuthOK {
		t.Fatalf("CreateToken: tok=%q basic=%v err=%v", tok, basicAuthOK, err)
	}

	c := New(srv.URL, tok)
	if err := c.EnsureOrg(ctx, "homelab", "desc"); err != nil {
		t.Fatalf("EnsureOrg create: %v", err)
	}
	if err := c.EnsureOrg(ctx, "homelab", "desc"); err != nil {
		t.Fatalf("EnsureOrg existing: %v", err)
	}
	created, err := c.EnsureRepo(ctx, "homelab", "infra", "desc")
	if err != nil || !created {
		t.Fatalf("EnsureRepo create: created=%v err=%v", created, err)
	}
	created, err = c.EnsureRepo(ctx, "homelab", "infra", "desc")
	if err != nil || created {
		t.Fatalf("EnsureRepo existing: created=%v err=%v", created, err)
	}

	prs, err := c.ListPullRequests(ctx, "homelab/infra", "", 10)
	if err != nil || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("ListPullRequests: %+v, %v", prs, err)
	}
	idExisting, err := c.EnsureLabel(ctx, "homelab/infra", "existing", "#fff", "")
	if err != nil || idExisting != 10 {
		t.Fatalf("EnsureLabel existing: %d, %v", idExisting, err)
	}
	idNew, err := c.EnsureLabel(ctx, "homelab/infra", "pr-gate/flagged", "#f59e0b", "held")
	if err != nil || idNew != 11 {
		t.Fatalf("EnsureLabel create: %d, %v", idNew, err)
	}
	if err := c.AddLabels(ctx, "homelab/infra", 7, []int64{idNew}); err != nil || len(addedLabels) != 1 {
		t.Fatalf("AddLabels: %v, added=%v", err, addedLabels)
	}
	if err := c.Comment(ctx, "homelab/infra", 7, "manual review required"); err != nil || commentBody != "manual review required" {
		t.Fatalf("Comment: %v, body=%q", err, commentBody)
	}
	if err := c.ClosePR(ctx, "homelab/infra", 7); err != nil || !prClosed {
		t.Fatalf("ClosePR: %v", err)
	}
	if err := c.MergePR(ctx, "homelab/infra", 7); err != nil || !prMerged {
		t.Fatalf("MergePR: %v", err)
	}

	commits, err := c.ListCommits(ctx, "homelab/infra", "", 1)
	if err != nil || len(commits) != 1 || commits[0].SHA != "c1" {
		t.Fatalf("ListCommits: %+v, %v", commits, err)
	}
	ci, err := c.GetCommit(ctx, "homelab/infra", "c1")
	if err != nil || ci.SHA != "c1" {
		t.Fatalf("GetCommit: %+v, %v", ci, err)
	}
	statuses, err := c.GetCommitStatuses(ctx, "homelab/infra", "c1")
	if err != nil || len(statuses) != 1 || statuses[0].Context != "pr-gate/soak" {
		t.Fatalf("GetCommitStatuses: %+v, %v", statuses, err)
	}
}

func TestClientRetryOn5xxAndNotFound(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/healthz":
			attempts++
			if attempts == 1 {
				http.Error(w, "transient", http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v1/repos/homelab/infra/contents/a/b.yaml":
			http.Error(w, "nope", http.StatusNotFound)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	if err := c.Healthz(context.Background()); err != nil || attempts != 2 {
		t.Fatalf("expected retry success on 2nd attempt: attempts=%d err=%v", attempts, err)
	}

	_, err := c.GetFile(context.Background(), "homelab/infra", "a/b.yaml", "main")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("unexpected APIError string: %q", err.Error())
	}

	// Unchanged UpsertFiles returns "", nil without committing.
	sha, err := c.UpsertFiles(context.Background(), "homelab/infra", "main", "noop", Author{}, nil, []string{"a/b.yaml"})
	if err != nil || sha != "" {
		t.Fatalf("expected empty sha on noop UpsertFiles, got sha=%q err=%v", sha, err)
	}
}
