package zfslab

import (
	"slices"
	"strings"
	"testing"
)

type testMeta struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type testPVC struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   testMeta `json:"metadata"`
	Spec       struct {
		AccessModes []string `json:"accessModes"`
		Resources   struct {
			Requests map[string]string `json:"requests"`
		} `json:"resources"`
		StorageClassName *string `json:"storageClassName"`
		DataSource       *struct {
			APIGroup string `json:"apiGroup"`
			Kind     string `json:"kind"`
			Name     string `json:"name"`
		} `json:"dataSource"`
	} `json:"spec"`
}

func TestNamespaceYAML(t *testing.T) {
	var ns struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   testMeta `json:"metadata"`
	}
	if err := DecodeStrict([]byte(NamespaceYAML("lab-csi")), &ns); err != nil {
		t.Fatal(err)
	}
	if ns.APIVersion != "v1" || ns.Kind != "Namespace" || ns.Metadata.Name != "lab-csi" || ns.Metadata.Namespace != "" {
		t.Errorf("NamespaceYAML = %+v", ns)
	}
}

func TestPVCYAML(t *testing.T) {
	var plain testPVC
	if err := DecodeStrict([]byte(PVCYAML("lab-csi", "p4-data", "", "")), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Kind != "PersistentVolumeClaim" || plain.Metadata != (testMeta{"p4-data", "lab-csi"}) {
		t.Errorf("metadata = %s %+v", plain.Kind, plain.Metadata)
	}
	if !slices.Equal(plain.Spec.AccessModes, []string{"ReadWriteOnce"}) || plain.Spec.Resources.Requests["storage"] != "1Gi" {
		t.Errorf("spec = %+v", plain.Spec)
	}
	if plain.Spec.StorageClassName != nil || plain.Spec.DataSource != nil {
		t.Errorf("empty class and snapshot rendered storageClassName %v dataSource %v", plain.Spec.StorageClassName, plain.Spec.DataSource)
	}

	var restore testPVC
	if err := DecodeStrict([]byte(PVCYAML("lab-csi", "p4-restore", "zfs-dataset", "p4-snap")), &restore); err != nil {
		t.Fatal(err)
	}
	if restore.Spec.StorageClassName == nil || *restore.Spec.StorageClassName != "zfs-dataset" {
		t.Errorf("storageClassName = %v", restore.Spec.StorageClassName)
	}
	ds := restore.Spec.DataSource
	if ds == nil || ds.APIGroup != SnapshotGroup || ds.Kind != "VolumeSnapshot" || ds.Name != "p4-snap" {
		t.Errorf("dataSource = %+v", ds)
	}
}

func TestPodYAML(t *testing.T) {
	var pod struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   testMeta `json:"metadata"`
		Spec       struct {
			NodeSelector                  map[string]string `json:"nodeSelector"`
			NodeName                      string            `json:"nodeName"`
			RestartPolicy                 string            `json:"restartPolicy"`
			TerminationGracePeriodSeconds int               `json:"terminationGracePeriodSeconds"`
			Containers                    []struct {
				Name            string   `json:"name"`
				Image           string   `json:"image"`
				ImagePullPolicy string   `json:"imagePullPolicy"`
				Command         []string `json:"command"`
				VolumeMounts    []struct {
					Name      string `json:"name"`
					MountPath string `json:"mountPath"`
				} `json:"volumeMounts"`
			} `json:"containers"`
			Volumes []struct {
				Name                  string `json:"name"`
				PersistentVolumeClaim struct {
					ClaimName string `json:"claimName"`
				} `json:"persistentVolumeClaim"`
			} `json:"volumes"`
		} `json:"spec"`
	}
	if err := DecodeStrict([]byte(PodYAML("lab-csi", "p4-data", "p4-claim", "node1", "ghcr.io/x/y:v1")), &pod); err != nil {
		t.Fatal(err)
	}
	s := pod.Spec
	if pod.Kind != "Pod" || pod.Metadata != (testMeta{"p4-data", "lab-csi"}) || s.NodeName != "" || s.NodeSelector["kubernetes.io/hostname"] != "node1" {
		t.Errorf("pod = %s %+v nodeName %q nodeSelector %v", pod.Kind, pod.Metadata, s.NodeName, s.NodeSelector)
	}
	if len(s.Containers) != 1 || len(s.Volumes) != 1 {
		t.Fatalf("containers %d volumes %d, want 1 and 1", len(s.Containers), len(s.Volumes))
	}
	ctr := s.Containers[0]
	if ctr.Image != "ghcr.io/x/y:v1" || ctr.ImagePullPolicy != "IfNotPresent" || !slices.Equal(ctr.Command, []string{"sleep", "86400"}) {
		t.Errorf("container = %+v", ctr)
	}
	if len(ctr.VolumeMounts) != 1 || ctr.VolumeMounts[0].MountPath != PodDataDir || ctr.VolumeMounts[0].Name != s.Volumes[0].Name {
		t.Errorf("volumeMounts = %+v, volumes = %+v", ctr.VolumeMounts, s.Volumes)
	}
	if s.Volumes[0].PersistentVolumeClaim.ClaimName != "p4-claim" {
		t.Errorf("claimName = %q", s.Volumes[0].PersistentVolumeClaim.ClaimName)
	}
}

func TestHostNetworkPodYAML(t *testing.T) {
	var pod struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   testMeta `json:"metadata"`
		Spec       struct {
			NodeSelector                  map[string]string `json:"nodeSelector"`
			HostNetwork                   bool              `json:"hostNetwork"`
			RestartPolicy                 string            `json:"restartPolicy"`
			TerminationGracePeriodSeconds int               `json:"terminationGracePeriodSeconds"`
			Containers                    []struct {
				Name            string   `json:"name"`
				Image           string   `json:"image"`
				ImagePullPolicy string   `json:"imagePullPolicy"`
				Command         []string `json:"command"`
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := DecodeStrict([]byte(HostNetworkPodYAML("lab-csi", "p4-tftp", "node1", "busybox:1.37")), &pod); err != nil {
		t.Fatal(err)
	}
	s := pod.Spec
	if pod.APIVersion != "v1" || pod.Kind != "Pod" || pod.Metadata != (testMeta{"p4-tftp", "lab-csi"}) || s.NodeSelector["kubernetes.io/hostname"] != "node1" {
		t.Errorf("pod = %s %s %+v nodeSelector %v", pod.APIVersion, pod.Kind, pod.Metadata, s.NodeSelector)
	}
	if !s.HostNetwork || s.RestartPolicy != "Never" || s.TerminationGracePeriodSeconds != 1 {
		t.Errorf("hostNetwork %v restartPolicy %q grace %d, want true, Never, 1", s.HostNetwork, s.RestartPolicy, s.TerminationGracePeriodSeconds)
	}
	if len(s.Containers) != 1 {
		t.Fatalf("containers = %+v", s.Containers)
	}
	if ctr := s.Containers[0]; ctr.Image != "busybox:1.37" || ctr.ImagePullPolicy != "IfNotPresent" || !slices.Equal(ctr.Command, []string{"sleep", "86400"}) {
		t.Errorf("container = %+v", ctr)
	}
}

func TestVolumeSnapshotYAML(t *testing.T) {
	out := VolumeSnapshotYAML("lab-csi", "p4-snap", "zfs-dataset", "p4-data")
	var vs struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Metadata   testMeta `json:"metadata"`
		Spec       struct {
			VolumeSnapshotClassName string `json:"volumeSnapshotClassName"`
			Source                  struct {
				PersistentVolumeClaimName string `json:"persistentVolumeClaimName"`
			} `json:"source"`
		} `json:"spec"`
	}
	if err := DecodeStrict([]byte(out), &vs); err != nil {
		t.Fatal(err)
	}
	if vs.APIVersion != "snapshot.storage.k8s.io/v1" || vs.Kind != "VolumeSnapshot" || vs.Metadata != (testMeta{"p4-snap", "lab-csi"}) {
		t.Errorf("header = %s %s %+v", vs.APIVersion, vs.Kind, vs.Metadata)
	}
	if vs.Spec.VolumeSnapshotClassName != "zfs-dataset" || vs.Spec.Source.PersistentVolumeClaimName != "p4-data" {
		t.Errorf("spec = %+v", vs.Spec)
	}
	if strings.Contains(out, "---") {
		t.Errorf("manifest has a document separator:\n%s", out)
	}
}
