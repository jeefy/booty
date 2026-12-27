package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	"github.com/jeefy/booty/pkg/zfs/guard"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// Preview is what a change would do: the host commands the agent will
// run, guardrail findings, the typed confirmation it needs and, for
// GitOps-managed objects, how it reaches Git.
type Preview struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	// Node the change runs on.
	Node string `json:"node,omitempty"`
	// CLI is the rendered host CLI (comments for scheduled kinds).
	CLI      string         `json:"cli"`
	Findings guard.Findings `json:"findings"`
	// Blocked: a Block finding stops the change.
	Blocked bool `json:"blocked"`
	// Destructive jobs need spec.confirm on the ZFSJob as well.
	Destructive bool `json:"destructive"`
	// ConfirmName is what the user must type to confirm the change.
	ConfirmName string `json:"confirmName"`
	// Exists: the object is already in the cluster (patch, not create).
	Exists bool `json:"exists"`
	// Manifest is the YAML Booty applies (or commits).
	Manifest string      `json:"manifest"`
	GitOps   *GitOpsInfo `json:"gitops,omitempty"`
}

// GitOpsInfo describes a GitOps-managed object.
type GitOpsInfo struct {
	// Instance is the owning Argo CD Application.
	Instance string `json:"instance"`
	// Committable: Booty commits the manifest to Path in its own repo.
	// Otherwise the patch has to be committed to the instance's source.
	Committable bool   `json:"committable"`
	Path        string `json:"path,omitempty"`
	// Patch is a YAML merge patch from the live object to the change.
	Patch string `json:"patch"`
}

// PreviewRequest is the body of POST /api/zfs/preview.
type PreviewRequest struct {
	Object Object `json:"object"`
	// GitOps asks for a new object to be committed to Booty's repo.
	GitOps bool `json:"gitops,omitempty"`
}

// Preview renders req without changing anything.
func (s *Service) Preview(ctx context.Context, req PreviewRequest) (Preview, error) {
	p, _, err := s.preview(ctx, req)
	return p, err
}

func (s *Service) preview(ctx context.Context, req PreviewRequest) (Preview, Object, error) {
	obj := req.Object
	if obj == nil {
		return Preview{}, nil, fmt.Errorf("%w: object is required", ErrInvalid)
	}
	k, ok := KindByName(str(obj, "kind"))
	if !ok {
		return Preview{}, nil, fmt.Errorf("%w: unsupported kind %q", ErrInvalid, str(obj, "kind"))
	}
	if v := str(obj, "apiVersion"); v != "" && v != APIVersion {
		return Preview{}, nil, fmt.Errorf("%w: apiVersion must be %s", ErrInvalid, APIVersion)
	}
	obj["apiVersion"] = APIVersion
	md := meta(obj)
	if md == nil {
		md = map[string]any{}
		obj["metadata"] = md
	}
	if k.Namespaced && str(md, "namespace") == "" {
		md["namespace"] = DefaultJobNamespace
	}
	if !k.Namespaced {
		delete(md, "namespace")
	}
	name := str(md, "name")
	if name == "" && k.Kind != "ZFSJob" {
		return Preview{}, nil, fmt.Errorf("%w: metadata.name is required", ErrInvalid)
	}
	p := Preview{Kind: k.Kind, Name: name, Namespace: str(md, "namespace")}
	var live Object
	if name != "" {
		l, err := s.Kube.Get(ctx, k, p.Namespace, name)
		switch {
		case err == nil:
			live, p.Exists = l, true
		case !errors.Is(err, ErrNotFound):
			return Preview{}, nil, err
		}
	}
	var err error
	switch k.Kind {
	case "ZFSJob":
		err = s.previewJob(ctx, obj, &p)
	case "ZFSPool":
		err = s.previewPool(ctx, obj, live, &p)
	case "ZFSDataset":
		err = previewDataset(obj, live, &p)
	case "ZFSBlockDevice":
		var o zfsv1.ZFSBlockDevice
		if err = decode(obj, &o); err == nil {
			p.Node, p.ConfirmName = o.Spec.NodeName, name
			p.CLI = fmt.Sprintf("# ZFSBlockDevice %s: power policy and SMART schedule are applied by the agent on %s", o.Spec.ByIDPath, o.Spec.NodeName)
		}
	case "ZFSSnapshotPolicy":
		var o zfsv1.ZFSSnapshotPolicy
		if err = decode(obj, &o); err == nil {
			p.Node, p.ConfirmName = o.Spec.TargetSelector.NodeName, name
			p.CLI = fmt.Sprintf("# no command now: the agent on %s snapshots %s on schedule (zfs snapshot%s, owned-only pruning)",
				o.Spec.TargetSelector.NodeName, strings.Join(o.Spec.TargetSelector.DatasetPatterns, ", "), map[bool]string{true: " -r"}[o.Spec.Recursive])
			if o.Spec.TargetSelector.NodeName == "" || len(o.Spec.TargetSelector.DatasetPatterns) == 0 {
				err = fmt.Errorf("%w: targetSelector.nodeName and datasetPatterns are required", ErrInvalid)
			}
		}
	case "ZFSReplicationPipeline":
		var o zfsv1.ZFSReplicationPipeline
		if err = decode(obj, &o); err == nil {
			p.Node, p.ConfirmName = o.Spec.Source.NodeName, name
			flags := ""
			if o.Spec.RawEncrypted {
				flags += " -w"
			}
			if o.Spec.Compressed {
				flags += " -c"
			}
			p.CLI = fmt.Sprintf("# no command now: on schedule %q the agent on %s runs\n# zfs send%s %s@<snapshot> | ssh ... zfs receive%s %s",
				nonEmpty(o.Spec.Schedule, "*/15 * * * *"), o.Spec.Source.NodeName, flags, o.Spec.Source.Dataset,
				map[bool]string{true: " -s"}[o.Spec.Resumable], o.Spec.Target.Dataset)
			if o.Spec.Source.NodeName == "" || o.Spec.Source.Dataset == "" || o.Spec.Target.Dataset == "" {
				err = fmt.Errorf("%w: source.nodeName, source.dataset and target.dataset are required", ErrInvalid)
			}
		}
	}
	if err != nil {
		if !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrNotFound) {
			err = fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return Preview{}, nil, err
	}
	if p.Findings == nil {
		p.Findings = guard.Findings{}
	}
	p.Blocked = p.Findings.Blocked()
	manifest := Clean(k, obj)
	p.Manifest = YAML(manifest)
	if inst := argoOwner(k, live); inst != "" || (live == nil && (argoOwner(k, obj) != "" || req.GitOps)) {
		if inst == "" {
			inst = nonEmpty(argoOwner(k, obj), s.GitOpsApp)
		}
		g := &GitOpsInfo{Instance: inst}
		var base any = Object{}
		if live != nil {
			base = Clean(k, live)
		}
		g.Patch = YAML(MergePatch(base, manifest))
		if inst == s.GitOpsApp && s.Git != nil && k.Kind != "ZFSJob" {
			g.Path = s.gitPath(k, p.Namespace, name)
			if live == nil {
				g.Committable = true
			} else if ok, err := s.Git.Exists(ctx, g.Path); err != nil {
				return Preview{}, nil, err
			} else {
				g.Committable = ok
			}
			if !g.Committable {
				g.Path = ""
			}
		}
		p.GitOps = g
	}
	return p, manifest, nil
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// argoOwner is the Argo CD Application that manages o (of kind k), or "".
// Argo CD 3.x tracks by the ArgoTrackingID annotation. Its value counts
// only when it names o itself, so a copied manifest does not inherit the
// owner. For cluster-scoped kinds Argo CD writes the Application's
// destination namespace there, so the namespace is compared only for
// namespaced kinds. Installs that track by label use the legacy
// ArgoInstance label or annotation. app.kubernetes.io/instance is not an
// owner: Helm sets it too.
func argoOwner(k KindInfo, o Object) string {
	md := meta(o)
	annotations, _ := md["annotations"].(map[string]any)
	if id := strings.SplitN(str(annotations, ArgoTrackingID), ":", 3); len(id) == 3 && id[0] != "" {
		group, kind, _ := strings.Cut(id[1], "/")
		ns, name, _ := strings.Cut(id[2], "/")
		if group == zfsv1.GroupVersion.Group && kind == k.Kind && name == str(md, "name") &&
			(!k.Namespaced || ns == str(md, "namespace")) {
			return id[0]
		}
	}
	for _, key := range []string{"labels", "annotations"} {
		if m, ok := md[key].(map[string]any); ok {
			if v := str(m, ArgoInstance); v != "" {
				return v
			}
		}
	}
	return ""
}

func (s *Service) gitPath(k KindInfo, namespace, name string) string {
	if k.Namespaced {
		return fmt.Sprintf("%s/%s/%s/%s.yaml", s.ResourcesDir, k.Plural, namespace, name)
	}
	return fmt.Sprintf("%s/%s/%s.yaml", s.ResourcesDir, k.Plural, name)
}

// facts builds guardrail facts for node from the ZFSBlockDevice and
// ZFSPool status its agent reports (node RAM is unknown here: no dedup
// RAM check).
func (s *Service) facts(ctx context.Context, node string) (guard.Facts, error) {
	f := guard.Facts{Devices: map[string]guard.Device{}, Pools: map[string]guard.Pool{}}
	devs, err := s.Kube.List(ctx, mustKind("ZFSBlockDevice"), "")
	if err != nil {
		return f, err
	}
	for _, o := range devs {
		var d zfsv1.ZFSBlockDevice
		if decode(o, &d) != nil || d.Spec.ByIDPath == "" || d.Spec.NodeName != node {
			continue
		}
		dev := guard.Device{Path: d.Spec.ByIDPath, Bus: string(d.Status.BusType), SMR: d.Status.IsSMR,
			SizeBytes: d.Status.CapacityBytes, Pool: d.Status.PoolAssignment}
		f.Devices[d.Spec.ByIDPath] = dev
		f.Devices[filepath.Base(d.Spec.ByIDPath)] = dev
	}
	pools, err := s.Kube.List(ctx, mustKind("ZFSPool"), "")
	if err != nil {
		return f, err
	}
	for _, o := range pools {
		var p zfsv1.ZFSPool
		if decode(o, &p) != nil || p.Spec.PoolName == "" || p.Spec.NodeName != node {
			continue
		}
		f.Pools[p.Spec.PoolName] = guard.Pool{Name: p.Spec.PoolName, SizeBytes: p.Status.SizeBytes, AllocBytes: p.Status.AllocBytes}
	}
	return f, nil
}

func mustKind(kind string) KindInfo {
	k, ok := KindByName(kind)
	if !ok {
		panic("unknown kind " + kind)
	}
	return k
}

// resolveTarget mirrors the agent's target resolution from the cluster
// objects and returns the target's node.
func (s *Service) resolveTarget(ctx context.Context, spec zfsv1.ZFSJobSpec) (plan.Target, string, error) {
	ref := spec.TargetRef
	t := plan.Target{Kind: ref.Kind}
	k, ok := KindByName(ref.Kind)
	if !ok || k.Namespaced {
		return t, "", fmt.Errorf("%w: unsupported target kind %q", ErrInvalid, ref.Kind)
	}
	if ref.Name == "" {
		return t, "", fmt.Errorf("%w: targetRef.name is required", ErrInvalid)
	}
	o, err := s.Kube.Get(ctx, k, "", ref.Name)
	if err != nil {
		return t, "", fmt.Errorf("%s %s: %w", ref.Kind, ref.Name, err)
	}
	var node string
	switch ref.Kind {
	case "ZFSPool":
		var p zfsv1.ZFSPool
		if err := decode(o, &p); err != nil {
			return t, "", err
		}
		node, t.Name, t.Pool = p.Spec.NodeName, p.Spec.PoolName, p.Spec.PoolName
	case "ZFSBlockDevice":
		var d zfsv1.ZFSBlockDevice
		if err := decode(o, &d); err != nil {
			return t, "", err
		}
		node, t.Name = d.Spec.NodeName, d.Spec.ByIDPath
	case "ZFSDataset":
		var d zfsv1.ZFSDataset
		if err := decode(o, &d); err != nil {
			return t, "", err
		}
		node, t.Name, t.Encryption = d.Spec.NodeName, d.Spec.Path, d.Spec.Encryption
		t.Pool, _, _ = strings.Cut(d.Spec.Path, "/")
		// Default mountpoint; the agent resolves the live one before running fio.
		t.Mountpoint = "/" + d.Spec.Path
	}
	return t, node, nil
}

func (s *Service) previewJob(ctx context.Context, obj Object, p *Preview) error {
	var j zfsv1.ZFSJob
	if err := decode(obj, &j); err != nil {
		return err
	}
	t, node, err := s.resolveTarget(ctx, j.Spec)
	if err != nil {
		return err
	}
	if j.Spec.NodeName == "" {
		j.Spec.NodeName = node
		spec, _ := obj["spec"].(map[string]any)
		if spec != nil {
			spec["nodeName"] = node
		}
	} else if j.Spec.NodeName != node {
		return fmt.Errorf("%w: %s %s is on node %q, not %q", ErrInvalid, j.Spec.TargetRef.Kind, j.Spec.TargetRef.Name, node, j.Spec.NodeName)
	}
	pl, err := plan.Job(j.Spec, t)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	f, err := s.facts(ctx, node)
	if err != nil {
		return err
	}
	p.Node, p.CLI, p.Destructive, p.ConfirmName = node, pl.CLI(), pl.Destructive, t.ConfirmName()
	p.Findings = jobFindings(t, pl, f)
	return nil
}

// jobFindings are the agent's job guardrails without the spec.confirm
// check, which Booty enforces itself from the typed confirmation.
func jobFindings(t plan.Target, p plan.Plan, f guard.Facts) guard.Findings {
	out := guard.Devices(p.NewDevices, f)
	if t.Kind == "ZFSBlockDevice" && p.Destructive {
		if d, ok := f.Device(t.Name); ok && d.Pool != "" {
			out = append(out, guard.Finding{Severity: guard.Block, Code: guard.CodeDeviceInPool,
				Message: fmt.Sprintf("%s belongs to pool %s; remove it from the pool first", t.Name, d.Pool)})
		}
	}
	if p.GrowsData {
		if pool, ok := f.Pools[t.Pool]; ok {
			out = append(out, guard.Capacity(pool)...)
		}
	}
	return out
}

func resolveVdevs(vs []zfsv1.Vdev) ([]zfsv1.Vdev, []string) {
	out := make([]zfsv1.Vdev, len(vs))
	var devs []string
	for i, v := range vs {
		v.Devices = slices.Clone(v.Devices)
		for j, d := range v.Devices {
			if !filepath.IsAbs(d) {
				v.Devices[j] = "/dev/disk/by-id/" + d
			}
		}
		devs = append(devs, v.Devices...)
		out[i] = v
	}
	return out, devs
}

func (s *Service) previewPool(ctx context.Context, obj, live Object, p *Preview) error {
	var o zfsv1.ZFSPool
	if err := decode(obj, &o); err != nil {
		return err
	}
	spec := o.Spec
	if spec.NodeName == "" || spec.PoolName == "" {
		return fmt.Errorf("%w: spec.nodeName and spec.poolName are required", ErrInvalid)
	}
	p.Node, p.ConfirmName = spec.NodeName, spec.PoolName
	f, err := s.facts(ctx, spec.NodeName)
	if err != nil {
		return err
	}
	var lp zfsv1.ZFSPool
	if live != nil {
		if err := decode(live, &lp); err != nil {
			return err
		}
	}
	var lines []string
	if lp.Status.Health == "" {
		if len(spec.Vdevs) == 0 {
			p.CLI = "# pool is not imported and spec.vdevs is empty: nothing to create"
			return nil
		}
		vdevs, devs := resolveVdevs(spec.Vdevs)
		p.Findings = guard.PoolCreate(spec, devs, f)
		step, err := plan.PoolCreate(spec, vdevs)
		if err != nil {
			return err
		}
		p.CLI = plan.Quote(step.Argv)
		return nil
	}
	inPool := map[string]bool{}
	for _, v := range lp.Status.VdevStatuses {
		inPool[v.Name] = true
		inPool[filepath.Base(v.Name)] = true
	}
	for path, d := range f.Devices {
		if d.Pool == spec.PoolName {
			inPool[path] = true
		}
	}
	var add []zfsv1.Vdev
	var addDevs []string
	resolved, _ := resolveVdevs(spec.Vdevs)
	for _, v := range resolved {
		present := 0
		for _, d := range v.Devices {
			if inPool[d] || inPool[filepath.Base(d)] {
				present++
			}
		}
		switch {
		case present == 0:
			add = append(add, v)
			addDevs = append(addDevs, v.Devices...)
		case present < len(v.Devices):
			return fmt.Errorf("%w: vdev %v is partly in the pool; use a pool.replace or pool.raidzExpand job", ErrInvalid, v.Devices)
		}
	}
	if len(add) > 0 {
		p.Findings = guard.PoolExpand(spec, add, addDevs, f)
		step, err := plan.PoolAdd(spec.PoolName, add)
		if err != nil {
			return err
		}
		lines = append(lines, plan.Quote(step.Argv))
	}
	want, have := plan.PoolProperties(spec), plan.PoolProperties(lp.Spec)
	for _, k := range plan.MutablePoolProperties {
		if v, ok := want[k]; ok && v != have[k] {
			lines = append(lines, plan.Quote([]string{"zpool", "set", k + "=" + v, spec.PoolName}))
		}
	}
	if len(lines) == 0 {
		lines = []string{"# no host change: the pool already matches"}
	}
	p.CLI = strings.Join(lines, "\n")
	return nil
}

func previewDataset(obj, live Object, p *Preview) error {
	var o zfsv1.ZFSDataset
	if err := decode(obj, &o); err != nil {
		return err
	}
	spec := o.Spec
	if spec.NodeName == "" || spec.Path == "" {
		return fmt.Errorf("%w: spec.nodeName and spec.path are required", ErrInvalid)
	}
	p.Node, p.ConfirmName = spec.NodeName, spec.Path
	var ld zfsv1.ZFSDataset
	if live != nil {
		if err := decode(live, &ld); err != nil {
			return err
		}
	}
	onHost := live != nil && (ld.Status.UsedBytes > 0 || ld.Status.ReferencedBytes > 0 || ld.Status.ObservedGeneration > 0)
	if !onHost {
		jwe := ""
		if e := spec.Encryption; e != nil && e.Enabled && e.KeyProvider == "tang-clevis" {
			jwe = "<clevis-jwe>"
		}
		step, err := plan.DatasetCreate(spec, jwe)
		if err != nil {
			return err
		}
		p.CLI = plan.Plan{Steps: []plan.Step{step}}.CLI()
		return nil
	}
	want, have := plan.DatasetProperties(spec.Properties), plan.DatasetProperties(ld.Spec.Properties)
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		if slices.Contains(plan.CreateOnlyDatasetProperties, k) || want[k] == have[k] {
			continue
		}
		lines = append(lines, plan.Quote([]string{"zfs", "set", k + "=" + want[k], spec.Path}))
	}
	if (spec.Encryption != nil && spec.Encryption.Enabled) != (ld.Spec.Encryption != nil && ld.Spec.Encryption.Enabled) {
		p.Findings = append(p.Findings, guard.Finding{Severity: guard.Warn, Code: "EncryptionImmutable",
			Message: "encryption cannot be changed on an existing dataset; the agent ignores it"})
	}
	if len(lines) == 0 {
		lines = []string{"# no host change: the dataset already matches"}
	}
	p.CLI = strings.Join(lines, "\n")
	return nil
}
