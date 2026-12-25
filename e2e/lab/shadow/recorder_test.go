package shadow

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/kubeadm"
)

// TestKubeconfigReachesRecorder proves the kubeconfig the recorder writes is
// one Booty's --kubeconfig path accepts (kubeadm.ParseKubeconfig, then
// k8s.New as pkg/server/platform.go kubeconfigClient does), and that the
// fake records the notify-token Secret upsert as a write.
func TestKubeconfigReachesRecorder(t *testing.T) {
	api, _, srv := fake.New(t)
	path := filepath.Join(t.TempDir(), RecorderKubeconfig)
	if err := WriteKubeconfig(path, srv.URL, srv.Certificate(), api.Token); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("kubeconfig mode: %v %v", fi, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := kubeadm.ParseKubeconfig(raw, filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	c := k8s.New(kubeadm.NewClient(cfg))
	ctx := context.Background()
	if _, err := c.GetSecret(ctx, "renovate", "booty-notify-token"); !k8s.IsNotFound(err) {
		t.Fatalf("GetSecret = %v, want not found", err)
	}
	if len(api.Writes()) != 0 {
		t.Fatalf("a GET counted as a write: %q", api.Writes())
	}
	_ = c.UpsertSecret(ctx, k8s.Secret{Namespace: "renovate", Name: "booty-notify-token", Data: map[string][]byte{"token": []byte("x")}})
	w := api.Writes()
	if len(w) != 1 || w[0] != NotifyTokenWrite {
		t.Fatalf("Writes = %q, want [%q]", w, NotifyTokenWrite)
	}
}

func TestSplitWrites(t *testing.T) {
	r := Requests{Writes: []string{"POST /b", NotifyTokenWrite, "DELETE /a", NotifyTokenWrite, "POST /b", NotifyTokenWrite + "x"}}
	other, notify := r.SplitWrites()
	if want := []string{"DELETE /a", NotifyTokenWrite + "x", "POST /b"}; !slices.Equal(other, want) || !notify {
		t.Errorf("SplitWrites = %q, %v; want %q, true", other, notify, want)
	}
	other, notify = Requests{Writes: []string{"POST /b"}}.SplitWrites()
	if !slices.Equal(other, []string{"POST /b"}) || notify {
		t.Errorf("SplitWrites without the notify token = %q, %v", other, notify)
	}
	if other, notify = (Requests{}).SplitWrites(); other != nil || notify {
		t.Errorf("SplitWrites of nothing = %q, %v", other, notify)
	}
}

func TestRequestsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), RecorderRequests)
	want := Requests{Seen: []string{"GET /a", "PATCH /b"}, Writes: []string{"PATCH /b"}}
	if err := SaveRequests(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRequests(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Seen, want.Seen) || !slices.Equal(got.Writes, want.Writes) {
		t.Fatalf("got %+v", got)
	}
	if _, err := LoadRequests(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
}
