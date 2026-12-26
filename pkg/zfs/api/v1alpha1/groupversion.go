// Package v1alpha1 contains the storage.bluefin.io/v1alpha1 API types for
// Booty's ZFS management: desired-state CRDs (ZFSBlockDevice, ZFSPool,
// ZFSDataset, ZFSSnapshotPolicy, ZFSReplicationPipeline) and the ephemeral
// ZFSJob action CRD. The contract follows the Bluefin homeserver ZFS
// dashboard spec (docs/zfs-dashboard-spec.md in projectbluefin/homeserver),
// minus the HashiCorp Vault key provider and the KubeStellar tunnel transport.
//
// +kubebuilder:object:generate=true
// +groupName=storage.bluefin.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

//go:generate go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 object paths=./...
//go:generate go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 crd paths=./... output:crd:artifacts:config=../../../platform/manifests/zfs/crds

// GroupVersion is the API group and version of these types.
var GroupVersion = schema.GroupVersion{Group: "storage.bluefin.io", Version: "v1alpha1"}

var (
	// SchemeBuilder registers the types with a runtime.Scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme adds the types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&ZFSBlockDevice{}, &ZFSBlockDeviceList{},
		&ZFSPool{}, &ZFSPoolList{},
		&ZFSDataset{}, &ZFSDatasetList{},
		&ZFSSnapshotPolicy{}, &ZFSSnapshotPolicyList{},
		&ZFSReplicationPipeline{}, &ZFSReplicationPipelineList{},
		&ZFSJob{}, &ZFSJobList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
