// Package agent is the per-node logic of booty-zfs-agent: it discovers
// disks, pools and datasets on the host, adopts what exists into
// ZFSBlockDevice/ZFSPool/ZFSDataset objects (adopted objects are only
// observed), keeps their status current, exports Prometheus metrics,
// forwards zed events as Kubernetes Events, runs ZFSJobs (validate,
// render, guardrails, dry-run, run) and creates or grows the pools and
// datasets users declare.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// FieldManager is the Server-Side Apply owner of everything the agent writes.
const FieldManager = "booty-zfs-agent"

// Kinds the agent reads and writes.
const (
	KindBlockDevice = "ZFSBlockDevice"
	KindPool        = "ZFSPool"
	KindDataset     = "ZFSDataset"
	KindJob         = "ZFSJob"
	KindPolicy      = "ZFSSnapshotPolicy"
	KindPipeline    = "ZFSReplicationPipeline"
)

// namespacedPlural are the namespaced kinds' resource names.
var namespacedPlural = map[string]string{
	KindJob:      "zfsjobs",
	KindPolicy:   "zfssnapshotpolicies",
	KindPipeline: "zfsreplicationpipelines",
}

// Labels and annotations the agent sets on objects it adopts.
const (
	LabelNode         = "storage.bluefin.io/node"
	AnnotationAdopted = "storage.bluefin.io/adopted"
	// AnnotationManage set to "true" opts an adopted object into
	// desired-state reconcile.
	AnnotationManage = "storage.bluefin.io/manage"
	// AnnotationRequestedBy names the user a ZFSJob was created for. Booty
	// sets it; until login (A1) exists it is informational only.
	AnnotationRequestedBy = "storage.bluefin.io/requested-by"
)

// DefaultNamespace is the agent's namespace, where key Secrets live.
const DefaultNamespace = "booty-zfs"

// EventNamespace is where Events about the cluster-scoped ZFS objects go
// (kubectl describe looks there for cluster-scoped objects).
const EventNamespace = "default"

// Kube is the cluster API the agent needs. Get returns an error matching
// k8s.IsNotFound for a missing object.
type Kube interface {
	Get(ctx context.Context, kind, name string, dst any) error
	List(ctx context.Context, kind string, dst any) error
	// Apply server-side-applies obj (metadata and spec).
	Apply(ctx context.Context, kind, name string, obj any) error
	// ApplyStatus server-side-applies obj to the status subresource.
	ApplyStatus(ctx context.Context, kind, name string, obj any) error
	CreateEvent(ctx context.Context, namespace string, ev any) error
	// ListJobs lists ZFSJobs in all namespaces.
	ListJobs(ctx context.Context, dst any) error
	// ApplyJobStatus server-side-applies obj to a ZFSJob's status.
	ApplyJobStatus(ctx context.Context, namespace, name string, obj any) error
	// ListAll lists a namespaced kind (ZFSSnapshotPolicy,
	// ZFSReplicationPipeline) in all namespaces.
	ListAll(ctx context.Context, kind string, dst any) error
	// ApplyStatusNS server-side-applies obj to a namespaced object's status.
	ApplyStatusNS(ctx context.Context, kind, namespace, name string, obj any) error
	// GetSecret returns a Secret's decoded data.
	GetSecret(ctx context.Context, namespace, name string) (map[string][]byte, error)
}

// KubeClient implements Kube with Booty's Kubernetes client.
type KubeClient struct {
	C *k8s.Client
}

var apiVersion = zfsv1.GroupVersion.String()

func (k KubeClient) path(kind, name string) (string, error) {
	return k8s.ResourcePath(apiVersion, kind, "", name)
}

// Get implements Kube.
func (k KubeClient) Get(ctx context.Context, kind, name string, dst any) error {
	p, err := k.path(kind, name)
	if err != nil {
		return err
	}
	return k.C.GetResource(ctx, p, dst)
}

// List implements Kube.
func (k KubeClient) List(ctx context.Context, kind string, dst any) error {
	p, err := k.path(kind, "")
	if err != nil {
		return err
	}
	return k.C.ListResources(ctx, p, dst)
}

// Apply implements Kube.
func (k KubeClient) Apply(ctx context.Context, kind, name string, obj any) error {
	p, err := k.path(kind, name)
	if err != nil {
		return err
	}
	return k.apply(ctx, p, obj)
}

// ApplyStatus implements Kube.
func (k KubeClient) ApplyStatus(ctx context.Context, kind, name string, obj any) error {
	p, err := k.path(kind, name)
	if err != nil {
		return err
	}
	return k.apply(ctx, p+"/status", obj)
}

func (k KubeClient) apply(ctx context.Context, path string, obj any) error {
	b, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	return k.C.ApplyRaw(ctx, path, b, "", FieldManager)
}

// CreateEvent implements Kube.
func (k KubeClient) CreateEvent(ctx context.Context, namespace string, ev any) error {
	p, err := k8s.ResourcePath("v1", "Event", namespace, "")
	if err != nil {
		return err
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return k.C.CreateResource(ctx, p, b)
}

// ListJobs implements Kube.
func (k KubeClient) ListJobs(ctx context.Context, dst any) error {
	return k.C.ListResources(ctx, "/apis/"+apiVersion+"/zfsjobs", dst)
}

// ApplyJobStatus implements Kube.
func (k KubeClient) ApplyJobStatus(ctx context.Context, namespace, name string, obj any) error {
	p, err := k8s.ResourcePath(apiVersion, KindJob, namespace, name)
	if err != nil {
		return err
	}
	return k.apply(ctx, p+"/status", obj)
}

// ListAll implements Kube.
func (k KubeClient) ListAll(ctx context.Context, kind string, dst any) error {
	pl, ok := namespacedPlural[kind]
	if !ok {
		return fmt.Errorf("%s is not a namespaced ZFS kind", kind)
	}
	return k.C.ListResources(ctx, "/apis/"+apiVersion+"/"+pl, dst)
}

// ApplyStatusNS implements Kube.
func (k KubeClient) ApplyStatusNS(ctx context.Context, kind, namespace, name string, obj any) error {
	pl, ok := namespacedPlural[kind]
	if !ok {
		return fmt.Errorf("%s is not a namespaced ZFS kind", kind)
	}
	return k.apply(ctx, "/apis/"+apiVersion+"/namespaces/"+url.PathEscape(namespace)+"/"+pl+"/"+url.PathEscape(name)+"/status", obj)
}

// nsStatusPatch is the SSA body for a namespaced status apply.
func nsStatusPatch(kind, namespace, name string, status any) map[string]any {
	return map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"status":     status,
	}
}

// GetSecret implements Kube.
func (k KubeClient) GetSecret(ctx context.Context, namespace, name string) (map[string][]byte, error) {
	s, err := k.C.GetSecret(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return s.Data, nil
}

// statusPatch is the SSA body for a status subresource apply.
func statusPatch(kind, name string, status any) map[string]any {
	return map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"status":     status,
	}
}
