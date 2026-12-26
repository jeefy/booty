package agent

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// quiesce runs the policy's pre hook in every running pod that mounts a
// CSI volume backed by one of datasets (volume handle == the dataset's
// last path component, as democratic-csi names them) and returns a func
// running the post hook in the same pods. Hook failures never block the
// snapshot (a crash-consistent snapshot beats none); they are reported in
// the Quiesced condition.
func (a *Agent) quiesce(ctx context.Context, p *zfsv1.ZFSSnapshotPolicy, datasets []string, r *policyRun) func() {
	q := p.Spec.CSIQuiesce
	if q == nil || !q.Enabled || (q.PreHook == "" && q.PostHook == "") {
		return func() {}
	}
	cond := func(ok bool, reason, msg string) {
		s := metav1.ConditionTrue
		if !ok {
			s = metav1.ConditionFalse
		}
		r.Quiesce = &metav1.Condition{Type: CondQuiesced, Status: s, Reason: reason, Message: truncate(msg, 1024)}
	}
	if a.Cluster == nil {
		cond(false, "Unavailable", "no Kubernetes API access for pod exec")
		return func() {}
	}
	pods, err := a.quiescePods(ctx, datasets)
	if err != nil {
		cond(false, "LookupFailed", err.Error())
		return func() {}
	}
	if len(pods) == 0 {
		cond(true, "NoPods", "no running pods annotated "+AnnotationQuiesce+"=true mount the selected CSI datasets")
		return func() {}
	}
	timeout := 30 * time.Second
	if q.TimeoutSeconds > 0 {
		timeout = time.Duration(q.TimeoutSeconds) * time.Second
	}
	run := func(pod PodRef, hook string) error {
		if hook == "" {
			return nil
		}
		c := q.Container
		if c == "" {
			c = pod.FirstContainer
		}
		hctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := a.Cluster.Exec(hctx, pod.Namespace, pod.Name, c, []string{"sh", "-c", hook}); err != nil {
			return fmt.Errorf("%s/%s: %w", pod.Namespace, pod.Name, err)
		}
		return nil
	}
	var preErrs []error
	var done []PodRef
	for _, pod := range pods {
		if err := run(pod, q.PreHook); err != nil {
			preErrs = append(preErrs, err)
		}
		// Post hooks run even where the pre hook failed (it may have
		// partially frozen the app).
		done = append(done, pod)
	}
	return func() {
		var postErrs []error
		for _, pod := range done {
			if err := run(pod, q.PostHook); err != nil {
				postErrs = append(postErrs, err)
			}
		}
		switch {
		case len(preErrs) > 0:
			cond(false, "PreHookFailed", errors.Join(preErrs...).Error())
		case len(postErrs) > 0:
			cond(false, "PostHookFailed", errors.Join(postErrs...).Error())
		default:
			cond(true, "Quiesced", fmt.Sprintf("%d pods", len(done)))
		}
		if len(postErrs) > 0 {
			r.Errs = append(r.Errs, fmt.Errorf("post hook: %w", errors.Join(postErrs...)))
		}
	}
}

// quiescePods finds the running pods on this node mounting a CSI volume
// backed by one of datasets.
func (a *Agent) quiescePods(ctx context.Context, datasets []string) ([]PodRef, error) {
	vols, err := a.Cluster.CSIVolumes(ctx)
	if err != nil {
		return nil, err
	}
	leaf := map[string]bool{}
	for _, d := range datasets {
		leaf[path.Base(d)] = true
		leaf[d] = true
	}
	seen := map[string]bool{}
	var out []PodRef
	for _, v := range vols {
		h := strings.TrimPrefix(v.Handle, "/")
		if !leaf[h] && !leaf[path.Base(h)] {
			continue
		}
		pods, err := a.Cluster.ClaimPods(ctx, v.ClaimNS, v.ClaimName)
		if err != nil {
			return nil, err
		}
		for _, pod := range pods {
			// Only pods that opted in (AnnotationQuiesce) run hooks.
			if pod.Node != a.Node || !pod.Quiesce || seen[pod.Namespace+"/"+pod.Name] {
				continue
			}
			seen[pod.Namespace+"/"+pod.Name] = true
			out = append(out, pod)
		}
	}
	return out, nil
}
