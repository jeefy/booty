package agent

import (
	"context"
	"errors"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// followFunc tracks an already-started host operation to completion.
type followFunc func(ctx context.Context, st *zfsv1.ZFSJobStatus) error

// reattachable reports whether a Running job's host operation can still
// be observed after an agent restart, and how to follow it.
func (a *Agent) reattachable(ctx context.Context, j *zfsv1.ZFSJob) (followFunc, bool) {
	t, err := a.resolveTarget(ctx, j.Spec)
	if err != nil {
		return nil, false
	}
	p, err := plan.Job(j.Spec, t)
	if err != nil {
		return nil, false
	}
	switch j.Spec.Action {
	case "pool.scrub", "pool.replace":
		if p.Progress != plan.ProgressScan {
			return nil, false // scrub pause/stop finish immediately
		}
		ps, err := zexec.ZpoolStatus(ctx, a.Runner, t.Pool)
		if err != nil || len(ps) != 1 || ps[0].Scan == nil {
			return nil, false
		}
		s := ps[0].Scan
		// A finished scan only counts if it ended after the job started.
		if !s.Active() && (j.Status.StartTime == nil || s.EndTime.V < j.Status.StartTime.Unix()) {
			return nil, false
		}
		return func(ctx context.Context, st *zfsv1.ZFSJobStatus) error {
			return a.followScan(ctx, j, st, t.Pool)
		}, true
	case "pool.trim", "pool.raidzExpand":
		activity := "trim"
		if j.Spec.Action == "pool.raidzExpand" {
			activity = "raidz_expand"
		}
		if _, err := zexec.ZpoolStatus(ctx, a.Runner, t.Pool); err != nil {
			return nil, false
		}
		return func(ctx context.Context, _ *zfsv1.ZFSJobStatus) error {
			_, err := a.Runner.Run(ctx, "zpool", "wait", "-t", activity, t.Pool)
			return err
		}, true
	case "disk.smartTest":
		if _, err := a.Runner.Run(ctx, "smartctl", "-j", "-c", t.Name); err != nil {
			var ee *zexec.ExitError
			if !errors.As(err, &ee) {
				return nil, false
			}
		}
		return func(ctx context.Context, st *zfsv1.ZFSJobStatus) error {
			return a.followSMART(ctx, j, st, t.Name)
		}, true
	}
	return nil, false
}

// reattach follows a re-attached job to a terminal phase.
func (a *Agent) reattach(ctx context.Context, j *zfsv1.ZFSJob, follow followFunc) {
	log := a.logger().With("job", j.Namespace+"/"+j.Name, "action", j.Spec.Action)
	st := j.Status
	st.Message = "re-attached after agent restart"
	_ = a.applyJob(ctx, j, st)
	log.Info("job re-attached")
	err := follow(ctx, &st)
	if ctx.Err() != nil {
		return // shutting down; the next agent re-attaches again
	}
	now := metav1.NewTime(a.now().UTC().Truncate(time.Second))
	st.CompletionTime = &now
	if err != nil {
		st.Phase, st.Message = zfsv1.JobFailed, err.Error()
	} else {
		zero := int64(0)
		st.Phase, st.ProgressPct, st.ETASeconds = zfsv1.JobSucceeded, "100.00", &zero
		st.Message = "completed (re-attached after agent restart)"
	}
	_ = a.applyJob(ctx, j, st)
	log.Info("re-attached job finished", "phase", st.Phase)
}
