package platform

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateZFSDatasetName(t *testing.T) {
	for _, ok := range []string{"tank", "tank/k8s", "Pool1/a_b-c.d:e"} {
		if err := ValidateZFSDatasetName("f", ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/tank", "tank/", "tank//a", "tank/../a", "1tank/a", "mirror0/a", "log/a", "c0t0/a",
		"tank/a@snap", "tank/a#bm", "tank/a b", "tank/%a", strings.Repeat("a", 256)} {
		if err := ValidateZFSDatasetName("f", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateStorage(t *testing.T) {
	ok := func() AddonsConfig {
		a := DefaultAddonsConfig(ModeSolo)
		a.Storage = StorageConfig{Enabled: true, ParentDataset: "tank/k8s", ReclaimPolicy: StorageReclaimRetain, DefaultClass: StorageDefaultZvol, Zvol: true}
		return a
	}
	if err := ValidateAddons(ok()); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*StorageConfig){
		"parentDataset when enabled": func(c *StorageConfig) { c.ParentDataset = "" },
		"not a pool root":            func(c *StorageConfig) { c.ParentDataset = "tank" },
		"storage.parentDataset":      func(c *StorageConfig) { c.ParentDataset = "tank/a@b" },
		"storage.snapshotParent":     func(c *StorageConfig) { c.SnapshotParentDataset = "tank/x y" },
		"must not equal or nest":     func(c *StorageConfig) { c.SnapshotParentDataset = "tank/k8s/snaps" },
		"nest with":                  func(c *StorageConfig) { c.SnapshotParentDataset = "tank" },
		"reclaimPolicy":              func(c *StorageConfig) { c.ReclaimPolicy = "Recycle" },
		"defaultClass \"nfs\"":       func(c *StorageConfig) { c.DefaultClass = "nfs" },
		"requires storage.zvol":      func(c *StorageConfig) { c.Zvol = false },
	}
	for want, mutate := range bad {
		a := ok()
		mutate(&a.Storage)
		if err := ValidateAddons(a); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	// Disabled with nothing configured is valid (the default).
	if err := ValidateAddons(DefaultAddonsConfig(ModeSolo)); err != nil {
		t.Fatal(err)
	}
}

func TestRenderStorageAddon(t *testing.T) {
	st := DefaultState(ModeSolo, "10.0.0.1")
	files := RenderAddonFiles("http://gitea/homelab.git", st)
	for _, p := range storageFiles {
		if _, ok := files[p]; ok {
			t.Errorf("%s rendered while storage disabled", p)
		}
	}
	if del := DisabledAddonDeletePaths(st, nil); !slices.Contains(del, "argocd-apps/democratic-csi-dataset.yaml") {
		t.Errorf("disabled storage not pruned: %v", del)
	}

	st.Addons.Storage = StorageConfig{Enabled: true, ParentDataset: "tank/k8s", DefaultClass: StorageDefaultDataset}
	files = RenderAddonFiles("http://gitea/homelab.git", st)
	app := string(files["argocd-apps/democratic-csi-dataset.yaml"])
	for _, want := range []string{"chart: democratic-csi", "targetRevision: " + DemocraticCSIChartVersion,
		"$values/storage/values-dataset.yaml", "SkipDryRunOnMissingResource=true", "resources-finalizer.argocd.argoproj.io",
		"pod-security.kubernetes.io/enforce: privileged"} {
		if !strings.Contains(app, want) {
			t.Errorf("dataset app missing %q:\n%s", want, app)
		}
	}
	sc := string(files["argocd-apps/snapshot-controller.yaml"])
	if !strings.Contains(sc, "chart: snapshot-controller") || !strings.Contains(sc, "targetRevision: "+SnapshotControllerChartVersion) {
		t.Errorf("snapshot-controller app:\n%s", sc)
	}
	vals := string(files["storage/values-dataset.yaml"])
	for _, want := range []string{"driver: zfs-local-dataset", "datasetParentName: tank/k8s/datasets",
		"detachedSnapshotsDatasetParentName: tank/k8s-snapshots/datasets", "booty.dev/zfs: \"true\"",
		"defaultClass: true", "reclaimPolicy: Delete", "name: " + CSIDriverDataset, "tag: " + DemocraticCSIImageTag, "kubeletHostPath: /var/lib/k0s/kubelet"} {
		if !strings.Contains(vals, want) {
			t.Errorf("dataset values missing %q:\n%s", want, vals)
		}
	}
	if _, ok := files["argocd-apps/democratic-csi-zvol.yaml"]; ok {
		t.Error("zvol app rendered without storage.zvol")
	}
	if del := DisabledAddonDeletePaths(st, nil); !slices.Contains(del, "storage/values-zvol.yaml") || slices.Contains(del, "storage/values-dataset.yaml") {
		t.Errorf("deletes = %v", del)
	}

	st.Addons.Storage.Zvol = true
	st.Addons.Storage.DefaultClass = StorageDefaultZvol
	st.Addons.Storage.SnapshotParentDataset = "tank/snaps"
	st.Addons.Storage.ReclaimPolicy = StorageReclaimRetain
	files = RenderAddonFiles("http://gitea/homelab.git", st)
	zv := string(files["storage/values-zvol.yaml"])
	for _, want := range []string{"driver: zfs-local-zvol", "datasetParentName: tank/k8s/zvols", "tank/snaps/zvols",
		"defaultClass: true", "reclaimPolicy: Retain", "fsType: ext4"} {
		if !strings.Contains(zv, want) {
			t.Errorf("zvol values missing %q:\n%s", want, zv)
		}
	}
	if !strings.Contains(string(files["storage/values-dataset.yaml"]), "defaultClass: false") {
		t.Error("dataset class still default")
	}
}

func TestStorageKubeletDirFollowsDistribution(t *testing.T) {
	for _, tc := range []struct{ dist, want string }{
		{"", K0sKubeletDir},
		{DistributionK0s, K0sKubeletDir},
		{DistributionKubeadm, KubeadmKubeletDir},
	} {
		st := DefaultState(ModeSolo, "10.0.0.1")
		st.ClusterDistribution = tc.dist
		st.Addons.Storage = StorageConfig{Enabled: true, ParentDataset: "tank/k8s", Zvol: true}
		files := RenderAddonFiles("http://gitea/homelab.git", st)
		for _, f := range []string{"storage/values-dataset.yaml", "storage/values-zvol.yaml"} {
			if v := string(files[f]); !strings.Contains(v, "kubeletHostPath: "+tc.want+"\n") {
				t.Errorf("%q %s: want kubelet dir %s:\n%s", tc.dist, f, tc.want, v)
			}
		}
	}
}

func TestManagerSetClusterDistribution(t *testing.T) {
	m, err := Open(t.TempDir(), ModeSolo, "10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	m.SetClusterDistribution(DistributionKubeadm)
	if got := m.State().KubeletDir(); got != KubeadmKubeletDir {
		t.Fatalf("KubeletDir = %s", got)
	}
}

// storageTestState is a solo state with the storage addon enabled, zvols
// included, and zfs-dataset the default class.
func storageTestState() State {
	st := DefaultState(ModeSolo, "10.0.0.1")
	st.Addons.Storage = StorageConfig{Enabled: true, ParentDataset: "tank/k8s", DefaultClass: StorageDefaultDataset, Zvol: true}
	return st
}

// TestSnapshotControllerDistributedSnapshotting checks Z16: democratic-csi
// runs csi-snapshotter with --node-deployment=true, which acts only on the
// VolumeSnapshotContents labelled with its own node, and only a
// snapshot-controller with --enable-distributed-snapshotting sets that
// label.
func TestSnapshotControllerDistributedSnapshotting(t *testing.T) {
	files := RenderAddonFiles("http://gitea/homelab.git", storageTestState())
	raw := files["snapshot-controller/values.yaml"]
	var v struct {
		Controller struct {
			ReplicaCount int            `yaml:"replicaCount"`
			Args         map[string]any `yaml:"args"`
		} `yaml:"controller"`
	}
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatalf("snapshot-controller/values.yaml: %v\n%s", err, raw)
	}
	if got := v.Controller.Args["enableDistributedSnapshotting"]; got != true {
		t.Errorf("controller.args.enableDistributedSnapshotting = %v, want true:\n%s", got, raw)
	}
	if v.Controller.ReplicaCount != 1 {
		t.Errorf("controller.replicaCount = %d, want 1:\n%s", v.Controller.ReplicaCount, raw)
	}
}

// TestSnapshotControllerChartRendersDistributedSnapshotting renders the
// pinned snapshot-controller chart with Booty's values (Z16): the controller
// runs with --enable-distributed-snapshotting=true next to the chart's
// default args, and its ClusterRole may read nodes, which the controller
// needs to find the node of a volume.
func TestSnapshotControllerChartRendersDistributedSnapshotting(t *testing.T) {
	files := RenderAddonFiles("http://gitea/homelab.git", storageTestState())
	// Argo CD uses the Application name as the release name.
	docs := helmTemplate(t, "snapshot-controller", "kube-system", "snapshot-controller", "https://piraeus.io/helm-charts",
		SnapshotControllerChartVersion, string(files["snapshot-controller/values.yaml"]))
	dep := findObject(docs, "Deployment", "snapshot-controller")
	if dep == nil {
		t.Fatal("chart renders no Deployment snapshot-controller")
	}
	args := containerArgs(dep, "snapshot-controller")
	for _, want := range []string{"--enable-distributed-snapshotting=true", "--leader-election=true", "--http-endpoint=:8080"} {
		if !slices.Contains(args, want) {
			t.Errorf("snapshot-controller args %q lack %s", args, want)
		}
	}
	role := findObject(docs, "ClusterRole", "snapshot-controller")
	if role == nil {
		t.Fatal("chart renders no ClusterRole snapshot-controller")
	}
	if verbs := ruleVerbs(role, "", "nodes"); !slices.Contains(verbs, "get") || !slices.Contains(verbs, "list") || !slices.Contains(verbs, "watch") {
		t.Errorf("ClusterRole snapshot-controller grants %q on nodes, want get, list and watch", verbs)
	}
}

// TestRenderStorageClassForceReplace checks defect Z5: a StorageClass's
// reclaimPolicy, like its provisioner, parameters and volumeBindingMode, is
// immutable, so a changed reclaimPolicy reaches the cluster only when Argo
// CD deletes and recreates the class. Replace=true alone is a PUT the API
// server rejects as well; Force=true makes the replace a delete and create.
func TestRenderStorageClassForceReplace(t *testing.T) {
	st := storageTestState()
	st.Addons.Storage.ReclaimPolicy = StorageReclaimRetain
	files := RenderAddonFiles("http://gitea/homelab.git", st)
	for _, f := range []string{"storage/values-dataset.yaml", "storage/values-zvol.yaml"} {
		var v struct {
			StorageClasses []struct {
				Name          string            `yaml:"name"`
				ReclaimPolicy string            `yaml:"reclaimPolicy"`
				Annotations   map[string]string `yaml:"annotations"`
			} `yaml:"storageClasses"`
		}
		if err := yaml.Unmarshal(files[f], &v); err != nil {
			t.Fatalf("%s: %v\n%s", f, err, files[f])
		}
		if len(v.StorageClasses) != 1 {
			t.Fatalf("%s: %d storageClasses, want 1:\n%s", f, len(v.StorageClasses), files[f])
		}
		sc := v.StorageClasses[0]
		if got := sc.Annotations["argocd.argoproj.io/sync-options"]; got != "Force=true,Replace=true" {
			t.Errorf("%s: class %s has sync-options annotation %q, want Force=true,Replace=true:\n%s", f, sc.Name, got, files[f])
		}
		if sc.ReclaimPolicy != string(StorageReclaimRetain) {
			t.Errorf("%s: class %s has reclaimPolicy %q, want Retain", f, sc.Name, sc.ReclaimPolicy)
		}
	}
}

// TestDemocraticCSIAppAppliesOutOfSyncOnly checks the other half of defect
// Z5: an Argo CD sync applies every resource of an Application unless
// ApplyOutOfSyncOnly=true is set, so without it every sync of a
// democratic-csi App would delete and recreate its Force=true,Replace=true
// StorageClass, not only a sync that changes the class.
func TestDemocraticCSIAppAppliesOutOfSyncOnly(t *testing.T) {
	files := RenderAddonFiles("http://gitea/homelab.git", storageTestState())
	for _, f := range []string{"argocd-apps/democratic-csi-dataset.yaml", "argocd-apps/democratic-csi-zvol.yaml"} {
		var app struct {
			Spec struct {
				SyncPolicy struct {
					SyncOptions []string `yaml:"syncOptions"`
				} `yaml:"syncPolicy"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(files[f], &app); err != nil {
			t.Fatalf("%s: %v\n%s", f, err, files[f])
		}
		opts := app.Spec.SyncPolicy.SyncOptions
		for _, want := range []string{"CreateNamespace=true", "SkipDryRunOnMissingResource=true", "ApplyOutOfSyncOnly=true", "ServerSideApply=true"} {
			if !slices.Contains(opts, want) {
				t.Errorf("%s: syncOptions %q lack %s", f, opts, want)
			}
		}
	}
}

// TestDemocraticCSIChartRendersClassSyncOptions renders the pinned
// democratic-csi chart with Booty's values (defect Z5): the chart passes the
// per-class annotations through, and its merge of the default-class
// annotation keeps Booty's explicit "true" or "false".
func TestDemocraticCSIChartRendersClassSyncOptions(t *testing.T) {
	files := RenderAddonFiles("http://gitea/homelab.git", storageTestState())
	for _, tc := range []struct {
		release, values, class, wantDefault string
	}{
		{"democratic-csi-dataset", "storage/values-dataset.yaml", StorageClassDataset, "true"},
		{"democratic-csi-zvol", "storage/values-zvol.yaml", StorageClassZvol, "false"},
	} {
		// Argo CD uses the Application name as the release name.
		docs := helmTemplate(t, tc.release, StorageNamespace, "democratic-csi", "https://democratic-csi.github.io/charts/",
			DemocraticCSIChartVersion, string(files[tc.values]))
		sc := findObject(docs, "StorageClass", tc.class)
		if sc == nil {
			t.Fatalf("%s: chart renders no StorageClass %s", tc.release, tc.class)
		}
		md, _ := sc["metadata"].(map[string]any)
		ann, _ := md["annotations"].(map[string]any)
		if got := ann["argocd.argoproj.io/sync-options"]; got != "Force=true,Replace=true" {
			t.Errorf("%s: StorageClass %s sync-options annotation = %v, want Force=true,Replace=true", tc.release, tc.class, got)
		}
		if got := ann["storageclass.kubernetes.io/is-default-class"]; got != tc.wantDefault {
			t.Errorf("%s: StorageClass %s is-default-class = %#v, want %q (annotations %v)", tc.release, tc.class, got, tc.wantDefault, ann)
		}
	}
}

// compareOptionsAnnotation picks Argo CD's diff for one Application.
const compareOptionsAnnotation = "argocd.argoproj.io/compare-options"

// argoAppMeta is the part of a rendered Argo CD Application that the
// diff tests of defect Z5 read.
type argoAppMeta struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name        string            `yaml:"name"`
		Namespace   string            `yaml:"namespace"`
		Annotations map[string]string `yaml:"annotations"`
		Finalizers  []string          `yaml:"finalizers"`
	} `yaml:"metadata"`
	Spec struct {
		SyncPolicy struct {
			SyncOptions []string `yaml:"syncOptions"`
		} `yaml:"syncPolicy"`
	} `yaml:"spec"`
}

// TestDemocraticCSIAppsUseClientSideDiff checks defect Z5: Argo CD 3.6
// diffs an Application with ServerSideApply=true by a server-side apply
// dry run, which the API server rejects for a changed reclaimPolicy, so the
// App's comparison fails and Argo CD never syncs the change. Both
// democratic-csi Apps opt out with compare-options ServerSideDiff=false.
// The annotation must stay a metadata key next to the cascade-delete
// finalizer that RenderAddonFiles inserts after the same line.
func TestDemocraticCSIAppsUseClientSideDiff(t *testing.T) {
	files := RenderAddonFiles("http://gitea/homelab.git", storageTestState())
	for _, name := range []string{"democratic-csi-dataset", "democratic-csi-zvol"} {
		f := "argocd-apps/" + name + ".yaml"
		var app argoAppMeta
		if err := yaml.Unmarshal(files[f], &app); err != nil {
			t.Fatalf("%s: %v\n%s", f, err, files[f])
		}
		md := app.Metadata
		if app.Kind != "Application" || md.Name != name || md.Namespace != "argocd" {
			t.Errorf("%s: kind %q, name %q, namespace %q; want Application, %s, argocd:\n%s", f, app.Kind, md.Name, md.Namespace, name, files[f])
		}
		if got := md.Annotations[compareOptionsAnnotation]; got != "ServerSideDiff=false" {
			t.Errorf("%s: annotation %s = %q, want ServerSideDiff=false", f, compareOptionsAnnotation, got)
		}
		if !slices.Contains(md.Finalizers, cascadeFinalizer) {
			t.Errorf("%s: finalizers %q lack %s", f, md.Finalizers, cascadeFinalizer)
		}
	}
}

// TestRenderStorageClassExplicitDefault checks the default-class half of
// defect Z5. The chart adds is-default-class "true" to the default class
// only, and Argo CD's diff does not notice an annotation that disappears
// from the desired state, so after a --default-class change the old class
// would stay a default class. Booty sets the annotation on both classes,
// "true" or "false", so a change is a changed value Argo CD syncs.
func TestRenderStorageClassExplicitDefault(t *testing.T) {
	for _, tc := range []struct {
		def                   StorageDefaultClass
		wantDataset, wantZvol string
	}{
		{StorageDefaultDataset, "true", "false"},
		{StorageDefaultZvol, "false", "true"},
		{StorageDefaultNone, "false", "false"},
	} {
		st := storageTestState()
		st.Addons.Storage.DefaultClass = tc.def
		files := RenderAddonFiles("http://gitea/homelab.git", st)
		for _, fc := range []struct{ f, want string }{
			{"storage/values-dataset.yaml", tc.wantDataset},
			{"storage/values-zvol.yaml", tc.wantZvol},
		} {
			f, want := fc.f, fc.want
			var v struct {
				StorageClasses []struct {
					Name         string         `yaml:"name"`
					DefaultClass bool           `yaml:"defaultClass"`
					Annotations  map[string]any `yaml:"annotations"`
				} `yaml:"storageClasses"`
			}
			if err := yaml.Unmarshal(files[f], &v); err != nil {
				t.Fatalf("default %q, %s: %v\n%s", tc.def, f, err, files[f])
			}
			if len(v.StorageClasses) != 1 {
				t.Fatalf("default %q, %s: %d storageClasses, want 1:\n%s", tc.def, f, len(v.StorageClasses), files[f])
			}
			sc := v.StorageClasses[0]
			// Decoded as any, so a YAML bool fails here: the API server
			// takes only strings as annotation values.
			if got := sc.Annotations["storageclass.kubernetes.io/is-default-class"]; got != want {
				t.Errorf("default %q, %s: class %s has is-default-class %#v, want %q", tc.def, f, sc.Name, got, want)
			}
			if sc.DefaultClass != (want == "true") {
				t.Errorf("default %q, %s: class %s has defaultClass %v, want %v", tc.def, f, sc.Name, sc.DefaultClass, want == "true")
			}
		}
	}
}
