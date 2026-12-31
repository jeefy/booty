package platform

import (
	"context"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

func TestSoloControllerUnitLabels(t *testing.T) {
	unit := SoloControllerUnit("/usr/local/bin/k0s", []string{ZFSNodeLabel + "=true"})
	want := "ExecStart=/usr/local/bin/k0s controller -c /etc/k0s/k0s.yaml --enable-worker --no-taints --disable-components=helm,autopilot --labels=booty.dev/zfs=true\n"
	if !strings.Contains(unit, want) {
		t.Errorf("SoloControllerUnit with the ZFS label lacks %q:\n%s", want, unit)
	}
	if unit := SoloControllerUnit("/usr/local/bin/k0s", nil); strings.Contains(unit, "--labels") {
		t.Errorf("SoloControllerUnit without labels passes --labels:\n%s", unit)
	}
}

func TestWorkerUnitLabels(t *testing.T) {
	unit := WorkerUnit("/usr/local/bin/k0s", []string{ZFSNodeLabel + "=true"})
	want := "ExecStart=/usr/local/bin/k0s worker --token-file /etc/k0s/token --labels=booty.dev/zfs=true\n"
	if !strings.Contains(unit, want) {
		t.Errorf("WorkerUnit with the ZFS label lacks %q:\n%s", want, unit)
	}
	if unit := WorkerUnit("/usr/local/bin/k0s", nil); strings.Contains(unit, "--labels") {
		t.Errorf("WorkerUnit without labels passes --labels:\n%s", unit)
	}
}

// TestLocalPathStorageClassMakesLocalVolumes checks B22: Velero's file-system
// backup skips every PersistentVolume with a hostPath source (Velero v1.18.2,
// pkg/podvolume/backupper.go isHostPathVolume), and local-path-provisioner
// v0.0.35 makes hostPath volumes unless the class's defaultVolumeType
// annotation asks for local ones (provisioner.go provisionFor). bootyctl up
// and bootstrap step 1 re-apply the class with server-side apply, so the
// setting has to be that annotation: a StorageClass's provisioner,
// parameters, reclaimPolicy and volumeBindingMode cannot change, and a
// re-apply that changes one fails on every existing cluster.
func TestLocalPathStorageClassMakesLocalVolumes(t *testing.T) {
	api, client, _ := fake.New(t)
	if err := client.ApplyYAML(context.Background(), LocalPathManifest(""), "booty"); err != nil {
		t.Fatalf("ApplyYAML(LocalPathManifest): %v", err)
	}
	bodies := api.Applied["/apis/storage.k8s.io/v1/storageclasses/local-path"]
	if len(bodies) != 1 {
		t.Fatalf("StorageClass local-path applied %d times, want 1: %v", len(bodies), api.Applied)
	}
	var sc struct {
		Metadata struct {
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"metadata"`
		Provisioner       string            `yaml:"provisioner"`
		Parameters        map[string]string `yaml:"parameters"`
		ReclaimPolicy     string            `yaml:"reclaimPolicy"`
		VolumeBindingMode string            `yaml:"volumeBindingMode"`
	}
	if err := yaml.Unmarshal([]byte(bodies[0]), &sc); err != nil {
		t.Fatalf("decoding the applied StorageClass: %v\n%s", err, bodies[0])
	}
	if got := sc.Metadata.Annotations["defaultVolumeType"]; got != "local" {
		t.Errorf("StorageClass local-path has defaultVolumeType %q, want local: v0.0.35 makes hostPath volumes otherwise, and Velero's file-system backup skips them:\n%s", got, bodies[0])
	}
	if got := sc.Metadata.Annotations["storageclass.kubernetes.io/is-default-class"]; got != "true" {
		t.Errorf("StorageClass local-path has is-default-class %q, want true", got)
	}
	if sc.Provisioner != "rancher.io/local-path" || len(sc.Parameters) != 0 || sc.ReclaimPolicy != "Delete" || sc.VolumeBindingMode != "WaitForFirstConsumer" {
		t.Errorf("StorageClass local-path has provisioner %q, parameters %v, reclaimPolicy %q and volumeBindingMode %q; want rancher.io/local-path, none, Delete and WaitForFirstConsumer, which existing clusters have and cannot change",
			sc.Provisioner, sc.Parameters, sc.ReclaimPolicy, sc.VolumeBindingMode)
	}
}
