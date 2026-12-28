package zfslab

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentDaemonSet is the part of the booty-zfs-agent DaemonSet the ZFS
// phases read with `kubectl -n booty-zfs get daemonset booty-zfs-agent -o json`.
type AgentDaemonSet struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Desired            int32 `json:"desiredNumberScheduled"`
		Updated            int32 `json:"updatedNumberScheduled"`
		Available          int32 `json:"numberAvailable"`
		Ready              int32 `json:"numberReady"`
	} `json:"status"`
}

// AgentImage is the image of the DaemonSet's agent container, or "".
func (d AgentDaemonSet) AgentImage() string {
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == "agent" {
			return c.Image
		}
	}
	return ""
}

// RolledOut returns nil when the agent container runs image and the
// rollout is done the way `kubectl rollout status` decides: the controller
// has seen the current generation, and every scheduled pod is updated and
// available.
func (d AgentDaemonSet) RolledOut(image string) error {
	if got := d.AgentImage(); got != image {
		return fmt.Errorf("daemonset %s runs %q, want %q", d.Name, got, image)
	}
	s := d.Status
	switch {
	case s.ObservedGeneration < d.Generation:
		return fmt.Errorf("daemonset %s: generation %d not yet observed (at %d)", d.Name, d.Generation, s.ObservedGeneration)
	case s.Updated < s.Desired:
		return fmt.Errorf("daemonset %s: %d of %d pods updated", d.Name, s.Updated, s.Desired)
	case s.Available < s.Desired:
		return fmt.Errorf("daemonset %s: %d of %d pods available", d.Name, s.Available, s.Desired)
	}
	return nil
}
