package service

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	"github.com/jeefy/booty/pkg/zfs/guard"
)

// PreviewError is a refused change with the preview that explains why.
type PreviewError struct {
	Err     error
	Preview Preview
}

func (e *PreviewError) Error() string {
	if e.Err == ErrBlocked {
		return fmt.Sprintf("%v: %s", e.Err, e.Preview.Findings.Of(guard.Block))
	}
	if e.Err == ErrConfirmation {
		return fmt.Sprintf("%v: type %q to confirm", e.Err, e.Preview.ConfirmName)
	}
	return e.Err.Error()
}

func (e *PreviewError) Unwrap() error { return e.Err }

// JobRequest is the body of POST /api/zfs/jobs.
type JobRequest struct {
	// Namespace defaults to DefaultJobNamespace.
	Namespace string `json:"namespace,omitempty"`
	// NodeName defaults to the target's node.
	NodeName   string            `json:"nodeName,omitempty"`
	Action     zfsv1.JobAction   `json:"action"`
	TargetRef  zfsv1.TargetRef   `json:"targetRef"`
	Parameters map[string]string `json:"parameters,omitempty"`
	DryRun     bool              `json:"dryRun,omitempty"`
	// Confirm is the typed confirmation: the preview's confirmName.
	// Required for every real run, and for a dry run of a destructive
	// action.
	Confirm string `json:"confirm,omitempty"`
}

// JobResult is a created ZFSJob.
type JobResult struct {
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	Preview   Preview `json:"preview"`
	Job       Object  `json:"job"`
}

// JobObject builds the ZFSJob for req (without a name).
func JobObject(req JobRequest, actor string) Object {
	spec := map[string]any{
		"action":    string(req.Action),
		"targetRef": map[string]any{"kind": req.TargetRef.Kind, "name": req.TargetRef.Name},
	}
	if req.NodeName != "" {
		spec["nodeName"] = req.NodeName
	}
	if len(req.Parameters) > 0 {
		ps := map[string]any{}
		for k, v := range req.Parameters {
			ps[k] = v
		}
		spec["parameters"] = ps
	}
	if req.DryRun {
		spec["dryRun"] = true
	}
	md := map[string]any{"namespace": nonEmpty(req.Namespace, DefaultJobNamespace)}
	if actor != "" {
		md["annotations"] = map[string]any{AnnotationRequestedBy: actor}
	}
	return Object{"apiVersion": APIVersion, "kind": "ZFSJob", "metadata": md, "spec": spec}
}

// CreateJob previews req and, unless guardrails block it or the typed
// confirmation is wrong, creates the ZFSJob for actor. Every real run
// needs the typed confirmation. A dry run needs it only for a destructive
// action: the agent checks spec.confirm before it stops a dry run, so
// Booty refuses here rather than create a job that ends Failed.
// Destructive jobs carry the confirmation in spec.confirm for the agent's
// own check. Dry runs are created even when blocked: the agent reports
// the findings in their status.
func (s *Service) CreateJob(ctx context.Context, req JobRequest, actor string) (JobResult, error) {
	p, manifest, err := s.preview(ctx, PreviewRequest{Object: JobObject(req, actor)})
	if err != nil {
		return JobResult{}, err
	}
	if p.Blocked && !req.DryRun {
		return JobResult{}, &PreviewError{Err: ErrBlocked, Preview: p}
	}
	if (p.Destructive || !req.DryRun) && req.Confirm != p.ConfirmName {
		return JobResult{}, &PreviewError{Err: ErrConfirmation, Preview: p}
	}
	spec := manifest["spec"].(map[string]any)
	if p.Destructive && req.Confirm != "" {
		spec["confirm"] = req.Confirm
	}
	md := manifest["metadata"].(map[string]any)
	name := strings.ReplaceAll(string(req.Action), ".", "-")
	name = strings.ToLower(name) + "-" + randSuffix()
	md["name"] = name
	if err := s.Kube.Create(ctx, mustKind("ZFSJob"), manifest); err != nil {
		return JobResult{}, err
	}
	p.Name = name
	p.Manifest = YAML(manifest)
	return JobResult{Namespace: str(md, "namespace"), Name: name, Preview: p, Job: manifest}, nil
}

func randSuffix() string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// ApplyRequest is the body of POST /api/zfs/objects.
type ApplyRequest struct {
	Object Object `json:"object"`
	// Confirm is the typed confirmation (the preview's confirmName).
	Confirm string `json:"confirm"`
	// GitOps commits a new object to Booty's GitOps repo instead of
	// applying it.
	GitOps bool `json:"gitops,omitempty"`
}

// Apply modes.
const (
	ModeApplied   = "applied"
	ModeCommitted = "committed"
	// ModePatch: the object belongs to another Argo CD Application; the
	// patch must be committed to its source. Nothing was changed.
	ModePatch = "patch"
)

// ApplyResult says what happened to an ApplyRequest.
type ApplyResult struct {
	Mode    string  `json:"mode"`
	Commit  string  `json:"commit,omitempty"`
	Path    string  `json:"path,omitempty"`
	Preview Preview `json:"preview"`
}

// Apply creates or patches a desired-state object (ZFSPool, ZFSDataset,
// ZFSBlockDevice, ZFSSnapshotPolicy, ZFSReplicationPipeline). GitOps-
// managed objects are committed to Booty's repo when it owns them, or
// returned as a patch otherwise; never applied behind Argo CD's back.
func (s *Service) Apply(ctx context.Context, req ApplyRequest, actor string) (ApplyResult, error) {
	if req.Object != nil && str(req.Object, "kind") == "ZFSJob" {
		return ApplyResult{}, fmt.Errorf("%w: create ZFSJobs through /api/zfs/jobs", ErrInvalid)
	}
	p, manifest, err := s.preview(ctx, req.toPreview())
	if err != nil {
		return ApplyResult{}, err
	}
	if p.Blocked {
		return ApplyResult{}, &PreviewError{Err: ErrBlocked, Preview: p}
	}
	if req.Confirm != p.ConfirmName {
		return ApplyResult{}, &PreviewError{Err: ErrConfirmation, Preview: p}
	}
	k := mustKind(p.Kind)
	if g := p.GitOps; g != nil {
		if !g.Committable {
			return ApplyResult{Mode: ModePatch, Preview: p}, nil
		}
		msg := fmt.Sprintf("feat(zfs): %s %s %s", map[bool]string{true: "update", false: "add"}[p.Exists], k.Kind, p.Name)
		if actor != "" {
			msg += "\n\nRequested-by: " + actor
		}
		sha, err := s.Git.Commit(ctx, g.Path, []byte(p.Manifest), msg)
		if err != nil {
			return ApplyResult{}, err
		}
		return ApplyResult{Mode: ModeCommitted, Commit: sha, Path: g.Path, Preview: p}, nil
	}
	if err := s.Kube.Apply(ctx, k, manifest); err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{Mode: ModeApplied, Preview: p}, nil
}

func (r ApplyRequest) toPreview() PreviewRequest {
	return PreviewRequest{Object: r.Object, GitOps: r.GitOps}
}
