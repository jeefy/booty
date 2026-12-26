package agent

import (
	"context"
	"testing"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func TestSealTangPinsThumbprint(t *testing.T) {
	r := zexec.NewFakeRunner()
	// Only the pinned form (no -y) has a response: trust on first use fails.
	r.Set(`clevis encrypt tang {"thp":"AbCdEfGhIjKlMnOpQrSt","url":"http://tang.lan"}`, []byte("eyJ.a.b.c.d\n"), nil)
	a := &Agent{Runner: r}
	jwe, err := a.seal(context.Background(), []byte("k"), zfsv1.Encryption{KeyProvider: "tang-clevis",
		KeyRef: &zfsv1.KeyRef{TangURL: "http://tang.lan", TangThumbprint: "AbCdEfGhIjKlMnOpQrSt"}})
	if err != nil || jwe != "eyJ.a.b.c.d" {
		t.Fatalf("%q %v (calls %v)", jwe, err, r.Calls)
	}
}

func TestSealTangWithoutThumbprintRefused(t *testing.T) {
	r := zexec.NewFakeRunner()
	a := &Agent{Runner: r}
	_, err := a.seal(context.Background(), []byte("k"), zfsv1.Encryption{KeyProvider: "tang-clevis", KeyRef: &zfsv1.KeyRef{TangURL: "http://tang.lan"}})
	if err == nil || len(r.Calls) != 0 {
		t.Fatalf("sealed without a pinned key: %v %v", err, r.Calls)
	}
}
