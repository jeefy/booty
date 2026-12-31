package agent

import (
	"context"
	"fmt"
	"net/url"
)

// Cluster is the core-API access CSI quiesce hooks and replication need.
type Cluster interface {
	// CSIVolumes lists bound CSI PersistentVolumes.
	CSIVolumes(ctx context.Context) ([]CSIVolume, error)
	// ClaimPods lists running pods in namespace mounting claim.
	ClaimPods(ctx context.Context, namespace, claim string) ([]PodRef, error)
	// Exec runs argv in a pod's container and waits for it.
	Exec(ctx context.Context, namespace, pod, container string, argv []string) error
	// NodeAddress returns a node's InternalIP.
	NodeAddress(ctx context.Context, node string) (string, error)
}

// CSIVolume is a bound CSI PersistentVolume.
type CSIVolume struct {
	Name, Driver, Handle string
	ClaimNS, ClaimName   string
}

// PodRef is a running pod and its first container.
type PodRef struct {
	Namespace, Name, Node, FirstContainer string
	// Quiesce: the pod opted in to quiesce hooks (AnnotationQuiesce).
	Quiesce bool
}

// AnnotationQuiesce must be "true" on a pod before a ZFSSnapshotPolicy's
// csiQuiesce hooks are exec'd in it: a policy author picks datasets, not
// workloads, so the workload owner has to consent.
const AnnotationQuiesce = "storage.bluefin.io/quiesce"

// CSIVolumes implements Cluster.
func (k KubeClient) CSIVolumes(ctx context.Context) ([]CSIVolume, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				CSI *struct {
					Driver       string `json:"driver"`
					VolumeHandle string `json:"volumeHandle"`
				} `json:"csi"`
				ClaimRef *struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"claimRef"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := k.C.ListResources(ctx, "/api/v1/persistentvolumes", &list); err != nil {
		return nil, err
	}
	var out []CSIVolume
	for _, pv := range list.Items {
		if pv.Spec.CSI == nil || pv.Spec.ClaimRef == nil {
			continue
		}
		out = append(out, CSIVolume{Name: pv.Metadata.Name, Driver: pv.Spec.CSI.Driver, Handle: pv.Spec.CSI.VolumeHandle, ClaimNS: pv.Spec.ClaimRef.Namespace, ClaimName: pv.Spec.ClaimRef.Name})
	}
	return out, nil
}

// ClaimPods implements Cluster.
func (k KubeClient) ClaimPods(ctx context.Context, namespace, claim string) ([]PodRef, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				NodeName   string `json:"nodeName"`
				Containers []struct {
					Name string `json:"name"`
				} `json:"containers"`
				Volumes []struct {
					PVC *struct {
						ClaimName string `json:"claimName"`
					} `json:"persistentVolumeClaim"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"items"`
	}
	p := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods?fieldSelector=" + url.QueryEscape("status.phase=Running")
	if err := k.C.ListResources(ctx, p, &list); err != nil {
		return nil, err
	}
	var out []PodRef
	for _, pod := range list.Items {
		for _, v := range pod.Spec.Volumes {
			if v.PVC != nil && v.PVC.ClaimName == claim && len(pod.Spec.Containers) > 0 {
				out = append(out, PodRef{Namespace: namespace, Name: pod.Metadata.Name, Node: pod.Spec.NodeName, FirstContainer: pod.Spec.Containers[0].Name,
					Quiesce: pod.Metadata.Annotations[AnnotationQuiesce] == "true"})
				break
			}
		}
	}
	return out, nil
}

// Exec implements Cluster.
func (k KubeClient) Exec(ctx context.Context, namespace, pod, container string, argv []string) error {
	_, err := k.C.Exec(ctx, namespace, pod, container, argv)
	return err
}

// NodeAddress implements Cluster.
func (k KubeClient) NodeAddress(ctx context.Context, node string) (string, error) {
	var n struct {
		Status struct {
			Addresses []struct {
				Type    string `json:"type"`
				Address string `json:"address"`
			} `json:"addresses"`
		} `json:"status"`
	}
	if err := k.C.GetResource(ctx, "/api/v1/nodes/"+url.PathEscape(node), &n); err != nil {
		return "", err
	}
	for _, a := range n.Status.Addresses {
		if a.Type == "InternalIP" {
			return a.Address, nil
		}
	}
	return "", fmt.Errorf("node %s has no InternalIP", node)
}

var _ Cluster = KubeClient{}
