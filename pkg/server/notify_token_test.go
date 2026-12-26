package server

import (
	"context"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

func TestEnsureNotifyTokenSecret(t *testing.T) {
	api, c, _ := fake.New(t)
	ctx := context.Background()
	if err := ensureNotifyTokenSecret(ctx, c, "tok1"); err != nil {
		t.Fatal(err)
	}
	sec, err := c.GetSecret(ctx, NotifyTokenNamespace, NotifyTokenSecret)
	if err != nil || string(sec.Data["token"]) != "tok1" {
		t.Fatalf("%v %v", sec.Data, err)
	}
	n := len(api.Writes())
	if err := ensureNotifyTokenSecret(ctx, c, "tok1"); err != nil || len(api.Writes()) != n {
		t.Fatalf("unchanged token rewritten: %v %v", err, api.Writes()[n:])
	}
	if err := ensureNotifyTokenSecret(ctx, c, "tok2"); err != nil {
		t.Fatal(err)
	}
	if sec, _ := c.GetSecret(ctx, NotifyTokenNamespace, NotifyTokenSecret); string(sec.Data["token"]) != "tok2" {
		t.Fatalf("rotated token not written: %q", sec.Data["token"])
	}
}
