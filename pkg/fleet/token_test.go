package fleet_test

import (
	"context"
	"testing"
	"time"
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
