package agent

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func runJob(t *testing.T, spec zfsv1.ZFSJobSpec, ann map[string]string) (zfsv1.ZFSJob, []string) {
	t.Helper()
	a, kube, r := newTestAgent(t)
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	r.Set("zpool trim -w bootyfx", nil, nil)
	before := len(r.CallsSnapshot())
	kube.put(KindJob, "ns/j1", zfsv1.ZFSJob{ObjectMeta: metav1.ObjectMeta{Name: "j1", Namespace: "ns", UID: "u1", Annotations: ann}, Spec: spec})
	if err := a.ReconcileJobs(ctx); err != nil {
		t.Fatal(err)
	}
	a.WaitJobs()
	var j zfsv1.ZFSJob
	if err := kube.Get(ctx, KindJob, "ns/j1", &j); err != nil {
		t.Fatal(err)
	}
	return j, r.CallsSnapshot()[before:]
}

func poolJob(action string) zfsv1.ZFSJobSpec {
	return zfsv1.ZFSJobSpec{NodeName: "n1", Action: zfsv1.JobAction(action), TargetRef: zfsv1.TargetRef{Kind: KindPool, Name: "n1-bootyfx"}}
}

func TestJobRuns(t *testing.T) {
	j, calls := runJob(t, poolJob("pool.trim"), map[string]string{AnnotationRequestedBy: "alice"})
	if j.Status.Phase != zfsv1.JobSucceeded || j.Status.RenderedCLI != "zpool trim -w bootyfx" || j.Status.AuditActor != "alice" {
		t.Fatalf("status %+v", j.Status)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "zpool trim -w bootyfx") {
		t.Errorf("calls %v", calls)
	}
}

func TestJobDryRun(t *testing.T) {
	s := poolJob("pool.trim")
	s.DryRun = true
	j, calls := runJob(t, s, nil)
	if j.Status.Phase != zfsv1.JobSucceeded || j.Status.RenderedCLI == "" {
		t.Fatalf("status %+v", j.Status)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "zpool trim") {
			t.Errorf("dry run executed %q", c)
		}
	}
}

func TestJobDestructiveNeedsConfirm(t *testing.T) {
	j, calls := runJob(t, poolJob("pool.export"), nil)
	if j.Status.Phase != zfsv1.JobFailed || !strings.Contains(j.Status.Message, "confirm") {
		t.Fatalf("status %+v", j.Status)
	}
	for _, c := range calls {
		if strings.Contains(c, "export") {
			t.Errorf("ran %q", c)
		}
	}
}

func TestJobWrongNode(t *testing.T) {
	s := poolJob("pool.trim")
	s.TargetRef.Name = "missing"
	j, _ := runJob(t, s, nil)
	if j.Status.Phase != zfsv1.JobFailed {
		t.Fatalf("status %+v", j.Status)
	}
}

func TestDesiredDatasetCreateWithSecretKey(t *testing.T) {
	a, kube, r := newTestAgent(t)
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	raw := []byte("0123456789abcdef0123456789abcdef")
	kube.secrets["booty-zfs/k"] = map[string][]byte{"key": raw}
	kube.put(KindDataset, "new", zfsv1.ZFSDataset{ObjectMeta: metav1.ObjectMeta{Name: "new"}, Spec: zfsv1.ZFSDatasetSpec{NodeName: "n1", PoolRef: "n1-bootyfx", Path: "bootyfx/new",
		Encryption: &zfsv1.Encryption{Enabled: true, KeyProvider: "kubernetes-secret", KeyRef: &zfsv1.KeyRef{SecretName: "k", SecretKey: "key"}}}})
	create := "zfs create -o encryption=aes-256-gcm -o keyformat=hex -o keylocation=prompt bootyfx/new"
	r.Set(create, nil, nil)
	before := len(r.CallsSnapshot())
	if err := a.ReconcileDesired(ctx); err != nil {
		t.Fatal(err)
	}
	calls := r.CallsSnapshot()
	var idx = -1
	for i := before; i < len(calls); i++ {
		if calls[i] == create {
			idx = i
		} else if !strings.HasPrefix(calls[i], "zfs get") {
			t.Errorf("unexpected call %q (adopted objects must be left alone)", calls[i])
		}
	}
	if idx < 0 || string(r.Inputs[idx]) != hex.EncodeToString(raw)+"\n" {
		t.Fatalf("create not run with key: %v", calls[before:])
	}
	var d zfsv1.ZFSDataset
	_ = kube.Get(ctx, KindDataset, "new", &d)
	found := false
	for _, c := range d.Status.Conditions {
		if c.Type == CondReconciled && c.Reason == "Created" {
			found = true
		}
	}
	if !found {
		t.Errorf("conds %+v", d.Status.Conditions)
	}
}
