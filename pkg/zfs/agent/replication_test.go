package agent

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

func replAgent(t *testing.T) (*Agent, *memKube, *zexec.FakeRunner, string) {
	t.Helper()
	r := zexec.NewFakeRunner()
	kube := newMemKube()
	now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	a := &Agent{Node: "n1", Runner: r, Kube: kube, Host: Host{Root: t.TempDir()}, SSHDir: "/ssh", Now: func() time.Time { return now }, Cluster: &fakeCluster{}}
	kube.secrets[DefaultNamespace+"/repl-key"] = map[string][]byte{SecretSSHKey: []byte("KEY"), SecretKnownHosts: []byte("10.0.0.2 ssh-ed25519 AAAA")}
	dir := "/ssh/u1-ns-p"
	ssh := "ssh -i " + dir + "/id -o IdentitiesOnly=yes -o UserKnownHostsFile=" + dir + "/known_hosts -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=4 -p 22 -l root -- 10.0.0.2 "
	kube.put(KindPipeline, "ns/p", zfsv1.ZFSReplicationPipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "u1", CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))},
		Spec: zfsv1.ZFSReplicationPipelineSpec{
			Source:       zfsv1.ReplicationEndpoint{NodeName: "n1", Dataset: "tank/a"},
			Target:       zfsv1.ReplicationEndpoint{NodeName: "n2", Dataset: "backup/a", SSH: &zfsv1.SSHEndpoint{SecretName: "repl-key"}},
			RawEncrypted: true, Compressed: true, Resumable: true, RPOTargetSeconds: 600,
		},
	})
	return a, kube, r, ssh
}

func q(argv ...string) string { return plan.Quote(argv) }

func getPipeline(t *testing.T, kube *memKube) zfsv1.ZFSReplicationPipeline {
	t.Helper()
	var p zfsv1.ZFSReplicationPipeline
	if err := kube.Get(context.Background(), KindPipeline, "ns/p", &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplicationIncremental(t *testing.T) {
	a, kube, r, ssh := replAgent(t)
	r.Set(ssh+q("zfs", "get", "-H", "-p", "-o", "value", "receive_resume_token", "backup/a"), []byte("-\n"), nil)
	r.Set("zfs "+strings.Join(zexec.SnapshotArgs("tank/a", PropReplication), " "), []byte(
		"tank/a@booty-repl_p_20261201T100000Z\t11\t1796119200\tns/p\n"+
			"tank/a@booty-repl_p_20261201T101500Z\t12\t1796120100\tns/p\n"+
			"tank/a@unrelated\t13\t1796120200\t-\n"), nil)
	r.Set(ssh+q(append([]string{"zfs"}, zexec.SnapshotArgs("backup/a", "")...)...), []byte(
		"backup/a@booty-repl_p_20261201T100000Z\t11\t1796119200\tsnapshot\n"+
			"backup/a@booty-repl_p_20261201T101500Z\t12\t1796120100\tsnapshot\n"), nil)
	newSnap := "tank/a@booty-repl_p_20261201T103000Z"
	r.Set("zfs snapshot -o storage.bluefin.io:replication=ns/p "+newSnap, nil, nil)
	r.Set("zfs send -w -c -i @booty-repl_p_20261201T101500Z "+newSnap, bytes.Repeat([]byte("x"), 1000), nil)
	r.Set(ssh+q("zfs", "receive", "-s", "-u", "-F", "backup/a"), nil, nil)
	r.Set("zfs destroy tank/a@booty-repl_p_20261201T100000Z", nil, nil)
	r.Set(ssh+q("zfs", "destroy", "backup/a@booty-repl_p_20261201T100000Z"), nil, nil)

	if err := a.ReconcileReplication(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.WaitJobs()
	p := getPipeline(t, kube)
	st := p.Status
	if st.State != ReplIdle || st.LastTransferBytes != 1000 || st.LastSnapshot != "booty-repl_p_20261201T103000Z" || st.LagSeconds != 0 || st.RPOBreached || st.ResumeTokenPresent {
		t.Fatalf("status %+v", st)
	}
	if c := meta.FindStatusCondition(st.Conditions, CondReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("conditions %+v", st.Conditions)
	}
	calls := strings.Join(r.CallsSnapshot(), "\n")
	if strings.Contains(calls, "destroy tank/a@unrelated") || strings.Contains(calls, "destroy tank/a@booty-repl_p_20261201T101500Z") {
		t.Errorf("pruned too much:\n%s", calls)
	}
	if r.Inputs == nil {
		t.Fatal("no stdin recorded")
	}
	var got int
	for _, in := range r.Inputs {
		got += len(in)
	}
	if got != 1000 {
		t.Errorf("streamed %d bytes", got)
	}
	// Keys are removed after the run.
	if ents, _ := readDirNames(a.Host.p("/ssh")); len(ents) != 0 {
		t.Errorf("staged keys left behind: %v", ents)
	}
}

func TestReplicationRefusesUnrelatedTarget(t *testing.T) {
	a, kube, r, ssh := replAgent(t)
	r.Set(ssh+q("zfs", "get", "-H", "-p", "-o", "value", "receive_resume_token", "backup/a"), []byte("-\n"), nil)
	r.Set("zfs "+strings.Join(zexec.SnapshotArgs("tank/a", PropReplication), " "), []byte("tank/a@s1\t1\t1796119200\t-\n"), nil)
	r.Set(ssh+q(append([]string{"zfs"}, zexec.SnapshotArgs("backup/a", "")...)...), []byte("backup/a@other\t99\t1796119200\tsnapshot\n"), nil)
	if err := a.ReconcileReplication(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.WaitJobs()
	st := getPipeline(t, kube).Status
	if st.State != ReplFailed || !st.RPOBreached || st.LagSeconds != 3600 {
		t.Fatalf("status %+v", st)
	}
	for _, c := range r.CallsSnapshot() {
		if strings.Contains(c, "zfs snapshot") || strings.Contains(c, "zfs receive ") {
			t.Errorf("ran %q", c)
		}
	}
	if o := a.repl.snapshot(); len(o) != 1 || o[0].Failures != 1 || !o[0].RPOBreached {
		t.Errorf("obs %+v", o)
	}
}

func TestReplicationResumesThenFullSend(t *testing.T) {
	a, kube, r, ssh := replAgent(t)
	r.Set(ssh+q("zfs", "get", "-H", "-p", "-o", "value", "receive_resume_token", "backup/a"), []byte("1-abc-def\n"), nil)
	r.Set("zfs send -t 1-abc-def", []byte("resumed"), nil)
	r.Set(ssh+q("zfs", "receive", "-s", "-u", "backup/a"), nil, nil)
	r.Set("zfs "+strings.Join(zexec.SnapshotArgs("tank/a", PropReplication), " "), nil, nil)
	r.Set(ssh+q(append([]string{"zfs"}, zexec.SnapshotArgs("backup/a", "")...)...), []byte("backup/a@booty-repl_p_20261201T101500Z\t12\t1796120100\tsnapshot\n"), nil)
	if err := a.ReconcileReplication(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.WaitJobs()
	// The resumed stream went through; the target now exists without a
	// common source snapshot (the fake source has none), so the run fails
	// safely after resuming.
	calls := strings.Join(r.CallsSnapshot(), "\n")
	if !strings.Contains(calls, "zfs send -t 1-abc-def") {
		t.Fatalf("no resume:\n%s", calls)
	}
	if st := getPipeline(t, kube).Status; st.State != ReplFailed {
		t.Errorf("status %+v", st)
	}
}

func TestReplicationNotDueAndSuspended(t *testing.T) {
	a, kube, r, _ := replAgent(t)
	p := getPipeline(t, kube)
	last := metav1.NewTime(time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC))
	p.Status.LastSyncTime = &last
	p.Spec.Schedule = "0 * * * *"
	kube.put(KindPipeline, "ns/p", p)
	if err := a.ReconcileReplication(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.WaitJobs()
	if len(r.CallsSnapshot()) != 0 {
		t.Errorf("ran %v", r.CallsSnapshot())
	}
	st := getPipeline(t, kube).Status
	if st.NextRunTime == nil || !st.NextRunTime.Time.Equal(time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)) || st.LagSeconds != 600 {
		t.Errorf("status %+v", st)
	}
	p = getPipeline(t, kube)
	p.Spec.Suspend = true
	kube.put(KindPipeline, "ns/p", p)
	_ = a.ReconcileReplication(context.Background())
	if st := getPipeline(t, kube).Status; st.State != ReplPaused {
		t.Errorf("state %q", st.State)
	}
}

func TestRateReader(t *testing.T) {
	start := time.Now()
	rr := &rateReader{ctx: context.Background(), r: bytes.NewReader(make([]byte, 50_000)), bps: 200_000, start: start}
	n, err := io.Copy(io.Discard, rr)
	if err != nil || n != 50_000 {
		t.Fatal(n, err)
	}
	if el := time.Since(start); el < 200*time.Millisecond {
		t.Errorf("not throttled: %v", el)
	}
}

func readDirNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, err
}

func TestSSHHostUserValidation(t *testing.T) {
	for _, h := range []string{"10.0.0.2", "nas.home.lan", "fe80::1", "[fe80::1]"} {
		if !sshHostRe.MatchString(h) {
			t.Errorf("host %q should be accepted", h)
		}
	}
	for _, h := range []string{"-oProxyCommand=sh", "a b", "a;b", ""} {
		if sshHostRe.MatchString(h) {
			t.Errorf("host %q should be rejected", h)
		}
	}
	if sshUserRe.MatchString("-oX") || !sshUserRe.MatchString("backup") {
		t.Error("user validation")
	}
}
