package zfslab

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func decodeJSON[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestStorageClass(t *testing.T) {
	sc := decodeJSON[StorageClass](t, `{"metadata":{"name":"zfs-dataset","annotations":{"storageclass.kubernetes.io/is-default-class":"true"}},
		"provisioner":"org.democratic-csi.zfs-local-dataset","reclaimPolicy":"Delete","volumeBindingMode":"WaitForFirstConsumer"}`)
	if !sc.IsDefault() || sc.Name != "zfs-dataset" || sc.Provisioner != platform.CSIDriverDataset ||
		sc.ReclaimPolicy != "Delete" || sc.VolumeBindingMode != "WaitForFirstConsumer" {
		t.Errorf("StorageClass = %+v", sc)
	}
	if decodeJSON[StorageClass](t, `{"metadata":{"name":"zfs-zvol","annotations":{"storageclass.kubernetes.io/is-default-class":"false"}}}`).IsDefault() {
		t.Error(`"false" counted as default`)
	}
	vsc := decodeJSON[VolumeSnapshotClass](t, `{"metadata":{"name":"zfs-zvol"},"driver":"org.democratic-csi.zfs-local-zvol","deletionPolicy":"Delete"}`)
	if vsc.Driver != platform.CSIDriverZvol || vsc.DeletionPolicy != "Delete" {
		t.Errorf("VolumeSnapshotClass = %+v", vsc)
	}
}

func TestPVDataset(t *testing.T) {
	list := decodeJSON[PVList](t, `{"items":[
		{"metadata":{"name":"pvc-1"},"spec":{"csi":{"driver":"org.democratic-csi.zfs-local-dataset","volumeHandle":"pvc-1"},
			"claimRef":{"namespace":"lab-csi","name":"p4-data"},"persistentVolumeReclaimPolicy":"Retain","storageClassName":"zfs-dataset"},"status":{"phase":"Released"}},
		{"metadata":{"name":"pvc-2"},"spec":{"csi":{"driver":"org.democratic-csi.zfs-local-zvol","volumeHandle":"pvc-2"},
			"claimRef":{"namespace":"lab-csi","name":"p4-zvol"}},"status":{"phase":"Bound"}},
		{"metadata":{"name":"pvc-3"},"spec":{"csi":{"driver":"rancher.io/local-path","volumeHandle":"x"},"claimRef":{"namespace":"other","name":"c"}}},
		{"metadata":{"name":"static"},"spec":{}}]}`)
	if len(list.Items) != 4 {
		t.Fatalf("decoded %d PVs", len(list.Items))
	}
	if ds, err := list.Items[0].Dataset(StorageParent); err != nil || ds != "tank/k8s/datasets/pvc-1" {
		t.Errorf("dataset PV -> %q, %v", ds, err)
	}
	if ds, err := list.Items[1].Dataset(StorageParent); err != nil || ds != "tank/k8s/zvols/pvc-2" {
		t.Errorf("zvol PV -> %q, %v", ds, err)
	}
	if _, err := list.Items[2].Dataset(StorageParent); err == nil || !strings.Contains(err.Error(), "rancher.io/local-path") {
		t.Errorf("local-path PV: %v", err)
	}
	if _, err := list.Items[3].Dataset(StorageParent); err == nil {
		t.Error("non-CSI PV mapped to a dataset")
	}
	var got []string
	for _, p := range PVsOfNamespace(list.Items, "lab-csi") {
		got = append(got, p.Name)
	}
	if !slices.Equal(got, []string{"pvc-1", "pvc-2"}) {
		t.Errorf("PVsOfNamespace = %v", got)
	}
	r := list.Items[0]
	if r.Spec.PersistentVolumeReclaimPolicy != "Retain" || r.Status.Phase != "Released" || r.Spec.ClaimRef.Name != "p4-data" {
		t.Errorf("PV fields = %+v", r)
	}
}

func TestPVC(t *testing.T) {
	pvc := decodeJSON[PVC](t, `{"metadata":{"name":"p4-data","namespace":"lab-csi"},"spec":{"storageClassName":"zfs-dataset","volumeName":"pvc-1"},"status":{"phase":"Bound"}}`)
	if pvc.Name != "p4-data" || pvc.Spec.StorageClassName != "zfs-dataset" || pvc.Spec.VolumeName != "pvc-1" || pvc.Status.Phase != "Bound" {
		t.Errorf("PVC = %+v", pvc)
	}
}

func TestVolumeSnapshotReady(t *testing.T) {
	cases := []struct{ json, want string }{
		{`{"metadata":{"name":"s"},"status":{"readyToUse":true,"boundVolumeSnapshotContentName":"snapcontent-1"}}`, ""},
		{`{"metadata":{"name":"s"}}`, "no status yet"},
		{`{"metadata":{"name":"s"},"status":{"readyToUse":false,"error":{"message":"zfs snapshot failed"}}}`, "not ready: zfs snapshot failed"},
		{`{"metadata":{"name":"s"},"status":{"boundVolumeSnapshotContentName":"snapcontent-2"}}`, `not ready (content "snapcontent-2")`},
	}
	for _, tc := range cases {
		err := decodeJSON[VolumeSnapshot](t, tc.json).Ready()
		if (tc.want == "") != (err == nil) || (err != nil && err.Error() != tc.want) {
			t.Errorf("%s: Ready() = %v, want %q", tc.json, err, tc.want)
		}
	}
}

func TestParseZFSList(t *testing.T) {
	got, err := ParseZFSList("tank/k8s\tfilesystem\ntank/k8s/datasets/pvc-1\tfilesystem\ntank/k8s/zvols/pvc-2\tvolume\n\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["tank/k8s/zvols/pvc-2"] != "volume" || got["tank/k8s/datasets/pvc-1"] != "filesystem" {
		t.Errorf("ParseZFSList = %v", got)
	}
	for _, bad := range []string{"tank/k8s filesystem\n", "tank\tfilesystem\textra\n", "\tvolume\n"} {
		if _, err := ParseZFSList(bad); err == nil {
			t.Errorf("ParseZFSList(%q) accepted", bad)
		}
	}
}

func TestBelowAndCSISnapshots(t *testing.T) {
	names := []string{
		"tank/k8s/datasets", "tank/k8s/datasets/pvc-1", "tank/k8s/datasets/pvc-1@snapshot-a",
		"tank/k8s/datasets-other", "tank/k8s/zvols", "tank/k8s/zvols@manual",
		"tank/k8s-snapshots", "tank/k8s-snapshots/datasets", "tank/k8s-snapshots/datasets/snapshot-b",
	}
	if got, want := Below(names, "tank/k8s/datasets", "tank/k8s/zvols"),
		[]string{"tank/k8s/datasets/pvc-1", "tank/k8s/datasets/pvc-1@snapshot-a", "tank/k8s/zvols@manual"}; !slices.Equal(got, want) {
		t.Errorf("Below = %v, want %v", got, want)
	}
	if got, want := CSISnapshots(names, "tank/k8s/datasets/pvc-1", "tank/k8s-snapshots/datasets"),
		[]string{"tank/k8s/datasets/pvc-1@snapshot-a", "tank/k8s-snapshots/datasets/snapshot-b"}; !slices.Equal(got, want) {
		t.Errorf("CSISnapshots = %v, want %v", got, want)
	}
	if got := CSISnapshots(names, "tank/k8s/datasets/pvc-9", "tank/k8s-snapshots/zvols"); len(got) != 0 {
		t.Errorf("CSISnapshots of an unknown volume = %v", got)
	}
}

func TestDatasetByPath(t *testing.T) {
	items := []zfsv1.ZFSDataset{
		{Spec: zfsv1.ZFSDatasetSpec{NodeName: "node2", Path: "tank/k8s/datasets/pvc-1"}},
		{Spec: zfsv1.ZFSDatasetSpec{NodeName: "node1", Path: "tank/k8s/datasets/pvc-1"}, Status: zfsv1.ZFSDatasetStatus{CSIVolumeRef: "pvc-1"}},
	}
	d, ok := DatasetByPath(items, "node1", "tank/k8s/datasets/pvc-1")
	if !ok || d.Status.CSIVolumeRef != "pvc-1" {
		t.Errorf("DatasetByPath = %+v, %v", d, ok)
	}
	if _, ok := DatasetByPath(items, "node1", "tank/k8s/datasets/pvc-2"); ok {
		t.Error("found a dataset that is not there")
	}
}

func TestPVLocalPath(t *testing.T) {
	list := decodeJSON[PVList](t, `{"items":[
		{"metadata":{"name":"pvc-a"},"spec":{"hostPath":{"path":"/var/lib/booty-local-path/pvc-a_lab-csi_p4-local","type":"DirectoryOrCreate"},
			"claimRef":{"namespace":"lab-csi","name":"p4-local"},"storageClassName":"local-path"}},
		{"metadata":{"name":"pvc-b"},"spec":{"local":{"path":"/var/lib/booty-local-path/pvc-b_lab-csi_c"}}},
		{"metadata":{"name":"pvc-c"},"spec":{"csi":{"driver":"org.democratic-csi.zfs-local-dataset","volumeHandle":"pvc-c"}}},
		{"metadata":{"name":"pvc-d"},"spec":{"hostPath":{"path":""}}}]}`)
	if got, err := list.Items[0].LocalPath(); err != nil || got != "/var/lib/booty-local-path/pvc-a_lab-csi_p4-local" {
		t.Errorf("hostPath PV -> %q, %v", got, err)
	}
	if got, err := list.Items[1].LocalPath(); err != nil || got != "/var/lib/booty-local-path/pvc-b_lab-csi_c" {
		t.Errorf("local PV -> %q, %v", got, err)
	}
	for _, p := range list.Items[2:] {
		if got, err := p.LocalPath(); err == nil || !strings.Contains(err.Error(), p.Name) {
			t.Errorf("%s -> %q, %v, want an error naming the PV", p.Name, got, err)
		}
	}
}
