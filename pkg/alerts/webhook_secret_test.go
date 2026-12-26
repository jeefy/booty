package alerts

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

func TestWebhookSecretSeparateFromID(t *testing.T) {
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	saved, err := mgr.UpsertReceiver(ctx, nil, Receiver{Name: "n", Type: TypeNtfy, Topic: "t", WebhookSecret: "chosen"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.WebhookSecret != "" {
		t.Fatal("secret returned")
	}
	full, _ := mgr.GetReceiver(saved.ID)
	if full.WebhookSecret == "chosen" || len(full.WebhookSecret) != 64 || strings.Contains(full.WebhookSecret, saved.ID) {
		t.Fatalf("secret %q", full.WebhookSecret)
	}
	if _, ok := mgr.ReceiverByWebhookSecret(saved.ID); ok {
		t.Fatal("receiver id authenticates the bridge")
	}
	if r, ok := mgr.ReceiverByWebhookSecret(full.WebhookSecret); !ok || r.ID != saved.ID {
		t.Fatal("secret lookup failed")
	}
	for _, r := range mgr.ListReceivers() {
		if r.WebhookSecret != "" {
			t.Fatal("list leaks secret")
		}
	}
	// An update keeps the secret; an unknown caller-chosen ID is refused.
	if _, err := mgr.UpsertReceiver(ctx, nil, Receiver{ID: saved.ID, Name: "n2", Type: TypeNtfy, Topic: "t"}); err != nil {
		t.Fatal(err)
	}
	if again, _ := mgr.GetReceiver(saved.ID); again.WebhookSecret != full.WebhookSecret {
		t.Fatal("secret rotated on update")
	}
	if _, err := mgr.UpsertReceiver(ctx, nil, Receiver{ID: "mine", Name: "x", Type: TypeNtfy, Topic: "t"}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("caller-chosen id: %v", err)
	}
}
