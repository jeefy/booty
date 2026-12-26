package zfslab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/zfs/agent"
)

// agentBrowseErr serves one request through the agent's real browse-token
// guard and formats the refusal the way the lab sees it: bootyctl's
// "<METHOD> <path> (<code>): <msg>" (cmd/bootyctl/client.go), wrapped by
// labenv.Remote's ssh error.
func agentBrowseErr(t *testing.T, tokenFile, header string) error {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(agent.RequireBrowseToken(tokenFile, next))
	t.Cleanup(srv.Close)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/snapshots/list?dataset=tank%2Fdata", nil)
	if err != nil {
		t.Fatal(err)
	}
	if header != "" {
		req.Header.Set(agent.BrowseTokenHeader, header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var msg struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatalf("agent body %q: %v", body, err)
	}
	return fmt.Errorf("node1 (10.77.0.11): remote command: exit status 1: GET /api/zfs/snapshots/list?dataset=tank%%2Fdata (%d): %s", resp.StatusCode, msg.Error)
}

func TestBrowseTokenPending(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(dir, "token")
	if err := os.WriteFile(tok, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no token file", agentBrowseErr(t, filepath.Join(dir, "missing"), "x"), true},
		{"empty token file", agentBrowseErr(t, empty, "x"), true},
		{"wrong header", agentBrowseErr(t, tok, "wrong"), false},
		{"not mounted", errors.New("node1 (10.77.0.11): remote command: exit status 1: GET /api/zfs/snapshots/browse?dataset=tank%2Fdata (409): tank/data is not mounted"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BrowseTokenPending(tc.err); got != tc.want {
				t.Errorf("BrowseTokenPending(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	if err := agentBrowseErr(t, tok, "s3cret"); err != nil {
		t.Fatalf("right token: %v", err)
	}
}

func TestWaitBrowseToken(t *testing.T) {
	pending := agentBrowseErr(t, filepath.Join(t.TempDir(), "missing"), "x")
	conflict := errors.New("GET /api/zfs/snapshots/list?dataset=tank%2Fdata (409): tank/data is not mounted")
	script := func(errs ...error) func(context.Context) error {
		return func(context.Context) error {
			if len(errs) == 0 {
				return pending
			}
			err := errs[0]
			errs = errs[1:]
			return err
		}
	}
	ctx := context.Background()

	tries, err := WaitBrowseToken(ctx, time.Minute, time.Millisecond, script(pending, pending, nil))
	if err != nil || tries != 3 {
		t.Errorf("pending twice then ok: tries=%d err=%v, want 3 <nil>", tries, err)
	}

	tries, err = WaitBrowseToken(ctx, time.Minute, time.Millisecond, script(pending, conflict))
	if !errors.Is(err, conflict) || errors.Is(err, ErrBrowseToken) || tries != 2 {
		t.Errorf("pending then 409: tries=%d err=%v, want 2 and the 409", tries, err)
	}

	tries, err = WaitBrowseToken(ctx, 30*time.Millisecond, time.Millisecond, script())
	if !errors.Is(err, ErrBrowseToken) || !strings.Contains(err.Error(), "no browse token provisioned") || tries < 2 {
		t.Errorf("always pending: tries=%d err=%v, want an ErrBrowseToken carrying the 503", tries, err)
	}

	tries, err = WaitBrowseToken(ctx, time.Minute, time.Millisecond, script(nil))
	if err != nil || tries != 1 {
		t.Errorf("ok at once: tries=%d err=%v, want 1 <nil>", tries, err)
	}
}
