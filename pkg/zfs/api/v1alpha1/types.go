package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---------------------------------------------------------------------------
// ZFSBlockDevice

// PowerPolicy configures disk spin-down and APM.
type PowerPolicy struct {
	// +kubebuilder:validation:Minimum=0
	// +optional
	SpindownMinutes *int32 `json:"spindownMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	// +optional
	APMLevel *int32 `json:"apmLevel,omitempty"`
}

// SMARTSchedule configures periodic SMART self-tests.
type SMARTSchedule struct {
	// +optional
	ShortCron string `json:"shortCron,omitempty"`
	// +optional
	LongCron string `json:"longCron,omitempty"`
	// +optional
	AvoidScrubOverlap bool `json:"avoidScrubOverlap,omitempty"`
}

// ZFSBlockDeviceSpec identifies one physical disk on a node.
type ZFSBlockDeviceSpec struct {
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`
	// ByIDPath is the stable /dev/disk/by-id path.
	// +kubebuilder:validation:Pattern=`^/dev/disk/by-id/.+`
	ByIDPath string `json:"byIdPath"`
	// +optional
	WWN string `json:"wwn,omitempty"`
	// +optional
	Serial string `json:"serial,omitempty"`
	// +optional
	PowerPolicy *PowerPolicy `json:"powerPolicy,omitempty"`
	// +optional
	SMARTSchedule *SMARTSchedule `json:"smartSchedule,omitempty"`
}

// BusType is the disk transport.
// +kubebuilder:validation:Enum=nvme;sas;sata;usb;unknown
type BusType string

// SMARTHealth is the overall SMART verdict.
// +kubebuilder:validation:Enum=PASSED;FAILED;UNKNOWN
type SMARTHealth string

// ZFSBlockDeviceStatus is observed hardware state.
type ZFSBlockDeviceStatus struct {
	// +optional
	BusType BusType `json:"busType,omitempty"`
	// +optional
	IsSMR bool `json:"isSmr,omitempty"`
	// +optional
	Model string `json:"model,omitempty"`
	// +optional
	Firmware string `json:"firmware,omitempty"`
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`
	// +optional
	TempC *int32 `json:"tempC,omitempty"`
	// +optional
	NVMeWearPct *int32 `json:"nvmeWearPct,omitempty"`
	// +optional
	TBWBytes *int64 `json:"tbwBytes,omitempty"`
	// +optional
	SMARTHealth SMARTHealth `json:"smartHealth,omitempty"`
	// +optional
	EnclosureSlot string `json:"enclosureSlot,omitempty"`
	// +optional
	LocateLEDOn bool `json:"locateLedOn,omitempty"`
	// PoolAssignment is the pool this disk belongs to, if any.
	// +optional
	PoolAssignment string `json:"poolAssignment,omitempty"`
	// +optional
	LastUpdated *metav1.Time `json:"lastUpdated,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=zbd
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Bus",type=string,JSONPath=`.status.busType`
// +kubebuilder:printcolumn:name="SMART",type=string,JSONPath=`.status.smartHealth`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.status.poolAssignment`

// ZFSBlockDevice is a physical disk on a node.
type ZFSBlockDevice struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSBlockDeviceSpec   `json:"spec"`
	Status ZFSBlockDeviceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSBlockDeviceList is a list of ZFSBlockDevice.
type ZFSBlockDeviceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSBlockDevice `json:"items"`
}

// ---------------------------------------------------------------------------
// ZFSPool

// VdevClass is the allocation class of a vdev.
// +kubebuilder:validation:Enum=data;log;cache;special;dedup;spare
type VdevClass string

// VdevLayout is the redundancy layout of a vdev.
// +kubebuilder:validation:Enum=mirror;raidz1;raidz2;raidz3;draid;stripe
type VdevLayout string

// Vdev is one top-level vdev.
type Vdev struct {
	// +kubebuilder:default=data
	Class VdevClass `json:"class"`
	// +kubebuilder:default=stripe
	Layout VdevLayout `json:"layout"`
	// Devices are /dev/disk/by-id paths or ZFSBlockDevice names.
	// +kubebuilder:validation:MinItems=1
	Devices []string `json:"devices"`
}

// FastDedup configures OpenZFS 2.3 fast dedup.
type FastDedup struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Quota is the dedup table quota (dedup_table_quota), e.g. "auto" or "10G".
	// +optional
	Quota string `json:"quota,omitempty"`
}

// ZFSPoolSpec is the desired pool.
type ZFSPoolSpec struct {
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_.:-]*$`
	PoolName string `json:"poolName"`
	// +kubebuilder:validation:Minimum=9
	// +kubebuilder:validation:Maximum=16
	// +optional
	Ashift *int32 `json:"ashift,omitempty"`
	// +optional
	Compatibility string `json:"compatibility,omitempty"`
	// +optional
	Autotrim *bool `json:"autotrim,omitempty"`
	// +optional
	Autoexpand *bool `json:"autoexpand,omitempty"`
	// +kubebuilder:validation:Enum=wait;continue;panic
	// +optional
	Failmode string `json:"failmode,omitempty"`
	// +optional
	FastDedup *FastDedup `json:"fastDedup,omitempty"`
	// +optional
	Vdevs []Vdev `json:"vdevs,omitempty"`
	// ScrubSchedule is a cron expression.
	// +optional
	ScrubSchedule string `json:"scrubSchedule,omitempty"`
	// TrimSchedule is a cron expression.
	// +optional
	TrimSchedule string `json:"trimSchedule,omitempty"`
}

// PoolHealth is the zpool health state.
// +kubebuilder:validation:Enum=ONLINE;DEGRADED;FAULTED;OFFLINE;UNAVAIL;REMOVED;SUSPENDED
type PoolHealth string

// ActiveScan describes a running scrub, resilver or similar.
type ActiveScan struct {
	// Type is scrub, resilver, errorscrub, trim, raidzExpand.
	Type string `json:"type"`
	// Pct is a decimal string percentage (CRDs discourage floats).
	// +optional
	Pct string `json:"pct,omitempty"`
	// +optional
	ETASeconds *int64 `json:"etaSeconds,omitempty"`
	// +optional
	RepairedBytes int64 `json:"repairedBytes,omitempty"`
}

// VdevStatus is per-vdev health and error counters.
type VdevStatus struct {
	Name string `json:"name"`
	// +optional
	Class string `json:"class,omitempty"`
	// +optional
	Type string `json:"type,omitempty"`
	// +optional
	State string `json:"state,omitempty"`
	// +optional
	Read int64 `json:"read,omitempty"`
	// +optional
	Write int64 `json:"write,omitempty"`
	// +optional
	Cksum int64 `json:"cksum,omitempty"`
}

// ZFSPoolStatus is observed pool state.
type ZFSPoolStatus struct {
	// +optional
	Health PoolHealth `json:"health,omitempty"`
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// +optional
	AllocBytes int64 `json:"allocBytes,omitempty"`
	// +optional
	FreeBytes int64 `json:"freeBytes,omitempty"`
	// +optional
	FragPct *int32 `json:"fragPct,omitempty"`
	// +optional
	CompressRatio string `json:"compressRatio,omitempty"`
	// +optional
	DedupRatio string `json:"dedupRatio,omitempty"`
	// +optional
	ActiveScan *ActiveScan `json:"activeScan,omitempty"`
	// +optional
	VdevStatuses []VdevStatus `json:"vdevStatuses,omitempty"`
	// +optional
	FeatureFlags []string `json:"featureFlags,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=zpool
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.poolName`
// +kubebuilder:printcolumn:name="Health",type=string,JSONPath=`.status.health`

// ZFSPool is a zpool on a node.
type ZFSPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSPoolSpec   `json:"spec"`
	Status ZFSPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSPoolList is a list of ZFSPool.
type ZFSPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSPool `json:"items"`
}

// ---------------------------------------------------------------------------
// ZFSDataset

// DatasetType is filesystem or volume.
// +kubebuilder:validation:Enum=filesystem;volume
type DatasetType string

// DatasetProperties are the managed ZFS properties. Values are passed to
// `zfs set` verbatim; unset fields are inherited.
type DatasetProperties struct {
	// +optional
	Compression string `json:"compression,omitempty"`
	// +optional
	Recordsize string `json:"recordsize,omitempty"`
	// +optional
	Volblocksize string `json:"volblocksize,omitempty"`
	// +kubebuilder:validation:Enum=on;off
	// +optional
	Atime string `json:"atime,omitempty"`
	// +kubebuilder:validation:Enum=standard;always;disabled
	// +optional
	Sync string `json:"sync,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3
	// +optional
	Copies *int32 `json:"copies,omitempty"`
	// +optional
	Dedup string `json:"dedup,omitempty"`
	// +kubebuilder:validation:Enum=disabled;standard;always
	// +optional
	Direct string `json:"direct,omitempty"`
	// +optional
	Quota string `json:"quota,omitempty"`
	// +optional
	Refquota string `json:"refquota,omitempty"`
	// +optional
	Reservation string `json:"reservation,omitempty"`
}

// KeyProvider is where an encryption key comes from. HashiCorp Vault is
// intentionally not supported.
// +kubebuilder:validation:Enum=tpm2;tang-clevis;kubernetes-secret;passphrase;raw-keyfile
type KeyProvider string

// KeyRef points at key material for providers that need it.
type KeyRef struct {
	// Secret name (kubernetes-secret, passphrase).
	// +optional
	SecretName string `json:"secretName,omitempty"`
	// +optional
	SecretNamespace string `json:"secretNamespace,omitempty"`
	// +optional
	SecretKey string `json:"secretKey,omitempty"`
	// Tang server URL (tang-clevis).
	// +optional
	TangURL string `json:"tangUrl,omitempty"`
	// TangThumbprint is the thumbprint of the Tang server's signing key
	// (`tang-show-keys` on the server, or `jose jwk thp`); required for
	// tang-clevis so sealing never trusts an advertisement on first use.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]{16,}$`
	// +optional
	TangThumbprint string `json:"tangThumbprint,omitempty"`
	// Host path of a key file (raw-keyfile).
	// +optional
	KeyFilePath string `json:"keyFilePath,omitempty"`
}

// Encryption configures native ZFS encryption.
type Encryption struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Enum=aes-256-gcm;aes-256-ccm;aes-192-gcm;aes-128-gcm
	// +optional
	Cipher string `json:"cipher,omitempty"`
	// +optional
	KeyProvider KeyProvider `json:"keyProvider,omitempty"`
	// +optional
	KeyRef *KeyRef `json:"keyRef,omitempty"`
}

// ZFSDatasetSpec is the desired dataset or zvol.
// +kubebuilder:validation:XValidation:rule="self.type != 'volume' || has(self.volSize)",message="volSize is required for volumes"
type ZFSDatasetSpec struct {
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`
	// PoolRef is the name of the ZFSPool.
	// +kubebuilder:validation:MinLength=1
	PoolRef string `json:"poolRef"`
	// Path is the full dataset name, e.g. tank/apps/db.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
	// +kubebuilder:default=filesystem
	// +optional
	Type DatasetType `json:"type,omitempty"`
	// +optional
	VolSize *resource.Quantity `json:"volSize,omitempty"`
	// +optional
	Properties *DatasetProperties `json:"properties,omitempty"`
	// +optional
	Encryption *Encryption `json:"encryption,omitempty"`
}

// ZFSDatasetStatus is observed dataset state.
type ZFSDatasetStatus struct {
	// +optional
	UsedBytes int64 `json:"usedBytes,omitempty"`
	// +optional
	ReferencedBytes int64 `json:"referencedBytes,omitempty"`
	// +optional
	UsedBySnapshotsBytes int64 `json:"usedBySnapshotsBytes,omitempty"`
	// +optional
	UsedByChildrenBytes int64 `json:"usedByChildrenBytes,omitempty"`
	// +optional
	CompressRatio string `json:"compressRatio,omitempty"`
	// +optional
	EncryptionRoot string `json:"encryptionRoot,omitempty"`
	// +kubebuilder:validation:Enum=available;unavailable;none
	// +optional
	KeyStatus string `json:"keyStatus,omitempty"`
	// InheritedProperties maps property name to the dataset it inherits from.
	// +optional
	InheritedProperties map[string]string `json:"inheritedProperties,omitempty"`
	// +optional
	CSIVolumeRef string `json:"csiVolumeRef,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=zds
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`

// ZFSDataset is a ZFS filesystem or volume.
type ZFSDataset struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSDatasetSpec   `json:"spec"`
	Status ZFSDatasetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSDatasetList is a list of ZFSDataset.
type ZFSDatasetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSDataset `json:"items"`
}

// ---------------------------------------------------------------------------
// ZFSSnapshotPolicy

// TargetSelector selects datasets on a node.
type TargetSelector struct {
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`
	// Glob patterns of dataset names.
	// +kubebuilder:validation:MinItems=1
	DatasetPatterns []string `json:"datasetPatterns"`
	// +optional
	ExcludePatterns []string `json:"excludePatterns,omitempty"`
}

// Retention is the number of snapshots kept per bucket.
type Retention struct {
	// +kubebuilder:validation:Minimum=0
	// +optional
	Frequent int32 `json:"frequent,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	Hourly int32 `json:"hourly,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	Daily int32 `json:"daily,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	Weekly int32 `json:"weekly,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	Monthly int32 `json:"monthly,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	Yearly int32 `json:"yearly,omitempty"`
}

// CSIQuiesce runs hooks around snapshots of CSI-backed datasets. For each
// dataset whose last path component is the volume handle of a CSI
// PersistentVolume, the hooks run (`sh -c`) in every running pod that
// mounts the bound claim, through the Kubernetes exec API.
type CSIQuiesce struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// PreHook runs before the snapshot (e.g. `fsfreeze`-free app flush).
	// +optional
	PreHook string `json:"preHook,omitempty"`
	// PostHook runs after the snapshot, also when the snapshot failed.
	// +optional
	PostHook string `json:"postHook,omitempty"`
	// Container to exec in; default the pod's first container.
	// +optional
	Container string `json:"container,omitempty"`
	// TimeoutSeconds bounds each hook (default 30).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=600
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}

// ZFSSnapshotPolicySpec is a declarative snapshot schedule and retention.
type ZFSSnapshotPolicySpec struct {
	TargetSelector TargetSelector `json:"targetSelector"`
	// +optional
	Recursive bool      `json:"recursive,omitempty"`
	Retention Retention `json:"retention"`
	// +optional
	CSIQuiesce *CSIQuiesce `json:"csiQuiesce,omitempty"`
	// UseBookmarks creates a bookmark next to every snapshot, so pruned
	// snapshots can still be incremental send sources.
	// +optional
	UseBookmarks bool `json:"useBookmarks,omitempty"`
	// FrequentPeriodMinutes is the period of the frequent bucket
	// (default 15).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=59
	// +optional
	FrequentPeriodMinutes int32 `json:"frequentPeriodMinutes,omitempty"`
	// Suspend stops creating and pruning snapshots.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ZFSSnapshotPolicyStatus is observed policy state.
type ZFSSnapshotPolicyStatus struct {
	// +optional
	LastRunTime *metav1.Time `json:"lastRunTime,omitempty"`
	// +optional
	SnapshotsCreated int64 `json:"snapshotsCreated,omitempty"`
	// +optional
	SnapshotsPruned int64 `json:"snapshotsPruned,omitempty"`
	// +optional
	NextRunTime *metav1.Time `json:"nextRunTime,omitempty"`
	// LastSnapshot is the newest snapshot name the policy created.
	// +optional
	LastSnapshot string `json:"lastSnapshot,omitempty"`
	// Datasets is how many datasets the selector matched on the last run.
	// +optional
	Datasets int32 `json:"datasets,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=zsp
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.targetSelector.nodeName`
// +kubebuilder:printcolumn:name="Last Run",type=date,JSONPath=`.status.lastRunTime`

// ZFSSnapshotPolicy schedules and prunes snapshots.
type ZFSSnapshotPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSSnapshotPolicySpec   `json:"spec"`
	Status ZFSSnapshotPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSSnapshotPolicyList is a list of ZFSSnapshotPolicy.
type ZFSSnapshotPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSSnapshotPolicy `json:"items"`
}

// ---------------------------------------------------------------------------
// ZFSReplicationPipeline

// ReplicationEndpoint is one side of a replication.
type ReplicationEndpoint struct {
	// Cluster is informational; only the local cluster is supported.
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// NodeName is the node running booty-zfs-agent (required for the
	// source; for the target it resolves the ssh host to the node's
	// InternalIP when ssh.host is empty).
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// +kubebuilder:validation:MinLength=1
	Dataset string `json:"dataset"`
	// SSH reaches the target (ignored on the source).
	// +optional
	SSH *SSHEndpoint `json:"ssh,omitempty"`
}

// SSHEndpoint is how the source agent reaches the receiving host.
type SSHEndpoint struct {
	// Host name or address; default the target node's InternalIP.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.:\[\]][A-Za-z0-9_.:\[\]-]*$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Host string `json:"host,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
	// User to log in as (default root); it needs `zfs receive` rights.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`
	// +kubebuilder:validation:MaxLength=64
	// +optional
	User string `json:"user,omitempty"`
	// SecretName is a Secret in the agent namespace with keys
	// `ssh-privatekey` and `known_hosts`. Host keys are pinned: the
	// connection fails unless known_hosts matches.
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
}

// Transport is the replication transport. The KubeStellar tunnel transport
// is intentionally not supported.
// +kubebuilder:validation:Enum=ssh
type Transport string

// ZFSReplicationPipelineSpec is a zfs send/recv pipeline.
// +kubebuilder:validation:XValidation:rule="has(self.source.nodeName) && size(self.source.nodeName) > 0",message="source.nodeName is required"
// +kubebuilder:validation:XValidation:rule="has(self.target.ssh)",message="target.ssh is required"
type ZFSReplicationPipelineSpec struct {
	Source ReplicationEndpoint `json:"source"`
	Target ReplicationEndpoint `json:"target"`
	// Schedule is a five-field cron expression (default every 15 minutes).
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// +kubebuilder:default=ssh
	// +optional
	Transport Transport `json:"transport,omitempty"`
	// RawEncrypted sends raw (-w).
	// +optional
	RawEncrypted bool `json:"rawEncrypted,omitempty"`
	// Resumable receives with -s.
	// +optional
	Resumable bool `json:"resumable,omitempty"`
	// Compressed sends with -c.
	// +optional
	Compressed bool `json:"compressed,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	BandwidthLimitMbps int32 `json:"bandwidthLimitMbps,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	RPOTargetSeconds int64 `json:"rpoTargetSeconds,omitempty"`
	// Suspend pauses replication (state Paused).
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// ZFSReplicationPipelineStatus is observed replication state.
type ZFSReplicationPipelineStatus struct {
	// +kubebuilder:validation:Enum=Idle;Running;Failed;Paused
	// +optional
	State string `json:"state,omitempty"`
	// +optional
	LastTransferBytes int64 `json:"lastTransferBytes,omitempty"`
	// +optional
	ThroughputMbps string `json:"throughputMbps,omitempty"`
	// +optional
	LagSeconds int64 `json:"lagSeconds,omitempty"`
	// +optional
	RPOBreached bool `json:"rpoBreached,omitempty"`
	// +optional
	ResumeTokenPresent bool `json:"resumeTokenPresent,omitempty"`
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
	// LastSnapshot is the newest snapshot present on both sides.
	// +optional
	LastSnapshot string `json:"lastSnapshot,omitempty"`
	// NextRunTime is when the schedule fires next.
	// +optional
	NextRunTime *metav1.Time `json:"nextRunTime,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=zrp
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source.dataset`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target.dataset`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Lag",type=integer,JSONPath=`.status.lagSeconds`
// +kubebuilder:printcolumn:name="RPO Breached",type=boolean,JSONPath=`.status.rpoBreached`

// ZFSReplicationPipeline replicates a dataset to another node.
type ZFSReplicationPipeline struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSReplicationPipelineSpec   `json:"spec"`
	Status ZFSReplicationPipelineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSReplicationPipelineList is a list of ZFSReplicationPipeline.
type ZFSReplicationPipelineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSReplicationPipeline `json:"items"`
}

// ---------------------------------------------------------------------------
// ZFSJob

// JobAction is an imperative operation.
// +kubebuilder:validation:Enum=pool.scrub;pool.trim;pool.replace;pool.raidzExpand;pool.checkpoint;pool.upgrade;pool.import;pool.export;disk.locateLed;disk.wipe;disk.burnIn;disk.smartTest;dataset.unlock;dataset.rotateKey;dataset.rollback;dataset.clone;dataset.fioBenchmark
type JobAction string

// JobPhase is the lifecycle phase of a ZFSJob.
// +kubebuilder:validation:Enum=Pending;Validating;Running;Succeeded;Failed;Cancelled
type JobPhase string

// Job phases.
const (
	JobPending    JobPhase = "Pending"
	JobValidating JobPhase = "Validating"
	JobRunning    JobPhase = "Running"
	JobSucceeded  JobPhase = "Succeeded"
	JobFailed     JobPhase = "Failed"
	JobCancelled  JobPhase = "Cancelled"
)

// TargetRef names the object a job acts on.
type TargetRef struct {
	// +kubebuilder:validation:Enum=ZFSPool;ZFSBlockDevice;ZFSDataset
	Kind string `json:"kind"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ZFSJobSpec is an imperative action. The spec is immutable once created.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ZFSJob spec is immutable"
type ZFSJobSpec struct {
	// +kubebuilder:validation:MinLength=1
	NodeName  string    `json:"nodeName"`
	Action    JobAction `json:"action"`
	TargetRef TargetRef `json:"targetRef"`
	// +optional
	Parameters map[string]string `json:"parameters,omitempty"`
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
	// Confirm must equal the target name for destructive actions.
	// +optional
	Confirm string `json:"confirm,omitempty"`
}

// ZFSJobStatus is the job's progress.
type ZFSJobStatus struct {
	// +optional
	Phase JobPhase `json:"phase,omitempty"`
	// +optional
	RenderedCLI string `json:"renderedCli,omitempty"`
	// ProgressPct is a decimal string percentage.
	// +optional
	ProgressPct string `json:"progressPct,omitempty"`
	// +optional
	ETASeconds *int64 `json:"etaSeconds,omitempty"`
	// +optional
	AuditActor string `json:"auditActor,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=zjob
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.spec.action`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetRef.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Progress",type=string,JSONPath=`.status.progressPct`

// ZFSJob is an auditable imperative ZFS or disk operation.
type ZFSJob struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ZFSJobSpec   `json:"spec"`
	Status ZFSJobStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ZFSJobList is a list of ZFSJob.
type ZFSJobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ZFSJob `json:"items"`
}
