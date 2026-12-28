package zfslab

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// SnapshotGroup is the API group of the CSI snapshot CRDs that the storage
// addon's snapshot-controller release installs (pkg/platform/storage_templates.go).
const SnapshotGroup = "snapshot.storage.k8s.io"

// PodDataDir is where PodYAML mounts the claim.
const PodDataDir = "/data"

// The builders below render the Kubernetes objects phase 4 pipes to
// `k0s kubectl apply -f -`. The module has no k8s.io/api, so they are YAML
// maps; manifests_test.go decodes them back strictly.

// NamespaceYAML is a Namespace.
func NamespaceYAML(name string) string {
	return manifest("v1", "Namespace", "", name, nil)
}

// PVCYAML is a 1Gi ReadWriteOnce claim. An empty class leaves
// storageClassName out, so the cluster's default StorageClass applies. A
// non-empty fromSnapshot restores the claim from that VolumeSnapshot.
func PVCYAML(ns, name, class, fromSnapshot string) string {
	spec := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": "1Gi"}},
	}
	if class != "" {
		spec["storageClassName"] = class
	}
	if fromSnapshot != "" {
		spec["dataSource"] = map[string]any{"apiGroup": SnapshotGroup, "kind": "VolumeSnapshot", "name": fromSnapshot}
	}
	return manifest("v1", "PersistentVolumeClaim", ns, name, spec)
}

// PodYAML is a pod that sleeps with claim mounted at PodDataDir. It is
// pinned to node by the kubernetes.io/hostname label, not spec.nodeName:
// a WaitForFirstConsumer claim binds only when the scheduler places the pod.
func PodYAML(ns, name, claim, node, image string) string {
	spec := map[string]any{
		"nodeSelector":                  map[string]any{"kubernetes.io/hostname": node},
		"restartPolicy":                 "Never",
		"terminationGracePeriodSeconds": 1,
		"containers": []any{map[string]any{
			"name":            "main",
			"image":           image,
			"imagePullPolicy": "IfNotPresent",
			"command":         []any{"sleep", "86400"},
			"volumeMounts":    []any{map[string]any{"name": "data", "mountPath": PodDataDir}},
		}},
		"volumes": []any{map[string]any{
			"name":                  "data",
			"persistentVolumeClaim": map[string]any{"claimName": claim},
		}},
	}
	return manifest("v1", "Pod", ns, name, spec)
}

// HostNetworkPodYAML is a pod in node's network namespace that sleeps. Phase
// 4 probes node1's own listeners from it that node1's firewall hides from the
// lab host, such as Booty's TFTP server on UDP 69.
func HostNetworkPodYAML(ns, name, node, image string) string {
	spec := map[string]any{
		"nodeSelector":                  map[string]any{"kubernetes.io/hostname": node},
		"hostNetwork":                   true,
		"restartPolicy":                 "Never",
		"terminationGracePeriodSeconds": 1,
		"containers": []any{map[string]any{
			"name":            "main",
			"image":           image,
			"imagePullPolicy": "IfNotPresent",
			"command":         []any{"sleep", "86400"},
		}},
	}
	return manifest("v1", "Pod", ns, name, spec)
}

// VolumeSnapshotYAML is a VolumeSnapshot of claim in class.
func VolumeSnapshotYAML(ns, name, class, claim string) string {
	spec := map[string]any{
		"volumeSnapshotClassName": class,
		"source":                  map[string]any{"persistentVolumeClaimName": claim},
	}
	return manifest(SnapshotGroup+"/v1", "VolumeSnapshot", ns, name, spec)
}

func manifest(apiVersion, kind, ns, name string, spec map[string]any) string {
	md := map[string]any{"name": name}
	if ns != "" {
		md["namespace"] = ns
	}
	obj := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md}
	if spec != nil {
		obj["spec"] = spec
	}
	out, err := yaml.Marshal(obj)
	if err != nil {
		// Maps of strings, ints and slices always marshal.
		panic(fmt.Sprintf("zfslab: marshal %s %s: %v", kind, name, err))
	}
	return string(out)
}
