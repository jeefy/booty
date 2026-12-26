package agent

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// PropPolicy is the ZFS user property set on every snapshot a
// ZFSSnapshotPolicy creates (value namespace/name). Only snapshots that
// carry it, for the same policy, and whose name follows the policy naming
// scheme are ever pruned.
const PropPolicy = "storage.bluefin.io:policy"

// SnapshotPrefix starts every policy snapshot name, sanoid-style:
// autosnap_2006-01-02_15:04:05_<bucket> (UTC).
const SnapshotPrefix = "autosnap_"

const snapTimeLayout = "2006-01-02_15:04:05"

// Policy condition types.
const (
	CondQuiesced = "Quiesced"
)

// Bucket is a retention bucket.
type Bucket string

// Retention buckets, shortest first.
const (
	Frequent Bucket = "frequent"
	Hourly   Bucket = "hourly"
	Daily    Bucket = "daily"
	Weekly   Bucket = "weekly"
	Monthly  Bucket = "monthly"
	Yearly   Bucket = "yearly"
)

// Buckets lists every bucket, shortest first.
var Buckets = []Bucket{Frequent, Hourly, Daily, Weekly, Monthly, Yearly}

func keep(r zfsv1.Retention, b Bucket) int {
	switch b {
	case Frequent:
		return int(r.Frequent)
	case Hourly:
		return int(r.Hourly)
	case Daily:
		return int(r.Daily)
	case Weekly:
		return int(r.Weekly)
	case Monthly:
		return int(r.Monthly)
	case Yearly:
		return int(r.Yearly)
	}
	return 0
}

// periodStart is the start of the bucket period containing t (UTC).
func periodStart(b Bucket, t time.Time, frequent time.Duration) time.Time {
	t = t.UTC()
	y, m, d := t.Date()
	switch b {
	case Frequent:
		return t.Truncate(frequent)
	case Hourly:
		return t.Truncate(time.Hour)
	case Daily:
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	case Weekly:
		wd := (int(t.Weekday()) + 6) % 7 // Monday = 0
		return time.Date(y, m, d-wd, 0, 0, 0, 0, time.UTC)
	case Monthly:
		return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	case Yearly:
		return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return t
}

// nextPeriod is the start of the bucket period after the one containing t.
func nextPeriod(b Bucket, t time.Time, frequent time.Duration) time.Time {
	s := periodStart(b, t, frequent)
	switch b {
	case Frequent:
		return s.Add(frequent)
	case Hourly:
		return s.Add(time.Hour)
	case Daily:
		return s.AddDate(0, 0, 1)
	case Weekly:
		return s.AddDate(0, 0, 7)
	case Monthly:
		return s.AddDate(0, 1, 0)
	case Yearly:
		return s.AddDate(1, 0, 0)
	}
	return s
}

// SnapshotName is the policy snapshot name for bucket at t.
func SnapshotName(b Bucket, t time.Time) string {
	return SnapshotPrefix + t.UTC().Format(snapTimeLayout) + "_" + string(b)
}

// ParseSnapshotName returns the bucket and time of a policy snapshot name.
func ParseSnapshotName(short string) (Bucket, time.Time, bool) {
	rest, ok := strings.CutPrefix(short, SnapshotPrefix)
	if !ok || len(rest) < len(snapTimeLayout)+2 || rest[len(snapTimeLayout)] != '_' {
		return "", time.Time{}, false
	}
	t, err := time.Parse(snapTimeLayout, rest[:len(snapTimeLayout)])
	if err != nil {
		return "", time.Time{}, false
	}
	b := Bucket(rest[len(snapTimeLayout)+1:])
	for _, k := range Buckets {
		if k == b {
			return b, t, true
		}
	}
	return "", time.Time{}, false
}

// policyOwner is the PropPolicy value of a policy.
func policyOwner(p *zfsv1.ZFSSnapshotPolicy) string { return p.Namespace + "/" + p.Name }

func frequentPeriod(p *zfsv1.ZFSSnapshotPolicy) time.Duration {
	if m := p.Spec.FrequentPeriodMinutes; m > 0 {
		return time.Duration(m) * time.Minute
	}
	return 15 * time.Minute
}

// SelectDatasets applies a policy's selector to dataset names.
func SelectDatasets(sel zfsv1.TargetSelector, recursive bool, names []string) []string {
	match := func(pats []string, n string) bool {
		for _, p := range pats {
			if ok, _ := path.Match(p, n); ok {
				return true
			}
		}
		return false
	}
	var roots, excl []string
	for _, n := range names {
		if match(sel.DatasetPatterns, n) {
			roots = append(roots, n)
		}
		if match(sel.ExcludePatterns, n) {
			excl = append(excl, n)
		}
	}
	under := func(n string, set []string) bool {
		for _, r := range set {
			if n == r || (recursive && strings.HasPrefix(n, r+"/")) {
				return true
			}
		}
		return false
	}
	var out []string
	for _, n := range names {
		if under(n, roots) && !under(n, excl) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// policyObs is the in-memory result of a policy's last run, for metrics.
type policyObs struct {
	Namespace, Name string
	LastRun         time.Time
	OK              bool
	Created, Pruned int64 // since agent start
	Failures        int64
	Datasets        int
}

type policyState struct {
	mu  sync.Mutex
	obs map[string]*policyObs
}

func (s *policyState) get(ns, name string) *policyObs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.obs == nil {
		s.obs = map[string]*policyObs{}
	}
	k := ns + "/" + name
	if s.obs[k] == nil {
		s.obs[k] = &policyObs{Namespace: ns, Name: name}
	}
	return s.obs[k]
}

func (s *policyState) snapshot() []policyObs {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]policyObs, 0, len(s.obs))
	for _, o := range s.obs {
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name })
	return out
}

// ReconcilePolicies runs every ZFSSnapshotPolicy targeting this node:
// takes the snapshots whose bucket period has no snapshot yet and prunes
// what retention no longer keeps.
func (a *Agent) ReconcilePolicies(ctx context.Context) error {
	if a.Kube == nil {
		return nil
	}
	var list zfsv1.ZFSSnapshotPolicyList
	if err := a.Kube.ListAll(ctx, KindPolicy, &list); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.TargetSelector.NodeName != a.Node {
			continue
		}
		if err := a.runPolicy(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("policy %s/%s: %w", p.Namespace, p.Name, err))
		}
	}
	return errors.Join(errs...)
}

// policyRun is what one evaluation of a policy did.
type policyRun struct {
	Created, Pruned []string
	Datasets        int
	Next            time.Time
	Quiesce         *metav1.Condition
	Errs            []error
}

func (a *Agent) runPolicy(ctx context.Context, p *zfsv1.ZFSSnapshotPolicy) error {
	now := a.now().UTC().Truncate(time.Second)
	obs := a.policies.get(p.Namespace, p.Name)
	st := p.Status
	st.Conditions = append([]metav1.Condition(nil), p.Status.Conditions...)
	if p.Spec.Suspend {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "Suspended", Message: "spec.suspend is set", ObservedGeneration: p.Generation})
		st.NextRunTime = nil
		return a.applyPolicyStatus(ctx, p, st)
	}
	r := a.evalPolicy(ctx, p, now)
	obs.LastRun, obs.Datasets = now, r.Datasets
	obs.Created += int64(len(r.Created))
	obs.Pruned += int64(len(r.Pruned))
	st.Datasets = int32(r.Datasets)
	if !r.Next.IsZero() {
		nt := metav1.NewTime(r.Next)
		st.NextRunTime = &nt
	}
	if len(r.Created) > 0 || len(r.Pruned) > 0 || len(r.Errs) > 0 || st.LastRunTime == nil {
		lt := metav1.NewTime(now)
		st.LastRunTime = &lt
	}
	st.SnapshotsCreated += int64(len(r.Created))
	st.SnapshotsPruned += int64(len(r.Pruned))
	if len(r.Created) > 0 {
		_, short, _ := strings.Cut(r.Created[len(r.Created)-1], "@")
		st.LastSnapshot = short
	}
	if r.Quiesce != nil {
		r.Quiesce.ObservedGeneration = p.Generation
		meta.SetStatusCondition(&st.Conditions, *r.Quiesce)
	}
	err := errors.Join(r.Errs...)
	if err != nil {
		obs.OK = false
		obs.Failures++
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "RunFailed", Message: truncate(err.Error(), 1024), ObservedGeneration: p.Generation})
	} else {
		obs.OK = true
		msg := fmt.Sprintf("%d datasets", r.Datasets)
		if r.Datasets == 0 {
			msg = "selector matches no datasets"
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionTrue, Reason: "Succeeded", Message: msg, ObservedGeneration: p.Generation})
	}
	if len(r.Created) > 0 || len(r.Pruned) > 0 {
		a.logger().Info("snapshot policy", "policy", policyOwner(p), "created", len(r.Created), "pruned", len(r.Pruned))
	}
	if aerr := a.applyPolicyStatus(ctx, p, st); aerr != nil {
		err = errors.Join(err, aerr)
	}
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (a *Agent) applyPolicyStatus(ctx context.Context, p *zfsv1.ZFSSnapshotPolicy, st zfsv1.ZFSSnapshotPolicyStatus) error {
	if equalPolicyStatus(p.Status, st) {
		return nil
	}
	p.Status = st
	return a.Kube.ApplyStatusNS(ctx, KindPolicy, p.Namespace, p.Name, nsStatusPatch(KindPolicy, p.Namespace, p.Name, st))
}

func equalPolicyStatus(a, b zfsv1.ZFSSnapshotPolicyStatus) bool {
	t := func(x *metav1.Time) int64 {
		if x == nil {
			return 0
		}
		return x.Unix()
	}
	if t(a.LastRunTime) != t(b.LastRunTime) || t(a.NextRunTime) != t(b.NextRunTime) || a.SnapshotsCreated != b.SnapshotsCreated ||
		a.SnapshotsPruned != b.SnapshotsPruned || a.LastSnapshot != b.LastSnapshot || a.Datasets != b.Datasets || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message || x.ObservedGeneration != y.ObservedGeneration {
			return false
		}
	}
	return true
}

// listDatasetNames lists filesystems and volumes on the host.
func (a *Agent) listDatasetNames(ctx context.Context) ([]string, error) {
	out, err := a.Runner.Run(ctx, "zfs", "list", "-Hp", "-o", "name", "-t", "filesystem,volume")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			names = append(names, l)
		}
	}
	return names, nil
}

// evalPolicy takes due snapshots and prunes expired ones.
func (a *Agent) evalPolicy(ctx context.Context, p *zfsv1.ZFSSnapshotPolicy, now time.Time) policyRun {
	var r policyRun
	freq := frequentPeriod(p)
	owner := policyOwner(p)
	names, err := a.listDatasetNames(ctx)
	if err != nil {
		r.Errs = append(r.Errs, err)
		return r
	}
	datasets := SelectDatasets(p.Spec.TargetSelector, p.Spec.Recursive, names)
	r.Datasets = len(datasets)
	for _, b := range Buckets {
		if keep(p.Spec.Retention, b) > 0 {
			if n := nextPeriod(b, now, freq); r.Next.IsZero() || n.Before(r.Next) {
				r.Next = n
			}
		}
	}

	// Owned snapshots per dataset.
	owned := map[string][]zexec.Snapshot{}
	for _, ds := range datasets {
		snaps, err := zexec.ListSnapshots(ctx, a.Runner, ds, PropPolicy)
		if err != nil {
			r.Errs = append(r.Errs, err)
			continue
		}
		for _, s := range snaps {
			if _, _, ok := ParseSnapshotName(s.Short()); ok && s.Prop == owner {
				owned[ds] = append(owned[ds], s)
			}
		}
	}

	// Due: per bucket, the datasets without a snapshot in this period.
	type due struct {
		bucket   Bucket
		datasets []string
	}
	var todo []due
	for _, b := range Buckets {
		if keep(p.Spec.Retention, b) == 0 {
			continue
		}
		cur := periodStart(b, now, freq)
		var ds []string
		for _, d := range datasets {
			has := false
			for _, s := range owned[d] {
				if sb, st, _ := ParseSnapshotName(s.Short()); sb == b && !st.Before(cur) {
					has = true
					break
				}
			}
			if !has {
				ds = append(ds, d)
			}
		}
		if len(ds) > 0 {
			todo = append(todo, due{b, ds})
		}
	}

	if len(todo) > 0 {
		var all []string
		for _, d := range todo {
			all = append(all, d.datasets...)
		}
		post := a.quiesce(ctx, p, all, &r)
		for _, d := range todo {
			name := SnapshotName(d.bucket, now)
			created, err := a.createSnapshots(ctx, d.datasets, name, owner)
			r.Created = append(r.Created, created...)
			if err != nil {
				r.Errs = append(r.Errs, err)
			}
			for _, full := range created {
				ds, short, _ := strings.Cut(full, "@")
				owned[ds] = append(owned[ds], zexec.Snapshot{Name: full, Creation: now, Prop: owner})
				if p.Spec.UseBookmarks {
					if _, err := a.Runner.Run(ctx, "zfs", "bookmark", full, ds+"#"+short); err != nil {
						r.Errs = append(r.Errs, err)
					}
				}
			}
		}
		post()
	}

	// Prune: per dataset and bucket keep the newest N owned snapshots.
	for _, ds := range datasets {
		byBucket := map[Bucket][]zexec.Snapshot{}
		for _, s := range owned[ds] {
			b, _, _ := ParseSnapshotName(s.Short())
			byBucket[b] = append(byBucket[b], s)
		}
		for _, b := range Buckets {
			snaps := byBucket[b]
			sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].Short() < snaps[j].Short() })
			n := keep(p.Spec.Retention, b)
			for i := 0; i < len(snaps)-n; i++ {
				if _, err := a.Runner.Run(ctx, "zfs", "destroy", snaps[i].Name); err != nil {
					r.Errs = append(r.Errs, err)
					continue
				}
				r.Pruned = append(r.Pruned, snaps[i].Name)
			}
		}
	}
	return r
}

// createSnapshots snapshots datasets atomically per pool, tagging them
// with the owner property.
func (a *Agent) createSnapshots(ctx context.Context, datasets []string, name, owner string) ([]string, error) {
	byPool := map[string][]string{}
	var pools []string
	for _, d := range datasets {
		pool, _, _ := strings.Cut(d, "/")
		if byPool[pool] == nil {
			pools = append(pools, pool)
		}
		byPool[pool] = append(byPool[pool], d+"@"+name)
	}
	var created []string
	var errs []error
	for _, pool := range pools {
		args := append([]string{"snapshot", "-o", PropPolicy + "=" + owner}, byPool[pool]...)
		if _, err := a.Runner.Run(ctx, "zfs", args...); err != nil {
			errs = append(errs, err)
			continue
		}
		created = append(created, byPool[pool]...)
	}
	return created, errors.Join(errs...)
}
