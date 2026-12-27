package infra

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// inClusterKinds is what UpgradeInPlace lists to find the in-cluster
// workloads on the Booty image's repository: the kinds that can run it,
// and the Nodes, which tell which shut-off lab nodes a DaemonSet selects.
const inClusterKinds = "nodes,daemonsets,deployments,statefulsets,cronjobs"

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

// rolloutPodSpec is the part of a pod template inClusterRollout reads.
type rolloutPodSpec struct {
	NodeSelector   map[string]string  `json:"nodeSelector"`
	InitContainers []rolloutContainer `json:"initContainers"`
	Containers     []rolloutContainer `json:"containers"`
}

type rolloutContainer struct {
	Image string `json:"image"`
}

type rolloutTemplate struct {
	Spec rolloutPodSpec `json:"spec"`
}

// rolloutObject is one item of the List: a Node, DaemonSet, Deployment,
// StatefulSet or CronJob, with only the fields inClusterRollout reads.
type rolloutObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Namespace  string            `json:"namespace"`
		Name       string            `json:"name"`
		Generation int64             `json:"generation"`
		Labels     map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Replicas    *int64          `json:"replicas"`
		Template    rolloutTemplate `json:"template"`
		JobTemplate struct {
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
	} `json:"status"`
}

// inClusterRollout reads list, the JSON of `kubectl get
// nodes,daemonsets,deployments,statefulsets,cronjobs -A -o json` (a v1
// List; its Nodes are optional), and returns, as "<kind>
// <namespace>/<name>" sorted, the workloads with a container or init
// container on image's repository, and why each of them that lags has not
// finished moving onto image, sorted. Workloads off the repository do not
// count, so a cluster without any has nothing that lags.
//
// A workload lags while one of its images on the repository is not image
// exactly, or while it has not rolled out:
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
// shuts node2 off for good but leaves its Node behind until phase 7, and a
// DaemonSet pod on it can neither be replaced nor become available. Each
// gone node whose Node the list holds and whose labels match a DaemonSet's
// nodeSelector (its only node constraint in the lab) lowers by one the
// updated and available pods the DaemonSet needs.
func inClusterRollout(list []byte, image string, gone []string) (workloads, lagging []string, err error) {
	if strings.TrimSpace(image) == "" {
		return nil, nil, errors.New("no Booty image to look for")
	}
	repo := imageRepository(image)
	var l struct {
		Items []rolloutObject `json:"items"`
	}
	if err := json.Unmarshal(list, &l); err != nil {
		return nil, nil, fmt.Errorf("decode the workload list: %w (output: %.200s)", err, list)
	}
	var down []rolloutObject // Nodes of shut-off lab nodes
	for _, o := range l.Items {
		if o.Kind == "Node" && slices.Contains(gone, o.Metadata.Name) {
			down = append(down, o)
		}
	}
	for _, o := range l.Items {
		var spec rolloutPodSpec
		switch o.Kind {
		case "Node":
			continue
		case "CronJob":
			spec = o.Spec.JobTemplate.Spec.Template.Spec
		case "DaemonSet", "Deployment", "StatefulSet":
			spec = o.Spec.Template.Spec
		default:
			return nil, nil, fmt.Errorf("unexpected %s %s/%s in the workload list", o.Kind, o.Metadata.Namespace, o.Metadata.Name)
		}
		uses := false
		var stale []string // images on the repository other than image
		for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
			if !onRepository(c.Image, repo) {
				continue
			}
			uses = true
			if c.Image != image && !slices.Contains(stale, c.Image) {
				stale = append(stale, c.Image)
			}
		}
		if !uses {
			continue
		}
		id := strings.ToLower(o.Kind) + " " + o.Metadata.Namespace + "/" + o.Metadata.Name
		var off []string // shut-off nodes the DaemonSet selects
		if o.Kind == "DaemonSet" {
			for _, n := range down {
				if selects(spec.NodeSelector, n.Metadata.Labels) {
					off = append(off, n.Metadata.Name)
				}
			}
			sort.Strings(off)
		}
		if len(off) > 0 {
			workloads = append(workloads, id+" (not on shut-off "+strings.Join(off, ", ")+")")
		} else {
			workloads = append(workloads, id)
		}
		var why []string
		if len(stale) > 0 {
			sort.Strings(stale)
			why = []string{"runs " + strings.Join(stale, " and ") + ", want " + image}
		} else if o.Kind != "CronJob" {
			why = rolloutLag(o, int64(len(off)))
		}
		if len(why) == 0 {
			continue
		}
		reason := id + " " + strings.Join(why, ", ")
		if len(off) > 0 {
			verb := "is"
			if len(off) > 1 {
				verb = "are"
			}
			reason += " (" + strings.Join(off, ", ") + " " + verb + " shut off)"
		}
		lagging = append(lagging, reason)
	}
	sort.Strings(workloads)
	sort.Strings(lagging)
	return workloads, lagging, nil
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
// template already runs the wanted image, has not rolled out. off is the
// number of shut-off nodes a DaemonSet selects; DaemonSet counters never
// exceed desiredNumberScheduled.
func rolloutLag(o rolloutObject, off int64) []string {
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
		need := s.DesiredNumberScheduled - off
		if s.UpdatedNumberScheduled < need || s.UpdatedNumberScheduled > s.DesiredNumberScheduled {
			short("updated", s.UpdatedNumberScheduled, s.DesiredNumberScheduled)
		}
		if s.NumberAvailable < need || s.NumberAvailable > s.DesiredNumberScheduled {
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
