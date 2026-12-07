//go:build zfsintegration

package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func (r itRunner) RunReader(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	n, a := r.argv(name, args)
	return zexec.HostRunner{}.RunReader(ctx, in, n, a...)
}

func (r itRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	n, a := r.argv(name, args)
	return zexec.HostRunner{}.Stream(ctx, n, a...)
}

// TestIntegrationProtection: policy snapshots and owned-only pruning,
// resumable replication between two file-backed pools through a fake ssh
// that runs the remote command locally, and snapshot browse/diff.
func TestIntegrationProtection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sudo := os.Getenv("ZFS_SUDO") == "1"
	if !sudo && os.Geteuid() != 0 {
		t.Skip("needs root or ZFS_SUDO=1")
	}
	dir := t.TempDir()
	mnt := filepath.Join(dir, "mnt")
	r := itRunner{sudo: sudo, altroot: mnt}
	src, dst := fmt.Sprintf("bootysrc%d", os.Getpid()), fmt.Sprintf("bootydst%d", os.Getpid())
	for _, p := range []string{src, dst} {
		f := filepath.Join(dir, p)
		_ = os.WriteFile(f, nil, 0o600)
		_ = os.Truncate(f, 128<<20)
		if _, err := r.Run(ctx, "zpool", "create", p, f); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.Run(context.Background(), "zpool", "destroy", "-f", p) })
	}
	if _, err := r.Run(ctx, "zfs", "create", src+"/data"); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if _, err := r.RunInput(ctx, []byte(body), "sh", "-c", "cat > "+filepath.Join(mnt, src, "data", name)); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "one")

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	kube := newMemKube()
	ssh := filepath.Join(dir, "fakessh")
	_ = os.WriteFile(ssh, []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done; shift 2; exec sh -c \"$*\"\n"), 0o755)
	a := &Agent{Node: "n1", Runner: r, Host: Host{Root: "/"}, Kube: kube, Cluster: &fakeCluster{},
		SSHCommand: ssh, SSHDir: filepath.Join(dir, "ssh"), Now: func() time.Time { return now }}

	// Policy: hourly keep 2; a foreign snapshot that looks like ours stays.
	if _, err := r.Run(ctx, "zfs", "snapshot", src+"/data@autosnap_2026-12-01_01:00:00_hourly"); err != nil {
		t.Fatal(err)
	}
	kube.put(KindPolicy, "ns/p", zfsv1.ZFSSnapshotPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec: zfsv1.ZFSSnapshotPolicySpec{TargetSelector: zfsv1.TargetSelector{NodeName: "n1", DatasetPatterns: []string{src + "/data"}}, Retention: zfsv1.Retention{Hourly: 2}, UseBookmarks: true}})
	for h := 0; h < 4; h++ {
		now = time.Date(2026, 12, 1, 10+h, 0, 0, 0, time.UTC)
		if err := a.ReconcilePolicies(ctx); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := zexec.ListSnapshots(ctx, r, src+"/data", PropPolicy)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range snaps {
		names = append(names, s.Short())
	}
	want := "autosnap_2026-12-01_01:00:00_hourly autosnap_2026-12-01_12:00:00_hourly autosnap_2026-12-01_13:00:00_hourly"
	if strings.Join(names, " ") != want {
		t.Fatalf("snapshots %v", names)
	}

	// Browse and diff.
	write("b.txt", "two")
	h := a.BrowseHandler(0)
	w := get(h, "/api/v1/snapshots/file?dataset="+src+"/data&snapshot=autosnap_2026-12-01_13:00:00_hourly&path=a.txt")
	if w.Code != 200 || w.Body.String() != "one" {
		t.Errorf("file: %d %s", w.Code, w.Body)
	}
	w = get(h, "/api/v1/snapshots/diff?dataset="+src+"/data&from=autosnap_2026-12-01_13:00:00_hourly")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "b.txt") {
		t.Errorf("diff: %d %s", w.Code, w.Body)
	}

	// Replication: full then incremental.
	kube.secrets[DefaultNamespace+"/k"] = map[string][]byte{SecretSSHKey: []byte("x"), SecretKnownHosts: []byte("localhost x")}
	kube.put(KindPipeline, "ns/r", zfsv1.ZFSReplicationPipeline{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "u"},
		Spec: zfsv1.ZFSReplicationPipelineSpec{Source: zfsv1.ReplicationEndpoint{NodeName: "n1", Dataset: src + "/data"},
			Target:     zfsv1.ReplicationEndpoint{Dataset: dst + "/data", SSH: &zfsv1.SSHEndpoint{Host: "localhost", SecretName: "k"}},
			Compressed: true, Resumable: true, Schedule: "* * * * *"}})
	for i := 0; i < 2; i++ {
		now = now.Add(2 * time.Minute)
		if i == 1 {
			write("c.txt", "three")
		}
		if err := a.ReconcileReplication(ctx); err != nil {
			t.Fatal(err)
		}
		a.WaitJobs()
		var p zfsv1.ZFSReplicationPipeline
		_ = kube.Get(ctx, KindPipeline, "ns/r", &p)
		if p.Status.State != ReplIdle {
			t.Fatalf("run %d: %+v", i, p.Status)
		}
	}
	out, err := r.Run(ctx, "cat", filepath.Join(mnt, dst, "data", "c.txt"))
	if err != nil {
		// receive -u leaves it unmounted; mount and retry.
		_, _ = r.Run(ctx, "zfs", "mount", dst+"/data")
		out, err = r.Run(ctx, "cat", filepath.Join(mnt, dst, "data", "c.txt"))
	}
	if err != nil || string(out) != "three" {
		t.Errorf("replicated content %q %v", out, err)
	}
}
