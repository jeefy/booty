package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func runningJob(t *testing.T, action string, started int64, setup func(set func(string, []byte))) (zfsv1.ZFSJob, []string) {
	t.Helper()
	a, kube, r := newTestAgent(t)
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	r.Set("zpool status -jp bootyfx", fx(t, "zpool_status.json"), nil)
	setup(func(c string, b []byte) { r.Set(c, b, nil) })
	before := len(r.CallsSnapshot())
	st := metav1.NewTime(time.Unix(started, 0))
	kube.put(KindJob, "ns/j1", zfsv1.ZFSJob{
		ObjectMeta: metav1.ObjectMeta{Name: "j1", Namespace: "ns", UID: "u1"},
		Spec:       poolJob(action),
		Status:     zfsv1.ZFSJobStatus{Phase: zfsv1.JobRunning, StartTime: &st},
	})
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

func TestReattachScrubFinishedAfterStart(t *testing.T) {
	j, _ := runningJob(t, "pool.scrub", 1796170000, func(func(string, []byte)) {})
	if j.Status.Phase != zfsv1.JobSucceeded || !strings.Contains(j.Status.Message, "re-attached") {
		t.Fatalf("status %+v", j.Status)
	}
}

func TestReattachScrubNotObservable(t *testing.T) {
	// The only scan on record ended before the job started.
	j, _ := runningJob(t, "pool.scrub", 1796170100, func(func(string, []byte)) {})
	if j.Status.Phase != zfsv1.JobFailed || !strings.Contains(j.Status.Message, "restarted") {
		t.Fatalf("status %+v", j.Status)
	}
}

func TestReattachTrimWaits(t *testing.T) {
	j, calls := runningJob(t, "pool.trim", 1796170100, func(set func(string, []byte)) {
		set("zpool wait -t trim bootyfx", nil)
	})
	if j.Status.Phase != zfsv1.JobSucceeded {
		t.Fatalf("status %+v", j.Status)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "zpool wait -t trim bootyfx") {
		t.Errorf("calls %v", calls)
	}
}

func TestReattachUnobservableAction(t *testing.T) {
	j, _ := runningJob(t, "pool.checkpoint", 1796170100, func(func(string, []byte)) {})
	if j.Status.Phase != zfsv1.JobFailed {
		t.Fatalf("status %+v", j.Status)
	}
}
