// Package service is Booty's server-side view of the ZFS resources: it
// lists and reads the storage.bluefin.io objects through the Kubernetes
// API, previews changes with the same guardrails (pkg/zfs/guard) and
// rendering (pkg/zfs/plan) the agent uses, creates ZFSJobs, applies or
// commits desired-state objects (GitOps-aware), streams status deltas and
// Events, and proxies snapshot browse/download/diff and /metrics to the
// agent pod on the object's node. It holds no HTTP routing and no
// authorization; pkg/server maps it onto /api/zfs.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// Object is a Kubernetes object as decoded JSON.
type Object = map[string]any

// KindInfo describes one ZFS resource kind.
type KindInfo struct {
	Kind string `json:"kind"`
	// Plural is the Kubernetes resource name.
	Plural string `json:"plural"`
	// Resource is the /api/zfs/<resource> path segment.
	Resource   string `json:"resource"`
	Namespaced bool   `json:"namespaced"`
}

// Kinds are the ZFS kinds Booty serves, in display order.
var Kinds = []KindInfo{
	{Kind: "ZFSPool", Plural: "zfspools", Resource: "pools"},
	{Kind: "ZFSBlockDevice", Plural: "zfsblockdevices", Resource: "devices"},
	{Kind: "ZFSDataset", Plural: "zfsdatasets", Resource: "datasets"},
	{Kind: "ZFSSnapshotPolicy", Plural: "zfssnapshotpolicies", Resource: "policies", Namespaced: true},
	{Kind: "ZFSReplicationPipeline", Plural: "zfsreplicationpipelines", Resource: "pipelines", Namespaced: true},
	{Kind: "ZFSJob", Plural: "zfsjobs", Resource: "jobs", Namespaced: true},
}

// APIVersion of every ZFS kind.
var APIVersion = zfsv1.GroupVersion.String()

// Annotations and labels Booty reads or sets.
const (
	// AnnotationRequestedBy names the user a ZFSJob was created for
	// (mirrors agent.AnnotationRequestedBy).
	AnnotationRequestedBy = "storage.bluefin.io/requested-by"
	// ArgoTrackingID is the annotation Argo CD 3.x writes on every object
	// an Application manages (its default resource tracking, which Booty's
	// argocd-cm keeps): "<app>:<group>/<kind>:<namespace>/<name>", where
	// namespace is the Application's destination namespace for
	// cluster-scoped kinds.
	ArgoTrackingID = "argocd.argoproj.io/tracking-id"
	// ArgoInstance is the legacy owner label (or annotation) of Argo CD
	// installs that track resources by label with this instanceLabelKey.
	ArgoInstance = "argocd.argoproj.io/instance"
	// ArgoInstallationID is the annotation Argo CD writes next to the
	// tracking-id on installs whose argocd-cm sets installationID.
	ArgoInstallationID = "argocd.argoproj.io/installation-id"
	// FieldManager owns what Booty server-side-applies.
	FieldManager = "booty"
	// DefaultJobNamespace is where ZFSJobs go without a namespace.
	DefaultJobNamespace = "booty-zfs"
)

// Errors the HTTP layer maps onto status codes.
var (
	ErrNotFound     = errors.New("not found")
	ErrInvalid      = errors.New("invalid request")
	ErrConfirmation = errors.New("typed confirmation does not match")
	ErrBlocked      = errors.New("blocked by guardrails")
	ErrNoAgent      = errors.New("no running booty-zfs-agent on node")
)

// KindByResource looks a kind up by its /api/zfs path segment.
func KindByResource(r string) (KindInfo, bool) {
	for _, k := range Kinds {
		if k.Resource == r {
			return k, true
		}
	}
	return KindInfo{}, false
}

// KindByName looks a kind up by its Kind.
func KindByName(kind string) (KindInfo, bool) {
	for _, k := range Kinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return KindInfo{}, false
}

// Event is a Kubernetes Event about a ZFS object.
type Event struct {
	UID           string `json:"uid"`
	Type          string `json:"type"`
	Reason        string `json:"reason"`
	Message       string `json:"message"`
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	Namespace     string `json:"namespace,omitempty"`
	Count         int32  `json:"count,omitempty"`
	LastTimestamp string `json:"lastTimestamp,omitempty"`
}

// Kube is the cluster access the service needs. Get returns an error
// matching ErrNotFound for a missing object.
type Kube interface {
	// List lists a kind; namespace "" lists every namespace.
	List(ctx context.Context, k KindInfo, namespace string) ([]Object, error)
	Get(ctx context.Context, k KindInfo, namespace, name string) (Object, error)
	// Apply server-side-applies obj (field manager FieldManager).
	Apply(ctx context.Context, k KindInfo, obj Object) error
	// Create creates obj; it fails if the object exists.
	Create(ctx context.Context, k KindInfo, obj Object) error
	// Events lists Events whose involved object is a ZFS kind.
	Events(ctx context.Context) ([]Event, error)
	// Agent sends GET path?query to the booty-zfs-agent pod on node.
	// A non-2xx answer is returned as a response, not an error.
	Agent(ctx context.Context, node, path string, query url.Values) (*http.Response, error)
}

// Git commits files to Booty's GitOps repository.
type Git interface {
	// Exists reports whether path exists on the main branch.
	Exists(ctx context.Context, path string) (bool, error)
	// Commit writes content to path and returns the commit SHA.
	Commit(ctx context.Context, path string, content []byte, message string) (string, error)
}

// Service implements the ZFS API on top of Kube and (optionally) Git.
type Service struct {
	Kube Kube
	// Git is nil until the GitOps repository is bootstrapped.
	Git Git
	// GitOpsApp is the Argo CD Application whose objects Booty may commit
	// (platform.ZFSAppName) and ResourcesDir where it commits them.
	GitOpsApp    string
	ResourcesDir string
}

// List returns every object of k (namespace "" for all), sorted by
// namespace and name, without managedFields.
func (s *Service) List(ctx context.Context, k KindInfo, namespace string) ([]Object, error) {
	items, err := s.Kube.List(ctx, k, namespace)
	if err != nil {
		return nil, err
	}
	for _, o := range items {
		stripManaged(o)
	}
	sort.SliceStable(items, func(i, j int) bool {
		ni, nj := nsName(items[i]), nsName(items[j])
		return ni < nj
	})
	return items, nil
}

// Get returns one object without managedFields.
func (s *Service) Get(ctx context.Context, k KindInfo, namespace, name string) (Object, error) {
	if k.Namespaced && namespace == "" {
		return nil, fmt.Errorf("%w: %s needs a namespace", ErrInvalid, k.Kind)
	}
	o, err := s.Kube.Get(ctx, k, namespace, name)
	if err != nil {
		return nil, err
	}
	stripManaged(o)
	return o, nil
}

// Events returns the ZFS Events, newest last.
func (s *Service) Events(ctx context.Context) ([]Event, error) {
	evs, err := s.Kube.Events(ctx)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].LastTimestamp < evs[j].LastTimestamp })
	return evs, nil
}

func stripManaged(o Object) {
	if md, ok := o["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
	}
}

func meta(o Object) map[string]any {
	md, _ := o["metadata"].(map[string]any)
	return md
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func nsName(o Object) string {
	md := meta(o)
	return str(md, "namespace") + "/" + str(md, "name")
}

// decode converts between an Object and a typed API struct.
func decode(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
