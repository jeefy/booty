package fleet_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
)

// TestClientRefreshesTokenAfterForbidden checks that a role Dex grants
// Booty's identity later (F16's upgrade) takes effect at once: a cached
// token that gets 401 or 403 is dropped, and the call is sent once more
// with a new token. A new token that is refused stays cached.
func TestClientRefreshesTokenAfterForbidden(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Mu.Lock()
	fk.Groups = []string{"flightctl-operator", "flightctl-installer"}
	fk.Mu.Unlock()
	if _, err := c.ResumeDevice(ctx, "ws1"); err == nil {
		t.Fatal("resume as operator and installer succeeded, want 403")
	}
	// The new token carries the groups Dex grants now, so it stays
	// cached for the calls they allow.
	if _, err := c.GetDevice(ctx, "ws1"); err != nil {
		t.Fatalf("get as operator: %v", err)
	}
	fk.Mu.Lock()
	if fk.Tokens != 1 {
		t.Errorf("the client fetched %d tokens for a refused call and an allowed one, want 1", fk.Tokens)
	}
	fk.Mu.Unlock()
	// A cached token that is refused gets one retry with a new token, and
	// the new token's refusal is the answer.
	if _, err := c.ResumeDevice(ctx, "ws1"); err == nil {
		t.Fatal("second resume as operator and installer succeeded, want 403")
	}
	fk.Mu.Lock()
	if fk.Tokens != 2 {
		t.Errorf("the client fetched %d tokens after a refused cached token, want 2", fk.Tokens)
	}
	fk.Groups = []string{"flightctl-org-admin"}
	minted := fk.Tokens
	fk.Mu.Unlock()
	if _, err := c.ResumeDevice(ctx, "ws1"); err != nil {
		t.Fatalf("resume after the org-admin grant: %v", err)
	}
	fk.Mu.Lock()
	defer fk.Mu.Unlock()
	if fk.Tokens != minted+1 {
		t.Errorf("the client fetched %d tokens after the grant, want 1", fk.Tokens-minted)
	}
}

// TestDialConsoleDropsRefusedToken checks that a cached token the console
// refuses is dropped, so the next dial fetches one with the current
// groups.
func TestDialConsoleDropsRefusedToken(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Mu.Lock()
	fk.Groups = []string{"flightctl-viewer"}
	fk.Mu.Unlock()
	if _, err := c.GetDevice(ctx, "ws1"); err != nil {
		t.Fatal(err)
	}
	var ae *fleet.APIError
	if _, err := c.DialConsole(ctx, "ws1", fleet.ConsoleMetadata{TTY: true}); !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("dial as viewer = %v, want 403", err)
	}
	fk.Mu.Lock()
	fk.Groups = []string{"flightctl-org-admin"}
	fk.Mu.Unlock()
	conn, err := c.DialConsole(ctx, "ws1", fleet.ConsoleMetadata{TTY: true})
	if err != nil {
		t.Fatalf("dial after the grant: %v", err)
	}
	_ = conn.Close()
	fk.Mu.Lock()
	defer fk.Mu.Unlock()
	if fk.Tokens != 2 {
		t.Errorf("the client fetched %d tokens, want 2", fk.Tokens)
	}
}

// TestClientKeepsOtherErrors checks that only 401 and 403 drop the token
// and resend: a 404 is sent once and keeps the cached token.
func TestClientKeepsOtherErrors(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	if _, err := c.Version(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetDevice(ctx, "missing"); !fleet.IsNotFound(err) {
		t.Fatalf("GetDevice(missing) = %v, want 404", err)
	}
	fk.Mu.Lock()
	defer fk.Mu.Unlock()
	n := 0
	for _, r := range fk.Requests {
		if r == "GET /api/v1/devices/missing" {
			n++
		}
	}
	if fk.Tokens != 1 || n != 1 {
		t.Errorf("tokens = %d, GETs = %d (%v), want 1 and 1", fk.Tokens, n, fk.Requests)
	}
}

// TestClientKeepsForbiddenWhenIssuerFails checks that a refused cached
// token whose renewal fails answers with the 403 and stays cached.
func TestClientKeepsForbiddenWhenIssuerFails(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Mu.Lock()
	fk.Groups = []string{"flightctl-viewer"}
	fk.Mu.Unlock()
	if _, err := c.GetDevice(ctx, "ws1"); err != nil {
		t.Fatal(err)
	}
	fk.Mu.Lock()
	fk.FailToken = true
	fk.Mu.Unlock()
	var ae *fleet.APIError
	_, err := c.ResumeDevice(ctx, "ws1")
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("resume = %v, want the 403", err)
	}
	if !strings.Contains(err.Error(), "fetching a new token failed") {
		t.Errorf("resume = %v, want the issuer's error attached", err)
	}
	if _, err := c.GetDevice(ctx, "ws1"); err != nil {
		t.Fatalf("get with the old token: %v", err)
	}
}

// TestFakeChecksIDTAgainstGroups checks that the fake's token "idt",
// minted while Groups was nil, is checked against Groups once they are
// set.
func TestFakeChecksIDTAgainstGroups(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	fk.AddDevice("ws1", nil, "Online", time.Now())
	if _, err := c.GetDevice(ctx, "ws1"); err != nil {
		t.Fatal(err)
	}
	fk.Mu.Lock()
	fk.Groups = []string{"flightctl-viewer"}
	fk.Mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fk.URL+"/api/v1/deviceactions/resume", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer idt")
	res, err := fk.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("resume with idt as viewer = %d, want 403", res.StatusCode)
	}
}
