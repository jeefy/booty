package platform

import (
	"fmt"
	"strings"
)

// Pinned chart versions and images for the democratic-csi storage addon.
// Renovate tracks the charts through the argocd manager (argocd-apps/*.yaml)
// and the driver image through helm-values (storage/values-*.yaml).
const (
	DemocraticCSIChartVersion      = "0.15.1"
	DemocraticCSIImageTag          = "v1.9.5"
	SnapshotControllerChartVersion = "5.4.1"

	// StorageNamespace is where the democratic-csi releases run.
	StorageNamespace = "democratic-csi"
	// Storage classes and CSI driver names rendered by the storage addon.
	StorageClassDataset = "zfs-dataset"
	StorageClassZvol    = "zfs-zvol"
	CSIDriverDataset    = "org.democratic-csi.zfs-local-dataset"
	CSIDriverZvol       = "org.democratic-csi.zfs-local-zvol"
	// K0sKubeletDir and KubeadmKubeletDir are the kubelet root dirs of
	// the two distributions Booty provisions (see State.KubeletDir).
	K0sKubeletDir     = "/var/lib/k0s/kubelet"
	KubeadmKubeletDir = "/var/lib/kubelet"
	// DistributionK0s and DistributionKubeadm match --clusterDistribution.
	DistributionK0s     = "k0s"
	DistributionKubeadm = "kubeadm"
)

// storageFiles are every GitOps path the storage addon may own.
var storageFiles = []string{
	"argocd-apps/snapshot-controller.yaml",
	"snapshot-controller/values.yaml",
	"argocd-apps/democratic-csi-dataset.yaml",
	"storage/values-dataset.yaml",
	"argocd-apps/democratic-csi-zvol.yaml",
	"storage/values-zvol.yaml",
}

// renderStorageFiles renders the snapshot-controller (with VolumeSnapshot
// CRDs; neither k0s nor kubeadm ships them) and one democratic-csi Helm App
// per zfs-local driver, pointed at kubeletDir.
func renderStorageFiles(repoURL string, c StorageConfig, kubeletDir string) map[string][]byte {
	files := map[string][]byte{
		"argocd-apps/snapshot-controller.yaml": []byte(renderMultiSourceApp(
			"snapshot-controller", "kube-system",
			"https://piraeus.io/helm-charts", "snapshot-controller", SnapshotControllerChartVersion,
			repoURL, "snapshot-controller/values.yaml",
		)),
		"snapshot-controller/values.yaml": []byte(renderSnapshotControllerValues()),
		"argocd-apps/democratic-csi-dataset.yaml": []byte(renderDemocraticCSIApp(
			"democratic-csi-dataset", repoURL, "storage/values-dataset.yaml")),
		"storage/values-dataset.yaml": []byte(renderDemocraticCSIValues(c, false, kubeletDir)),
	}
	if c.Zvol {
		files["argocd-apps/democratic-csi-zvol.yaml"] = []byte(renderDemocraticCSIApp(
			"democratic-csi-zvol", repoURL, "storage/values-zvol.yaml"))
		files["storage/values-zvol.yaml"] = []byte(renderDemocraticCSIValues(c, true, kubeletDir))
	}
	return files
}

func renderSnapshotControllerValues() string {
	return `# Booty storage addon: snapshot-controller + VolumeSnapshot CRDs.
installCRDs: true
# Keep CRDs (and with them every VolumeSnapshot) if the addon is disabled.
keepCRDs: true
controller:
  replicaCount: 1
  # democratic-csi runs csi-snapshotter per node (--node-deployment=true),
  # and that sidecar acts only on VolumeSnapshotContents labelled with its
  # node, which the controller sets only with this flag. Merged with the
  # chart's default args.
  args:
    enableDistributedSnapshotting: true
webhook:
  enabled: false
`
}

func renderDemocraticCSIApp(name, repoURL, valuesPath string) string {
	app := renderMultiSourceApp(name, StorageNamespace,
		"https://democratic-csi.github.io/charts/", "democratic-csi", DemocraticCSIChartVersion,
		repoURL, valuesPath)
	// Argo CD 3.6 diffs an App with ServerSideApply=true by a server-side
	// apply dry run, and the API server rejects a changed reclaimPolicy of
	// the StorageClass in that dry run: the comparison fails, and Argo CD
	// never syncs the change (defect Z5, argoproj/argo-cd#29348; revisit
	// when a release has argoproj/argo-cd#30968). ServerSideDiff=false
	// makes Argo CD diff these two Apps client-side; they still apply
	// server-side. RenderAddonFiles inserts the cascade-delete finalizers
	// after the same namespace line, so both stay keys of metadata.
	app = strings.Replace(app, "\n  namespace: argocd\n",
		"\n  namespace: argocd\n  annotations:\n    argocd.argoproj.io/compare-options: ServerSideDiff=false\n", 1)
	// The VolumeSnapshotClass needs the snapshot-controller CRDs, which a
	// sibling App installs; skip dry-run until they exist. A sync applies
	// only what is out of sync, so the Force=true,Replace=true
	// StorageClass is recreated only when it changes, not on every sync.
	// Node pods need host access (hostPID-less, but privileged with host
	// mounts).
	app = strings.Replace(app, "      - CreateNamespace=true\n",
		"      - CreateNamespace=true\n      - SkipDryRunOnMissingResource=true\n      - ApplyOutOfSyncOnly=true\n", 1)
	return app + `    managedNamespaceMetadata:
      labels:
        pod-security.kubernetes.io/enforce: privileged
`
}

func renderDemocraticCSIValues(c StorageConfig, zvol bool, kubeletDir string) string {
	driver, class, csiName, sub, fsType := "zfs-local-dataset", StorageClassDataset, CSIDriverDataset, "datasets", "zfs"
	if zvol {
		driver, class, csiName, sub, fsType = "zfs-local-zvol", StorageClassZvol, CSIDriverZvol, "zvols", "ext4"
	}
	isDefault := (c.DefaultClass == StorageDefaultDataset && !zvol) || (c.DefaultClass == StorageDefaultZvol && zvol)
	reclaim := c.ReclaimPolicy
	if reclaim == "" {
		reclaim = StorageReclaimDelete
	}
	var zfsExtra string
	if zvol {
		zfsExtra = "    zvolEnableReservation: false\n"
	} else {
		zfsExtra = "    datasetEnableQuotas: true\n    datasetEnableReservation: false\n"
	}
	fsGroup := "File"
	if zvol {
		fsGroup = "ReadWriteOnceWithFSType"
	}
	return fmt.Sprintf(`# Booty storage addon: democratic-csi %[1]s on %[2]s=true nodes.
csiDriver:
  name: %[3]s
  attachRequired: false
  storageCapacity: true
  fsGroupPolicy: %[4]s

storageClasses:
  - name: %[5]s
    defaultClass: %[6]t
    # reclaimPolicy is immutable, like the class's provisioner, parameters
    # and volumeBindingMode, so the class carries Force=true,Replace=true:
    # Argo CD deletes and recreates the class on any change to the class,
    # a chart bump or a --default-class change included. Existing
    # PersistentVolumes keep their own reclaim policy.
    # The chart marks only the default class, and Argo CD's diff
    # does not see an annotation that disappears, so every class says
    # "true" or "false": a --default-class change is a changed value.
    annotations:
      argocd.argoproj.io/sync-options: Force=true,Replace=true
      storageclass.kubernetes.io/is-default-class: "%[6]t"
    reclaimPolicy: %[7]s
    volumeBindingMode: WaitForFirstConsumer
    allowVolumeExpansion: false
    parameters:
      fsType: %[8]s
    mountOptions: []
    secrets:
      provisioner-secret:
      controller-publish-secret:
      node-stage-secret:
      node-publish-secret:
      controller-expand-secret:

volumeSnapshotClasses:
  - name: %[5]s
    deletionPolicy: Delete
    secrets:
      snapshotter-secret:

controller:
  enabled: true
  strategy: node
  externalProvisioner:
    extraArgs:
      - --leader-election=false
      - --node-deployment=true
      - --node-deployment-immediate-binding=false
      - --feature-gates=Topology=true
      - --strict-topology=true
      - --enable-capacity=true
      - --capacity-ownerref-level=1
  externalAttacher:
    enabled: false
  externalResizer:
    enabled: false
  externalSnapshotter:
    enabled: true
    extraArgs:
      - --leader-election=false
      - --node-deployment=true

node:
  # kubelet root dir of this cluster distribution (k0s: /var/lib/k0s/kubelet).
  kubeletHostPath: %[14]s
  nodeSelector:
    %[2]s: "true"
  driver:
    image:
      registry: ghcr.io/democratic-csi/democratic-csi
      tag: %[9]s

driver:
  config:
    driver: %[1]s
    zfs:
      datasetParentName: %[10]s/%[11]s
      detachedSnapshotsDatasetParentName: %[12]s/%[11]s
%[13]s`, driver, ZFSNodeLabel, csiName, fsGroup, class, isDefault, reclaim, fsType,
		DemocraticCSIImageTag, c.ParentDataset, sub, c.EffectiveSnapshotParent(), zfsExtra, kubeletDir)
}
