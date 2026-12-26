//go:build zfsintegration

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// itRunner runs as root (sudo -n with ZFS_SUDO=1) and adds -R altroot to
// zpool create so test datasets never mount on the host's /.
type itRunner struct {
	sudo    bool
	altroot string
}

func (r itRunner) argv(name string, args []string) (string, []string) {
	if name == "zpool" && len(args) > 0 && args[0] == "create" {
		args = append([]string{"create", "-R", r.altroot}, args[1:]...)
	}
	if r.sudo {
		return "sudo", append([]string{"-n", name}, args...)
	}
	return name, args
}

func (r itRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	n, a := r.argv(name, args)
	return zexec.HostRunner{}.Run(ctx, n, a...)
}

func (r itRunner) RunInput(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	n, a := r.argv(name, args)
	return zexec.HostRunner{}.RunInput(ctx, in, n, a...)
}

func cond(cs []metav1.Condition, typ string) metav1.Condition {
	for _, c := range cs {
		if c.Type == typ {
			return c
		}
	}
	return metav1.Condition{}
}

// TestIntegrationAgentCreateExpandJobs drives the agent against real ZFS:
// desired-state pool create and expand, an encrypted dataset keyed from a
// Secret, and ZFSJobs (scrub with progress, checkpoint, guarded export,
// unlock after unload).
func TestIntegrationAgentCreateExpandJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sudo := os.Getenv("ZFS_SUDO") == "1"
	if !sudo && os.Geteuid() != 0 {
		t.Skip("needs root or ZFS_SUDO=1")
	}
	dir := t.TempDir()
	r := itRunner{sudo: sudo, altroot: filepath.Join(dir, "mnt")}
	pool := fmt.Sprintf("bootyag%d", os.Getpid())
	var devs []string
	for i := range 4 {
		p := filepath.Join(dir, fmt.Sprintf("d%d", i))
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, 128<<20); err != nil {
			t.Fatal(err)
		}
		devs = append(devs, p)
	}
	t.Cleanup(func() { _, _ = r.Run(context.Background(), "zpool", "destroy", "-f", pool) })

	kube := newMemKube()
	a := &Agent{Node: "n1", Runner: r, Host: Host{Root: "/"}, Kube: kube, PollInterval: 200 * time.Millisecond, SMARTInterval: time.Hour}
	step := func() {
		t.Helper()
		if err := a.Reconcile(ctx); err != nil {
			t.Logf("reconcile: %v", err)
		}
		if err := a.ReconcileDesired(ctx); err != nil {
			t.Fatal(err)
		}
		_ = a.Reconcile(ctx)
	}
	ashift := int32(12)
	ps := zfsv1.ZFSPoolSpec{NodeName: "n1", PoolName: pool, Ashift: &ashift, Vdevs: []zfsv1.Vdev{{Layout: "mirror", Devices: devs[:2]}}}
	kube.put(KindPool, "p", zfsv1.ZFSPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: ps})
	step()
	var p zfsv1.ZFSPool
	_ = kube.Get(ctx, KindPool, "p", &p)
	if c := cond(p.Status.Conditions, CondReconciled); c.Reason != "Created" {
		t.Fatalf("create: %+v", c)
	}
	size1 := p.Status.SizeBytes

	// Expand with a second mirror.
	ps.Vdevs = append(ps.Vdevs, zfsv1.Vdev{Layout: "mirror", Devices: devs[2:]})
	p.Spec = ps
	kube.put(KindPool, "p", p)
	step()
	_ = kube.Get(ctx, KindPool, "p", &p)
	if c := cond(p.Status.Conditions, CondReconciled); c.Reason != "Updated" || p.Status.SizeBytes <= size1 {
		t.Fatalf("expand: %+v size %d -> %d", c, size1, p.Status.SizeBytes)
	}
	step()
	_ = kube.Get(ctx, KindPool, "p", &p)
	if c := cond(p.Status.Conditions, CondReconciled); c.Reason != "InSync" {
		t.Fatalf("in sync: %+v", c)
	}

	// Encrypted dataset from a Secret.
	kube.secrets["booty-zfs/k"] = map[string][]byte{"key": []byte("0123456789abcdef0123456789abcdef")}
	kube.put(KindDataset, "ds", zfsv1.ZFSDataset{ObjectMeta: metav1.ObjectMeta{Name: "ds"}, Spec: zfsv1.ZFSDatasetSpec{NodeName: "n1", PoolRef: "p", Path: pool + "/sec",
		Properties: &zfsv1.DatasetProperties{Compression: "zstd"},
		Encryption: &zfsv1.Encryption{Enabled: true, KeyProvider: "kubernetes-secret", KeyRef: &zfsv1.KeyRef{SecretName: "k", SecretKey: "key"}}}})
	step()
	var d zfsv1.ZFSDataset
	_ = kube.Get(ctx, KindDataset, "ds", &d)
	if c := cond(d.Status.Conditions, CondReconciled); c.Reason != "Created" {
		t.Fatalf("dataset: %+v", c)
	}
	step()
	_ = kube.Get(ctx, KindDataset, "ds", &d)
	if d.Status.KeyStatus != "available" {
		t.Fatalf("keystatus %q", d.Status.KeyStatus)
	}

	job := func(name string, spec zfsv1.ZFSJobSpec) zfsv1.ZFSJob {
		t.Helper()
		spec.NodeName = "n1"
		kube.put(KindJob, "ns/"+name, zfsv1.ZFSJob{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name)}, Spec: spec})
		if err := a.ReconcileJobs(ctx); err != nil {
			t.Fatal(err)
		}
		a.WaitJobs()
		var j zfsv1.ZFSJob
		_ = kube.Get(ctx, KindJob, "ns/"+name, &j)
		return j
	}
	poolRef := zfsv1.TargetRef{Kind: KindPool, Name: "p"}
	if j := job("scrub", zfsv1.ZFSJobSpec{Action: "pool.scrub", TargetRef: poolRef}); j.Status.Phase != zfsv1.JobSucceeded || j.Status.ProgressPct != "100.00" {
		t.Errorf("scrub: %+v", j.Status)
	}
	if j := job("ckpt", zfsv1.ZFSJobSpec{Action: "pool.checkpoint", TargetRef: poolRef}); j.Status.Phase != zfsv1.JobSucceeded {
		t.Errorf("checkpoint: %+v", j.Status)
	}
	if j := job("exp", zfsv1.ZFSJobSpec{Action: "pool.export", TargetRef: poolRef}); j.Status.Phase != zfsv1.JobFailed {
		t.Errorf("unconfirmed export ran: %+v", j.Status)
	}
	if j := job("exp-dry", zfsv1.ZFSJobSpec{Action: "pool.export", TargetRef: poolRef, Confirm: pool, DryRun: true}); j.Status.Phase != zfsv1.JobSucceeded || j.Status.RenderedCLI != "zpool export "+pool {
		t.Errorf("dry export: %+v", j.Status)
	}
	if _, err := r.Run(ctx, "zfs", "unmount", pool+"/sec"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, "zfs", "unload-key", pool+"/sec"); err != nil {
		t.Fatal(err)
	}
	if j := job("unlock", zfsv1.ZFSJobSpec{Action: "dataset.unlock", TargetRef: zfsv1.TargetRef{Kind: KindDataset, Name: "ds"}}); j.Status.Phase != zfsv1.JobSucceeded {
		t.Errorf("unlock: %+v", j.Status)
	}
	out, _ := r.Run(ctx, "zfs", "get", "-Hp", "-o", "value", "keystatus,mounted", pool+"/sec")
	if got := string(out); got != "available\nyes\n" {
		t.Errorf("after unlock: %q", got)
	}
}
