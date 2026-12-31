package zfslab

import (
	"bufio"
	"errors"
	"fmt"
	"path"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jeefy/booty/pkg/platform"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// The storage addon settings phase 4 enables, as the checklist gives them.
const (
	StorageParent         = "tank/k8s"
	StorageSnapshotParent = "tank/k8s-snapshots"
)

// DefaultClassAnnotation marks a cluster default StorageClass.
const DefaultClassAnnotation = "storageclass.kubernetes.io/is-default-class"

// StorageClass is the part of a storage.k8s.io/v1 StorageClass phase 4 checks.
type StorageClass struct {
	metav1.ObjectMeta `json:"metadata"`
	Provisioner       string `json:"provisioner"`
	ReclaimPolicy     string `json:"reclaimPolicy"`
	VolumeBindingMode string `json:"volumeBindingMode"`
}

// IsDefault reports whether the class is a cluster default: its
// default-class annotation is "true" (Booty's zfs classes carry "true" or
// "false").
func (s StorageClass) IsDefault() bool { return s.Annotations[DefaultClassAnnotation] == "true" }

// VolumeSnapshotClass is the part of a snapshot.storage.k8s.io/v1
// VolumeSnapshotClass phase 4 checks.
type VolumeSnapshotClass struct {
	metav1.ObjectMeta `json:"metadata"`
	Driver            string `json:"driver"`
	DeletionPolicy    string `json:"deletionPolicy"`
}

// PVC is the part of a PersistentVolumeClaim phase 4 reads.
type PVC struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		StorageClassName string `json:"storageClassName"`
		VolumeName       string `json:"volumeName"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

// PV is the part of a PersistentVolume phase 4 reads.
type PV struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		CSI *struct {
			Driver       string `json:"driver"`
			VolumeHandle string `json:"volumeHandle"`
		} `json:"csi"`
		// HostPath and Local are where local-path-provisioner records
		// the node directory of its volumes. Booty's local-path class
		// makes "local" volumes; volumes that earlier builds made are
		// "hostPath" ones.
		HostPath *struct {
			Path string `json:"path"`
		} `json:"hostPath"`
		Local *struct {
			Path string `json:"path"`
		} `json:"local"`
		ClaimRef *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"claimRef"`
		PersistentVolumeReclaimPolicy string `json:"persistentVolumeReclaimPolicy"`
		StorageClassName              string `json:"storageClassName"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

// PVList is `kubectl get pv -o json`.
type PVList struct {
	Items []PV `json:"items"`
}

// Dataset is the ZFS dataset or zvol democratic-csi made for the volume:
// <parent>/datasets/<handle> or <parent>/zvols/<handle>
// (pkg/platform/storage_templates.go datasetParentName).
func (p PV) Dataset(parent string) (string, error) {
	if p.Spec.CSI == nil {
		return "", fmt.Errorf("PV %s is not a CSI volume", p.Name)
	}
	var sub string
	switch p.Spec.CSI.Driver {
	case platform.CSIDriverDataset:
		sub = "datasets"
	case platform.CSIDriverZvol:
		sub = "zvols"
	default:
		return "", fmt.Errorf("PV %s has CSI driver %q, not a democratic-csi zfs-local driver", p.Name, p.Spec.CSI.Driver)
	}
	h := path.Base(strings.Trim(p.Spec.CSI.VolumeHandle, "/"))
	if h == "" || h == "." || h == "/" {
		return "", fmt.Errorf("PV %s has volume handle %q", p.Name, p.Spec.CSI.VolumeHandle)
	}
	return parent + "/" + sub + "/" + h, nil
}

// LocalPath is the node directory of a local-path-provisioner volume:
// spec.hostPath.path, or spec.local.path for the "local" volume type.
func (p PV) LocalPath() (string, error) {
	switch {
	case p.Spec.HostPath != nil && p.Spec.HostPath.Path != "":
		return p.Spec.HostPath.Path, nil
	case p.Spec.Local != nil && p.Spec.Local.Path != "":
		return p.Spec.Local.Path, nil
	}
	return "", fmt.Errorf("PV %s has neither spec.hostPath.path nor spec.local.path", p.Name)
}

// PVsOfNamespace returns the PVs whose claim is, or was, in namespace ns.
func PVsOfNamespace(items []PV, ns string) []PV {
	var out []PV
	for _, p := range items {
		if p.Spec.ClaimRef != nil && p.Spec.ClaimRef.Namespace == ns {
			out = append(out, p)
		}
	}
	return out
}

// VolumeSnapshot is the part of a snapshot.storage.k8s.io/v1 VolumeSnapshot
// phase 4 reads.
type VolumeSnapshot struct {
	metav1.ObjectMeta `json:"metadata"`
	Status            *struct {
		ReadyToUse                     *bool  `json:"readyToUse"`
		BoundVolumeSnapshotContentName string `json:"boundVolumeSnapshotContentName"`
		Error                          *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"status"`
}

// Ready returns nil once the snapshot is ready to use, and otherwise says
// what the snapshot controller reported.
func (s VolumeSnapshot) Ready() error {
	st := s.Status
	switch {
	case st == nil:
		return errors.New("no status yet")
	case st.ReadyToUse != nil && *st.ReadyToUse:
		return nil
	case st.Error != nil:
		return fmt.Errorf("not ready: %s", st.Error.Message)
	}
	return fmt.Errorf("not ready (content %q)", st.BoundVolumeSnapshotContentName)
}

// ParseZFSList parses `zfs list -H -o name,type` output into name -> type.
func ParseZFSList(out string) (map[string]string, error) {
	m := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		name, typ, ok := strings.Cut(line, "\t")
		if !ok || name == "" || typ == "" || strings.Contains(typ, "\t") {
			return nil, fmt.Errorf("zfs list line %q: want name<TAB>type", line)
		}
		m[name] = typ
	}
	return m, sc.Err()
}

// Below returns, in order, the names strictly below any of parents:
// descendants and snapshots, not the parents themselves.
func Below(names []string, parents ...string) []string {
	var out []string
	for _, n := range names {
		for _, p := range parents {
			if strings.HasPrefix(n, p+"/") || strings.HasPrefix(n, p+"@") {
				out = append(out, n)
				break
			}
		}
	}
	return out
}

// CSISnapshots returns the names in a `zfs list -H -o name -t all -r`
// listing that hold a CSI snapshot of dataset ds: snapshots of ds itself,
// or detached copies below detachedParent.
func CSISnapshots(names []string, ds, detachedParent string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, ds+"@") || strings.HasPrefix(n, detachedParent+"/") {
			out = append(out, n)
		}
	}
	return out
}

// DatasetByPath finds the ZFSDataset of path on node; adopted objects have
// hashed names (pkg/zfs/agent/names.go), so the path is the key.
func DatasetByPath(items []zfsv1.ZFSDataset, node, path string) (zfsv1.ZFSDataset, bool) {
	for _, d := range items {
		if d.Spec.NodeName == node && d.Spec.Path == path {
			return d, true
		}
	}
	return zfsv1.ZFSDataset{}, false
}
