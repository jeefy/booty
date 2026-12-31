package infra

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jeefy/booty/pkg/platform"
)

// inClusterKinds is what UpgradeInPlace lists to find the in-cluster
// workloads on the Booty image's repository: the kinds that can run it;
// the Nodes, which tell which shut-off lab nodes a DaemonSet selects; and
// the Pods, which show how far such a DaemonSet has rolled on the others.
const inClusterKinds = "nodes,daemonsets,deployments,statefulsets,cronjobs,pods"

// imageRepository is image without its tag or digest:
// 10.77.0.1:5000/booty for 10.77.0.1:5000/booty:<sha>.
func imageRepository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

// onRepository reports whether image is repo, with or without a tag or a
// digest.
func onRepository(image, repo string) bool {
	return image == repo || strings.HasPrefix(image, repo+":") || strings.HasPrefix(image, repo+"@")
}

// rolloutPodSpec is the part of a pod spec, or a pod template's,
// inClusterRollout reads.
type rolloutPodSpec struct {
	NodeName       string             `json:"nodeName"`
	NodeSelector   map[string]string  `json:"nodeSelector"`
	InitContainers []rolloutContainer `json:"initContainers"`
	Containers     []rolloutContainer `json:"containers"`
}

// images returns the images of s's init containers and containers on repo.
func (s rolloutPodSpec) images(repo string) []string {
	var imgs []string
	for _, c := range slices.Concat(s.InitContainers, s.Containers) {
		if onRepository(c.Image, repo) {
			imgs = append(imgs, c.Image)
		}
	}
	return imgs
}

// staleImages returns imgs other than image and its ZFS agent image
// (platform.ZFSAgentImage), sorted and without duplicates. The agent
// DaemonSet runs the agent image, which is built from the same commit.
func staleImages(imgs []string, image string) []string {
	agent := platform.ZFSAgentImage(image)
	var stale []string
	for _, img := range imgs {
		if img != image && img != agent && !slices.Contains(stale, img) {
			stale = append(stale, img)
		}
	}
	sort.Strings(stale)
	return stale
}

// wantImages names image and, when it differs, its ZFS agent image.
func wantImages(image string) string {
	if a := platform.ZFSAgentImage(image); a != image {
		return image + " or " + a
	}
	return image
}

type rolloutContainer struct {
	Image string `json:"image"`
}

type rolloutTemplate struct {
	Spec rolloutPodSpec `json:"spec"`
}

// rolloutObject is one item of the List: a Node, DaemonSet, Deployment,
// StatefulSet, CronJob or Pod, with only the fields inClusterRollout reads.
type rolloutObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Namespace         string            `json:"namespace"`
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		Generation        int64             `json:"generation"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		OwnerReferences   []rolloutOwner    `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		rolloutPodSpec                 // a Pod's
		Replicas       *int64          `json:"replicas"`
		Template       rolloutTemplate `json:"template"`
		JobTemplate    struct {
			Spec struct {
				Template rolloutTemplate `json:"template"`
			} `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		// DaemonSet
		DesiredNumberScheduled int64 `json:"desiredNumberScheduled"`
		UpdatedNumberScheduled int64 `json:"updatedNumberScheduled"`
		NumberAvailable        int64 `json:"numberAvailable"`
		// Deployment and StatefulSet
		Replicas          int64  `json:"replicas"`
		UpdatedReplicas   int64  `json:"updatedReplicas"`
		AvailableReplicas int64  `json:"availableReplicas"`
		ReadyReplicas     int64  `json:"readyReplicas"`
		CurrentRevision   string `json:"currentRevision"`
		UpdateRevision    string `json:"updateRevision"`
		// Pod
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

// rolloutOwner is one of a Pod's owner references.
type rolloutOwner struct {
	Kind string `json:"kind"`
	UID  string `json:"uid"`
}

// ownedBy reports whether o, a Pod, belongs to the DaemonSet with uid.
func (o rolloutObject) ownedBy(uid string) bool {
	return slices.Contains(o.Metadata.OwnerReferences, rolloutOwner{Kind: "DaemonSet", UID: uid})
}

// ready reports whether o, a Pod, has the condition Ready True.
func (o rolloutObject) ready() bool {
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

// rollout is what one look at the cluster found: the in-cluster workloads
// on the Booty image's repository, and the stale pods the lab deletes so
// that a DaemonSet rolls past a shut-off node.
type rollout struct {
	workloads []rolloutWorkload // sorted by id
	deletes   []rolloutPod      // sorted by namespace and name
}

// rolloutWorkload is one in-cluster workload on the Booty image's
// repository.
type rolloutWorkload struct {
	kind      string // as the List names it: DaemonSet, CronJob, …
	namespace string
	id        string // "<kind> <namespace>/<name>", kind in lower case
	// A DaemonSet that targets a shut-off lab node: the other nodes it
	// targets, whose pods the lab checks, and the shut-off ones, sorted.
	on, off []string
	why     []string // why it has not finished moving onto the image
}

// rolloutPod is a stale pod of workload on node, which the lab deletes.
type rolloutPod struct {
	workload, namespace, name, node string
}

func (p rolloutPod) String() string { return p.namespace + "/" + p.name + " on " + p.node }

// lagging returns, sorted, why each workload of r that lags has not
// finished moving onto the image: "<id> <why>, <why>", followed by
// " (<node> is shut off)" for a DaemonSet that targets a shut-off node.
func (r rollout) lagging() []string {
	var l []string
	for _, w := range r.workloads {
		if len(w.why) == 0 {
			continue
		}
		reason := w.id + " " + strings.Join(w.why, ", ")
		if len(w.off) > 0 {
			reason += " (" + shutOff(w.off) + ")"
		}
		l = append(l, reason)
	}
	sort.Strings(l)
	return l
}

// podNamespaces returns, sorted, the namespaces of r's lagging workloads
// that run pods: all but CronJobs, whose lag is their template's.
func (r rollout) podNamespaces() []string {
	var nss []string
	for _, w := range r.workloads {
		if len(w.why) > 0 && w.kind != "CronJob" && !slices.Contains(nss, w.namespace) {
			nss = append(nss, w.namespace)
		}
	}
	sort.Strings(nss)
	return nss
}

// label names w in the report note of a finished wait. A DaemonSet that
// targets a shut-off node gets what the lab did on its other nodes: rolled
// are the nodes where the lab deleted its stale pods.
func (w rolloutWorkload) label(rolled []string) string {
	if len(w.off) == 0 {
		return w.id
	}
	var parts []string
	switch {
	case len(rolled) > 0:
		parts = append(parts, "rolled by the lab on "+strings.Join(rolled, ", "))
	case len(w.on) > 0:
		parts = append(parts, "up to date on "+strings.Join(w.on, ", "))
	}
	return w.id + " (" + strings.Join(append(parts, shutOff(w.off)), "; ") + ")"
}

// shutOff says that nodes are shut off.
func shutOff(nodes []string) string {
	if len(nodes) == 1 {
		return nodes[0] + " is shut off"
	}
	return strings.Join(nodes, ", ") + " are shut off"
}

// inClusterRollout reads list, the JSON of `kubectl get
// nodes,daemonsets,deployments,statefulsets,cronjobs,pods -A -o json` (a
// v1 List; its Nodes and Pods are optional), and returns the workloads
// with a container or init container on image's repository, why each of
// them that lags has not finished moving onto image, and the stale pods
// the lab deletes. Workloads off the repository do not count, so a
// cluster without any has nothing that lags.
//
// A workload lags while one of its images on the repository is neither
// image nor its ZFS agent image, which the agent DaemonSet runs
// (staleImages), or while it has not rolled out:
//   - a DaemonSet while its controller has not observed its generation or
//     its updated or available pods differ from desiredNumberScheduled;
//   - a Deployment while its controller has not observed its generation
//     or its updated, available or total replicas differ from
//     spec.replicas (default 1);
//   - a StatefulSet while its controller has not observed its generation,
//     its updated or ready replicas differ from spec.replicas (default 1)
//     or its current revision is not its update revision.
//
// A CronJob has no rollout: only its job template's images count.
//
// gone names the lab nodes whose domains are shut off. Phase 6's wave B
// shuts node2 off for good but leaves its Node behind until phase 7, so a
// DaemonSet pod on it is never available again. With RollingUpdate's
// default maxUnavailable of 1, as the ZFS agent has, that pod uses up the
// budget: the controller deletes it as an unavailable old pod, but with
// node2's kubelet gone it keeps a non-terminal phase next to its
// deletionTimestamp, so the controller still counts it as node2's pod and
// creates no replacement. It stays terminating and still uses up the
// budget, so the controller never deletes the available old pods on the
// other nodes. So a DaemonSet that targets a gone node, one whose Node the
// list holds and whose labels match the DaemonSet's nodeSelector (its only
// node constraint in the lab), is judged by its pods instead of its counts
// (daemonSetPods), and the lab deletes its stale pods on the other nodes
// for the controller to recreate them from the new template.
func inClusterRollout(list []byte, image string, gone []string) (rollout, error) {
	if strings.TrimSpace(image) == "" {
		return rollout{}, errors.New("no Booty image to look for")
	}
	repo := imageRepository(image)
	var l struct {
		Items []rolloutObject `json:"items"`
	}
	if err := json.Unmarshal(list, &l); err != nil {
		return rollout{}, fmt.Errorf("decode the workload list: %w (output: %.200s)", err, list)
	}
	var nodes, pods []rolloutObject
	for _, o := range l.Items {
		switch o.Kind {
		case "Node":
			nodes = append(nodes, o)
		case "Pod":
			pods = append(pods, o)
		}
	}
	sort.SliceStable(pods, func(i, j int) bool { return pods[i].Metadata.Name < pods[j].Metadata.Name })
	var r rollout
	for _, o := range l.Items {
		var spec rolloutPodSpec
		switch o.Kind {
		case "Node", "Pod":
			continue
		case "CronJob":
			spec = o.Spec.JobTemplate.Spec.Template.Spec
		case "DaemonSet", "Deployment", "StatefulSet":
			spec = o.Spec.Template.Spec
		default:
			return rollout{}, fmt.Errorf("unexpected %s %s/%s in the workload list", o.Kind, o.Metadata.Namespace, o.Metadata.Name)
		}
		imgs := spec.images(repo)
		if len(imgs) == 0 {
			continue
		}
		w := rolloutWorkload{
			kind:      o.Kind,
			namespace: o.Metadata.Namespace,
			id:        strings.ToLower(o.Kind) + " " + o.Metadata.Namespace + "/" + o.Metadata.Name,
		}
		if o.Kind == "DaemonSet" {
			for _, n := range nodes {
				if !selects(spec.NodeSelector, n.Metadata.Labels) {
					continue
				}
				if slices.Contains(gone, n.Metadata.Name) {
					w.off = append(w.off, n.Metadata.Name)
				} else {
					w.on = append(w.on, n.Metadata.Name)
				}
			}
			if len(w.off) == 0 {
				w.on = nil
			}
			sort.Strings(w.on)
			sort.Strings(w.off)
		}
		var del []rolloutPod
		switch stale := staleImages(imgs, image); {
		case len(stale) > 0:
			w.why = []string{"runs " + strings.Join(stale, " and ") + ", want " + wantImages(image)}
		case o.Kind == "CronJob":
			// No rollout: the next Job starts from the template.
		case len(w.off) > 0:
			w.why, del = daemonSetPods(o, w, pods, repo, image)
		default:
			w.why = rolloutLag(o)
		}
		r.workloads = append(r.workloads, w)
		r.deletes = append(r.deletes, del...)
	}
	sort.Slice(r.workloads, func(i, j int) bool { return r.workloads[i].id < r.workloads[j].id })
	sort.Slice(r.deletes, func(i, j int) bool {
		a, b := r.deletes[i], r.deletes[j]
		return a.namespace < b.namespace || a.namespace == b.namespace && a.name < b.name
	})
	return r, nil
}

// daemonSetPods returns why ds, a DaemonSet whose template already runs
// image or its ZFS agent image (staleImages) and that targets the
// shut-off nodes w.off, has not rolled out on the nodes w.on, and its
// pods there the lab deletes. pods are the List's Pods; those of ds name
// it in their owner references. Pods on a shut-off node, or not yet bound
// to a node, do not count. Each node of w.on needs exactly one pod of ds
// that is not terminating: it runs image or its agent image in every
// container on repo and is Ready. Every other pod of ds there that is not
// terminating is stale and is deleted, so the DaemonSet controller
// recreates it from the template; a new pod still missing or not ready
// lags. Nothing is deleted before the controller has observed ds's
// generation, as it could still recreate an old pod.
func daemonSetPods(ds rolloutObject, w rolloutWorkload, pods []rolloutObject, repo, image string) (why []string, del []rolloutPod) {
	if g := ds.Metadata.Generation; ds.Status.ObservedGeneration < g {
		return []string{fmt.Sprintf("has generation %d not yet observed (observed %d)", g, ds.Status.ObservedGeneration)}, nil
	}
	for _, node := range w.on {
		var current []string // pods that run image or its agent image
		stale := false
		for _, p := range pods {
			if p.Metadata.Namespace != ds.Metadata.Namespace || !p.ownedBy(ds.Metadata.UID) || p.Spec.NodeName != node || p.Metadata.DeletionTimestamp != nil {
				continue
			}
			imgs := p.Spec.images(repo)
			old := staleImages(imgs, image)
			switch {
			case len(imgs) == 0:
				why = append(why, fmt.Sprintf("has pod %s on %s not on %s", p.Metadata.Name, node, repo))
			case len(old) > 0:
				why = append(why, fmt.Sprintf("has pod %s on %s running %s", p.Metadata.Name, node, strings.Join(old, " and ")))
			default:
				if !p.ready() {
					why = append(why, fmt.Sprintf("has pod %s on %s not ready", p.Metadata.Name, node))
				}
				current = append(current, p.Metadata.Name)
				continue
			}
			stale = true
			del = append(del, rolloutPod{workload: w.id, namespace: p.Metadata.Namespace, name: p.Metadata.Name, node: node})
		}
		switch {
		case len(current) == 0 && !stale:
			why = append(why, fmt.Sprintf("has no pod on %s running %s", node, wantImages(image)))
		case len(current) > 1:
			why = append(why, fmt.Sprintf("has %d pods on %s running %s", len(current), node, wantImages(image)))
		}
	}
	return why, del
}

// selects reports whether a node with labels matches nodeSelector.
func selects(nodeSelector, labels map[string]string) bool {
	for k, v := range nodeSelector {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// rolloutLag returns why o, a DaemonSet, Deployment or StatefulSet whose
// template already runs the wanted image, has not rolled out.
func rolloutLag(o rolloutObject) []string {
	s := o.Status
	var why []string
	if s.ObservedGeneration < o.Metadata.Generation {
		why = append(why, fmt.Sprintf("has generation %d not yet observed (observed %d)", o.Metadata.Generation, s.ObservedGeneration))
	}
	want := int64(1)
	if o.Spec.Replicas != nil {
		want = *o.Spec.Replicas
	}
	short := func(what string, got, of int64) {
		why = append(why, fmt.Sprintf("%s %d of %d", what, got, of))
	}
	switch o.Kind {
	case "DaemonSet":
		if s.UpdatedNumberScheduled != s.DesiredNumberScheduled {
			short("updated", s.UpdatedNumberScheduled, s.DesiredNumberScheduled)
		}
		if s.NumberAvailable != s.DesiredNumberScheduled {
			short("available", s.NumberAvailable, s.DesiredNumberScheduled)
		}
	case "Deployment":
		if s.UpdatedReplicas != want {
			short("updated", s.UpdatedReplicas, want)
		}
		if s.AvailableReplicas != want {
			short("available", s.AvailableReplicas, want)
		}
		if s.Replicas != want {
			why = append(why, fmt.Sprintf("has %d replicas, want %d", s.Replicas, want))
		}
	case "StatefulSet":
		if s.UpdatedReplicas != want {
			short("updated", s.UpdatedReplicas, want)
		}
		if s.ReadyReplicas != want {
			short("ready", s.ReadyReplicas, want)
		}
		if s.CurrentRevision != "" && s.UpdateRevision != "" && s.CurrentRevision != s.UpdateRevision {
			why = append(why, fmt.Sprintf("at revision %s, updating to %s", s.CurrentRevision, s.UpdateRevision))
		}
	}
	return why
}
