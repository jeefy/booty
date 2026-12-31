package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/guard"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// Job condition types.
const (
	CondGuardrails = "GuardrailsPassed"
	CondValidated  = "Validated"
)

// jobState tracks the jobs this process is running.
type jobState struct {
	mu      sync.Mutex
	running map[string]bool // job UID
	busy    map[string]bool // target kind/name
	wg      sync.WaitGroup
}

func (s *jobState) claim(uid, target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running == nil {
		s.running, s.busy = map[string]bool{}, map[string]bool{}
	}
	if s.running[uid] || s.busy[target] {
		return false
	}
	s.running[uid], s.busy[target] = true, true
	s.wg.Add(1)
	return true
}

func (s *jobState) isRunning(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[uid]
}

func (s *jobState) release(uid, target string) {
	s.mu.Lock()
	delete(s.running, uid)
	delete(s.busy, target)
	s.mu.Unlock()
	s.wg.Done()
}

// WaitJobs blocks until every running job goroutine returned.
func (a *Agent) WaitJobs() { a.jobs.wg.Wait() }

func terminal(p zfsv1.JobPhase) bool {
	return p == zfsv1.JobSucceeded || p == zfsv1.JobFailed || p == zfsv1.JobCancelled
}

// ReconcileJobs starts every pending ZFSJob for this node. Jobs run in
// their own goroutine, one at a time per target. A job found Running that
// this process does not run was interrupted by an agent restart: if its
// host operation can still be observed (scrub/resilver via zpool status,
// trim and RAIDZ expansion via zpool wait, SMART self-tests via smartctl)
// it is re-attached and followed to completion; otherwise, and for jobs
// interrupted while Validating, it is marked Failed.
func (a *Agent) ReconcileJobs(ctx context.Context) error {
	if a.Kube == nil {
		return nil
	}
	var list zfsv1.ZFSJobList
	if err := a.Kube.ListJobs(ctx, &list); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		j := list.Items[i]
		if j.Spec.NodeName != a.Node || terminal(j.Status.Phase) {
			continue
		}
		uid := string(j.UID)
		if uid == "" {
			uid = j.Namespace + "/" + j.Name
		}
		if j.Status.Phase == zfsv1.JobRunning || j.Status.Phase == zfsv1.JobValidating {
			if a.jobs.isRunning(uid) {
				continue
			}
			if j.Status.Phase == zfsv1.JobRunning {
				if follow, ok := a.reattachable(ctx, &j); ok {
					target := j.Spec.TargetRef.Kind + "/" + j.Spec.TargetRef.Name
					if a.jobs.claim(uid, target) {
						go func() {
							defer a.jobs.release(uid, target)
							a.reattach(ctx, &j, follow)
						}()
					}
					continue
				}
			}
			st := j.Status
			st.Phase = zfsv1.JobFailed
			st.Message = "booty-zfs-agent restarted while the job was " + strings.ToLower(string(j.Status.Phase)) + "; the host operation may still be running"
			now := metav1.NewTime(a.now().UTC().Truncate(time.Second))
			st.CompletionTime = &now
			if err := a.applyJob(ctx, &j, st); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		target := j.Spec.TargetRef.Kind + "/" + j.Spec.TargetRef.Name
		if !a.jobs.claim(uid, target) {
			continue
		}
		go func() {
			defer a.jobs.release(uid, target)
			a.runJob(ctx, &j)
		}()
	}
	return errors.Join(errs...)
}

func (a *Agent) applyJob(ctx context.Context, j *zfsv1.ZFSJob, st zfsv1.ZFSJobStatus) error {
	j.Status = st
	body := map[string]any{
		"apiVersion": apiVersion,
		"kind":       KindJob,
		"metadata":   map[string]any{"name": j.Name, "namespace": j.Namespace},
		"status":     st,
	}
	err := a.Kube.ApplyJobStatus(ctx, j.Namespace, j.Name, body)
	if err != nil {
		a.logger().Warn("job status", "job", j.Namespace+"/"+j.Name, "error", err)
	}
	return err
}

// AuditActor is who created the job: the requested-by annotation Booty
// sets, else the field manager of the creating request (kubectl, booty,
// argocd...). Neither is authenticated until login (A1) exists.
func AuditActor(j *zfsv1.ZFSJob) string {
	if u := j.Annotations[AnnotationRequestedBy]; u != "" {
		return u
	}
	for _, mf := range j.ManagedFields {
		if mf.Operation == metav1.ManagedFieldsOperationApply || mf.Operation == metav1.ManagedFieldsOperationUpdate {
			if mf.Subresource == "" && mf.Manager != "" {
				return "manager:" + mf.Manager
			}
		}
	}
	return "unknown"
}

func (a *Agent) runJob(ctx context.Context, j *zfsv1.ZFSJob) {
	log := a.logger().With("job", j.Namespace+"/"+j.Name, "action", j.Spec.Action)
	now := func() *metav1.Time { t := metav1.NewTime(a.now().UTC().Truncate(time.Second)); return &t }
	st := zfsv1.ZFSJobStatus{
		Phase:      zfsv1.JobValidating,
		AuditActor: AuditActor(j),
		StartTime:  now(),
		Conditions: append([]metav1.Condition(nil), j.Status.Conditions...),
	}
	fail := func(reason, msg string) {
		st.Phase = zfsv1.JobFailed
		st.Message = msg
		st.CompletionTime = now()
		log.Info("job failed", "reason", reason, "message", msg)
		_ = a.applyJob(ctx, j, st)
	}
	if err := a.applyJob(ctx, j, st); err != nil {
		return
	}

	t, err := a.resolveTarget(ctx, j.Spec)
	if err != nil {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondValidated, Status: metav1.ConditionFalse, Reason: "TargetInvalid", Message: err.Error()})
		fail("TargetInvalid", err.Error())
		return
	}
	p, err := plan.Job(j.Spec, t)
	if err != nil {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondValidated, Status: metav1.ConditionFalse, Reason: "Invalid", Message: err.Error()})
		fail("Invalid", err.Error())
		return
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondValidated, Status: metav1.ConditionTrue, Reason: "Rendered", Message: "parameters valid"})
	st.RenderedCLI = p.CLI()

	findings := a.jobFindings(j.Spec, t, p)
	if findings.Blocked() {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondGuardrails, Status: metav1.ConditionFalse, Reason: "Blocked", Message: findings.String()})
		fail("Blocked", "guardrails: "+findings.Of(guard.Block).String())
		return
	}
	msg := "no guardrail findings"
	if len(findings) > 0 {
		msg = findings.String()
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondGuardrails, Status: metav1.ConditionTrue, Reason: "Passed", Message: msg})

	if j.Spec.DryRun {
		st.Phase = zfsv1.JobSucceeded
		st.Message = "dry run: rendered, not executed"
		if w := findings.Of(guard.Warn); len(w) > 0 {
			st.Message += "; warnings: " + w.String()
		}
		st.CompletionTime = now()
		_ = a.applyJob(ctx, j, st)
		return
	}

	st.Phase = zfsv1.JobRunning
	st.Message = ""
	_ = a.applyJob(ctx, j, st)
	log.Info("job running", "actor", st.AuditActor, "cli", st.RenderedCLI)

	out, err := a.execute(ctx, j, &st, t, p)
	if err != nil {
		fail("Failed", err.Error())
		return
	}
	st.Phase = zfsv1.JobSucceeded
	st.ProgressPct = "100.00"
	zero := int64(0)
	st.ETASeconds = &zero
	st.Message = resultMessage(j.Spec.Action, out)
	if w := findings.Of(guard.Warn); len(w) > 0 {
		st.Message = strings.TrimPrefix(st.Message+"; warnings: "+w.String(), "; ")
	}
	st.CompletionTime = now()
	_ = a.applyJob(ctx, j, st)
	log.Info("job succeeded")
}

// resolveTarget loads the job's target object and checks it is on this
// node.
func (a *Agent) resolveTarget(ctx context.Context, spec zfsv1.ZFSJobSpec) (plan.Target, error) {
	ref := spec.TargetRef
	t := plan.Target{Kind: ref.Kind}
	var node string
	switch ref.Kind {
	case KindPool:
		var o zfsv1.ZFSPool
		if err := a.Kube.Get(ctx, KindPool, ref.Name, &o); err != nil {
			return t, fmt.Errorf("ZFSPool %s: %w", ref.Name, err)
		}
		node, t.Name, t.Pool = o.Spec.NodeName, o.Spec.PoolName, o.Spec.PoolName
	case KindBlockDevice:
		var o zfsv1.ZFSBlockDevice
		if err := a.Kube.Get(ctx, KindBlockDevice, ref.Name, &o); err != nil {
			return t, fmt.Errorf("ZFSBlockDevice %s: %w", ref.Name, err)
		}
		node, t.Name = o.Spec.NodeName, o.Spec.ByIDPath
	case KindDataset:
		var o zfsv1.ZFSDataset
		if err := a.Kube.Get(ctx, KindDataset, ref.Name, &o); err != nil {
			return t, fmt.Errorf("ZFSDataset %s: %w", ref.Name, err)
		}
		node, t.Name, t.Encryption = o.Spec.NodeName, o.Spec.Path, o.Spec.Encryption
		t.Pool, _, _ = strings.Cut(o.Spec.Path, "/")
		if spec.Action == "dataset.fioBenchmark" {
			mp, err := a.zfsGet(ctx, o.Spec.Path, "mountpoint")
			if err != nil {
				return t, err
			}
			if mounted, _ := a.zfsGet(ctx, o.Spec.Path, "mounted"); mounted != "yes" {
				mp = "not mounted"
			}
			t.Mountpoint = mp
		}
	default:
		return t, fmt.Errorf("unsupported target kind %q", ref.Kind)
	}
	if node != a.Node {
		return t, fmt.Errorf("%s %s is on node %q, not %q", ref.Kind, ref.Name, node, a.Node)
	}
	return t, nil
}

// Facts builds guardrail facts from the last observation.
func (a *Agent) Facts() guard.Facts {
	snap := a.Snapshot()
	f := guard.Facts{Devices: map[string]guard.Device{}, Pools: map[string]guard.Pool{}, MemTotalBytes: a.memTotal()}
	for _, d := range snap.Disks {
		dev := guard.Device{Path: d.Disk.ByID, Bus: d.Bus, SizeBytes: d.Disk.SizeBytes, Pool: d.Pool}
		if d.SMART != nil {
			dev.SMR = d.SMART.SMR
		}
		keys := append([]string{d.Disk.ByID, "/dev/" + d.Disk.Kernel, d.Disk.Kernel}, d.Disk.Aliases...)
		for _, k := range keys {
			f.Devices[k] = dev
			f.Devices[filepath.Base(k)] = dev
		}
	}
	for _, p := range snap.Pools {
		size, _ := p.List.Properties.Int("size")
		alloc, _ := p.List.Properties.Int("allocated")
		f.Pools[p.Status.Name] = guard.Pool{Name: p.Status.Name, SizeBytes: size, AllocBytes: alloc}
		// File vdevs are not disks; record their pool by path.
		for _, v := range allLeaves(p.Status) {
			if v.Path != "" {
				if _, ok := f.Devices[v.Path]; !ok {
					f.Devices[v.Path] = guard.Device{Path: v.Path, Pool: p.Status.Name}
				}
			}
		}
	}
	return f
}

func (a *Agent) memTotal() int64 {
	b, err := os.ReadFile(a.Host.p("/proc/meminfo"))
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, "MemTotal:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			if err == nil {
				return kb << 10
			}
		}
	}
	return 0
}

func (a *Agent) jobFindings(spec zfsv1.ZFSJobSpec, t plan.Target, p plan.Plan) guard.Findings {
	f := a.Facts()
	out := guard.Confirm(p.Destructive, spec.Confirm, t.ConfirmName())
	out = append(out, guard.Devices(p.NewDevices, f)...)
	if t.Kind == KindBlockDevice && p.Destructive {
		if d, ok := f.Device(t.Name); ok && d.Pool != "" {
			out = append(out, guard.Finding{Severity: guard.Block, Code: guard.CodeDeviceInPool, Message: fmt.Sprintf("%s belongs to pool %s; remove it from the pool first", t.Name, d.Pool)})
		}
	}
	if p.GrowsData {
		if pool, ok := f.Pools[t.Pool]; ok {
			out = append(out, guard.Capacity(pool)...)
		}
	}
	return out
}

func (a *Agent) pollInterval() time.Duration {
	if a.PollInterval > 0 {
		return a.PollInterval
	}
	return 10 * time.Second
}

// execute runs the plan's steps, then follows the operation's progress.
func (a *Agent) execute(ctx context.Context, j *zfsv1.ZFSJob, st *zfsv1.ZFSJobStatus, t plan.Target, p plan.Plan) ([]byte, error) {
	var last []byte
	for _, s := range p.Steps {
		out, err := a.runTimed(ctx, j, st, t, p, s)
		if err != nil {
			if s.AllowFail {
				a.logger().Debug("allowed step failure", "cmd", plan.Quote(s.Argv), "error", err)
				continue
			}
			return out, err
		}
		last = out
	}
	switch p.Progress {
	case plan.ProgressScan:
		return last, a.followScan(ctx, j, st, t.Pool)
	case plan.ProgressSMART:
		return last, a.followSMART(ctx, j, st, t.Name)
	}
	return last, nil
}

// runTimed runs one step; for ProgressTimed plans it reports elapsed time
// against the plan's duration while the step runs.
func (a *Agent) runTimed(ctx context.Context, j *zfsv1.ZFSJob, st *zfsv1.ZFSJobStatus, t plan.Target, p plan.Plan, s plan.Step) ([]byte, error) {
	run := func() ([]byte, error) {
		if s.Key != nil {
			return a.keyedStep(ctx, s, t.Name, nil)
		}
		return a.Runner.Run(ctx, s.Argv[0], s.Argv[1:]...)
	}
	if p.Progress != plan.ProgressTimed || p.Duration <= 0 {
		return run()
	}
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	start := a.now()
	go func() { out, err := run(); done <- result{out, err} }()
	tick := time.NewTicker(a.pollInterval())
	defer tick.Stop()
	for {
		select {
		case r := <-done:
			return r.out, r.err
		case <-tick.C:
			el := a.now().Sub(start)
			pct := min(float64(el)/float64(p.Duration)*100, 99)
			left := int64(max(p.Duration-el, 0) / time.Second)
			st.ProgressPct, st.ETASeconds = fmt.Sprintf("%.2f", pct), &left
			_ = a.applyJob(ctx, j, *st)
		}
	}
}

func (a *Agent) sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(a.pollInterval()):
		return nil
	}
}

// followScan reports a scrub/resilver until it finishes.
func (a *Agent) followScan(ctx context.Context, j *zfsv1.ZFSJob, st *zfsv1.ZFSJobStatus, pool string) error {
	for {
		ps, err := zexec.ZpoolStatus(ctx, a.Runner, pool)
		if err != nil {
			return err
		}
		if len(ps) != 1 {
			return fmt.Errorf("pool %s not found", pool)
		}
		s := ps[0].Scan
		if !s.Active() {
			if s != nil && s.State == "CANCELED" {
				return fmt.Errorf("%s was cancelled", strings.ToLower(s.Function))
			}
			if s != nil && s.Errors.V > 0 {
				return fmt.Errorf("%s finished with %d errors", strings.ToLower(s.Function), s.Errors.V)
			}
			return nil
		}
		st.ProgressPct = fmt.Sprintf("%.2f", s.Pct())
		st.ETASeconds = nil
		if eta, ok := s.ETA(a.now()); ok {
			secs := int64(eta / time.Second)
			st.ETASeconds = &secs
		}
		_ = a.applyJob(ctx, j, *st)
		if err := a.sleep(ctx); err != nil {
			return err
		}
	}
}

// smartSelfTest is the self-test progress in `smartctl -j -c`.
type smartSelfTest struct {
	ATA struct {
		SelfTest struct {
			Status struct {
				Value            int   `json:"value"`
				RemainingPercent *int  `json:"remaining_percent"`
				Passed           *bool `json:"passed"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`
	NVMe struct {
		Current struct {
			Value int `json:"value"`
		} `json:"current_self_test_operation"`
		CompletionPercent *int `json:"current_self_test_completion_percent"`
	} `json:"nvme_self_test_log"`
}

// progress returns the completion percentage and whether a test runs.
func (s smartSelfTest) progress() (float64, bool) {
	if r := s.ATA.SelfTest.Status.RemainingPercent; r != nil {
		return float64(100 - *r), true
	}
	if s.NVMe.Current.Value != 0 {
		pct := 0.0
		if c := s.NVMe.CompletionPercent; c != nil {
			pct = float64(*c)
		}
		return pct, true
	}
	return 100, false
}

// followSMART reports a SMART self-test until the disk finishes it.
func (a *Agent) followSMART(ctx context.Context, j *zfsv1.ZFSJob, st *zfsv1.ZFSJobStatus, dev string) error {
	for {
		if err := a.sleep(ctx); err != nil {
			return err
		}
		out, err := a.Runner.Run(ctx, "smartctl", "-j", "-c", dev)
		var ee *zexec.ExitError
		if errors.As(err, &ee) && len(ee.Stdout) > 0 {
			out, err = ee.Stdout, nil
		}
		if err != nil {
			return err
		}
		var s smartSelfTest
		if err := json.Unmarshal(out, &s); err != nil {
			return fmt.Errorf("smartctl -c: %w", err)
		}
		pct, running := s.progress()
		if !running {
			if p := s.ATA.SelfTest.Status.Passed; p != nil && !*p {
				return fmt.Errorf("SMART self-test failed (status %d)", s.ATA.SelfTest.Status.Value)
			}
			return nil
		}
		st.ProgressPct = fmt.Sprintf("%.2f", pct)
		_ = a.applyJob(ctx, j, *st)
	}
}

// resultMessage summarises a finished job's output (fio results).
func resultMessage(action zfsv1.JobAction, out []byte) string {
	if action != "dataset.fioBenchmark" {
		return "completed"
	}
	var r struct {
		Jobs []struct {
			Read  fioDir `json:"read"`
			Write fioDir `json:"write"`
		} `json:"jobs"`
	}
	if i := strings.IndexByte(string(out), '{'); i >= 0 {
		out = out[i:]
	}
	if err := json.Unmarshal(out, &r); err != nil || len(r.Jobs) == 0 {
		return "completed (fio output not parsed)"
	}
	jb := r.Jobs[0]
	return fmt.Sprintf("read %.0f IOPS %.1f MiB/s, write %.0f IOPS %.1f MiB/s", jb.Read.IOPS, float64(jb.Read.BW)/1024, jb.Write.IOPS, float64(jb.Write.BW)/1024)
}

type fioDir struct {
	IOPS float64 `json:"iops"`
	// BW is KiB/s.
	BW int64 `json:"bw"`
}
