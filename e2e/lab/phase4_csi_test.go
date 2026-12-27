//go:build lab

package lab_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

const (
	// p4NS holds the test claims, pods and VolumeSnapshots; cleanup
	// deletes it.
	p4NS = "lab-csi"
	// p4Marker is written into each volume and read back from its restore.
	p4Marker = "booty-lab-csi"
	// p4Image runs the test pods: the storage addon's node plugin already
	// pulled it on node1, and it has sh, cat and sleep.
	p4Image = "ghcr.io/democratic-csi/democratic-csi:" + platform.DemocraticCSIImageTag
	// p4StorageDone is what `bootyctl platform storage` prints once the
	// change is saved and committed (cmd/bootyctl/platform.go:431).
	p4StorageDone = "Storage (democratic-csi) configuration updated."
	// p4SyncUser starts the Argo CD sync that p4Resync waits for.
	p4SyncUser = "booty-lab-phase4"
)

// phase4CSI covers the democratic-csi storage addon on node1's tank, with
// dataset and zvol volumes, VolumeSnapshots, both reclaim policies, and a
// reclaim-policy change of the classes (defect Z5).
func phase4CSI(t *testing.T, l *labtest.Lab) {
	l.Item(t, "storage-datasets", 10*time.Minute, func(c *labtest.C) {
		zfsApply(c, "dataset-k8s.yaml", zfslab.StorageParent)
		zfsApply(c, "dataset-k8s-snapshots.yaml", zfslab.StorageSnapshotParent)
		for _, name := range []string{"tank-k8s", "tank-k8s-snapshots"} {
			var ds zfsv1.ZFSDataset
			zfsWait(c, "ZFSDataset "+name+" Ready", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
				if err := zfsGet(ctx, l, "zfsdatasets", "", name, &ds); err != nil {
					return err
				}
				return zfsCond(ds.Status.Conditions, agent.CondReady, "Exists")
			})
		}
	})

	l.Item(t, "storage-enable", 30*time.Minute, func(c *labtest.C) {
		out := zfsCtl(c, "platform", "storage", "--enable", "--parent-dataset", zfslab.StorageParent,
			"--default-class", string(platform.StorageDefaultDataset), "--snapshot-parent-dataset", zfslab.StorageSnapshotParent)
		if !strings.Contains(out, p4StorageDone) {
			c.Errorf("bootyctl platform storage printed %q, want %q", out, p4StorageDone)
		}
		zfsArgoReady(c, 20*time.Minute, "snapshot-controller", "democratic-csi-dataset")
		p4Classes(c, platform.StorageClassDataset, platform.CSIDriverDataset, true)
	})

	l.Item(t, "pvc-bind", 15*time.Minute, func(c *labtest.C) {
		// No storageClassName: --default-class dataset has to pick zfs-dataset.
		pvc := p4Bind(c, "p4-data", "", "filesystem")
		if pvc.Spec.StorageClassName != platform.StorageClassDataset {
			c.Errorf("claim without storageClassName got class %q, want %s (--default-class dataset)", pvc.Spec.StorageClassName, platform.StorageClassDataset)
		}
		var classes struct {
			Items []zfslab.StorageClass `json:"items"`
		}
		if err := zfsKubeJSON(c.Ctx(), l, &classes, "get", "storageclass", "-o", "json"); err != nil {
			c.Fatalf("%v", err)
		}
		for _, sc := range classes.Items {
			if sc.IsDefault() && sc.Name != platform.StorageClassDataset {
				c.Logf("StorageClass %s is a default class too; Kubernetes gives claims without a class the newest default", sc.Name)
			}
		}
	})

	l.Item(t, "snapshot-restore", 15*time.Minute, func(c *labtest.C) {
		p4SnapshotRestore(c, "p4-data", "p4-snap", "p4-restore", platform.StorageClassDataset)
	})

	l.Item(t, "zvol-enable", 30*time.Minute, func(c *labtest.C) {
		out := zfsCtl(c, "platform", "storage", "--zvol")
		if !strings.Contains(out, p4StorageDone) {
			c.Errorf("bootyctl platform storage --zvol printed %q, want %q", out, p4StorageDone)
		}
		zfsArgoReady(c, 20*time.Minute, "democratic-csi-zvol", "democratic-csi-dataset")
		p4Classes(c, platform.StorageClassZvol, platform.CSIDriverZvol, false)
	})

	l.Item(t, "zvol-pvc-bind", 15*time.Minute, func(c *labtest.C) {
		p4Bind(c, "p4-zvol", platform.StorageClassZvol, "volume")
	})

	l.Item(t, "zvol-snapshot-restore", 15*time.Minute, func(c *labtest.C) {
		p4SnapshotRestore(c, "p4-zvol", "p4-zvol-snap", "p4-zvol-restore", platform.StorageClassZvol)
	})

	l.Item(t, "reclaim-delete", 10*time.Minute, func(c *labtest.C) {
		pv, ds := p4Volume(c, "p4-restore")
		if pv.Spec.PersistentVolumeReclaimPolicy != string(platform.StorageReclaimDelete) {
			c.Fatalf("PV %s has reclaim policy %q, want Delete (the class default)", pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
		}
		p4DeleteClaim(c, "p4-restore")
		zfsWait(c, "PV "+pv.Name+" deleted", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "get", "pv", pv.Name, "--ignore-not-found", "-o", "name")
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) != "" {
				return fmt.Errorf("%s still exists", strings.TrimSpace(out))
			}
			return nil
		})
		zfsWait(c, ds+" destroyed on node1", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			ok, err := p4Exists(ctx, l, ds)
			if err == nil && ok {
				err = fmt.Errorf("%s still exists", ds)
			}
			return err
		})
	})

	l.Item(t, "reclaim-retain", 15*time.Minute, func(c *labtest.C) {
		pv, ds := p4Volume(c, "p4-data")
		// The snapshot goes first, so that cleanup can destroy the
		// retained dataset.
		zfsKubectl(c, "-n", p4NS, "delete", "volumesnapshot."+zfslab.SnapshotGroup, "p4-snap", "--ignore-not-found", "--wait=true", "--timeout=3m")
		// Retain on this PV only: --reclaim-policy Retain would change the
		// class for every later claim; reclaim-class-change covers that.
		zfsKubectl(c, "patch", "pv", pv.Name, "--type=merge", "-p", `{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}`)
		p4DeleteClaim(c, "p4-data")
		zfsWait(c, "PV "+pv.Name+" Released", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
			var got zfslab.PV
			if err := zfsKubeJSON(ctx, l, &got, "get", "pv", pv.Name, "-o", "json"); err != nil {
				return err
			}
			if got.Status.Phase != "Released" {
				return fmt.Errorf("PV %s is %q", pv.Name, got.Status.Phase)
			}
			return nil
		})
		// The provisioner acts on a released PV at once; give it a minute.
		select {
		case <-c.Ctx().Done():
			c.Fatalf("%v", c.Ctx().Err())
		case <-time.After(time.Minute):
		}
		ok, err := p4Exists(c.Ctx(), l, ds)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !ok {
			c.Errorf("%s was destroyed although PV %s has reclaim policy Retain", ds, pv.Name)
		}
	})

	l.Item(t, "cleanup", 20*time.Minute, func(c *labtest.C) {
		zfsKubectl(c, "delete", "namespace", p4NS, "--ignore-not-found", "--wait=true", "--timeout=10m")
		var pvs []zfslab.PV
		zfsWait(c, "PVs of "+p4NS+" with reclaim policy Delete gone", 10*time.Minute, 10*time.Second, func(ctx context.Context) error {
			var list zfslab.PVList
			if err := zfsKubeJSON(ctx, l, &list, "get", "pv", "-o", "json"); err != nil {
				return err
			}
			pvs = zfslab.PVsOfNamespace(list.Items, p4NS)
			for _, p := range pvs {
				if p.Spec.PersistentVolumeReclaimPolicy != string(platform.StorageReclaimRetain) {
					return fmt.Errorf("PV %s (%s) is still %s", p.Name, p.Spec.PersistentVolumeReclaimPolicy, p.Status.Phase)
				}
			}
			return nil
		})
		for _, p := range pvs {
			ds, err := p.Dataset(zfslab.StorageParent)
			if err != nil {
				c.Errorf("%v", err)
				continue
			}
			zfsKubectl(c, "delete", "pv", p.Name, "--wait=true", "--timeout=3m")
			zfsSh(c, l.Node1, "zfs destroy -r "+labenv.ShellQuote(ds))
			c.Logf("deleted the retained PV %s and destroyed %s", p.Name, ds)
		}

		volParents := []string{zfslab.StorageParent + "/datasets", zfslab.StorageParent + "/zvols"}
		allParents := append([]string{zfslab.StorageSnapshotParent + "/datasets", zfslab.StorageSnapshotParent + "/zvols"}, volParents...)
		out := zfsSh(c, l.Node1, "zfs list -H -o name -t all -r "+labenv.ShellQuote(zfslab.StorageParent, zfslab.StorageSnapshotParent))
		if left := zfslab.Below(strings.Fields(out), allParents...); len(left) > 0 {
			c.Errorf("node1 still has %s after every claim and snapshot was deleted; destroying them", strings.Join(left, " "))
			zfsSh(c, l.Node1, "for n in "+labenv.ShellQuote(left...)+`; do if zfs list -H -o name "$n" >/dev/null 2>&1; then zfs destroy -R "$n"; fi; done`)
		}

		// The agent keeps adopted ZFSDatasets of destroyed volumes as
		// NotFound (pkg/zfs/agent/reconcile.go:639-647). They own nothing,
		// so deleting them destroys nothing.
		var dl zfsv1.ZFSDatasetList
		if err := zfsKubeJSON(c.Ctx(), l, &dl, "get", "zfsdatasets."+zfsv1.GroupVersion.Group, "-o", "json"); err != nil {
			c.Fatalf("%v", err)
		}
		for _, d := range dl.Items {
			if d.Spec.NodeName == labenv.Node1.Name && len(zfslab.Below([]string{d.Spec.Path}, volParents...)) == 1 {
				zfsKubectl(c, "delete", "zfsdatasets."+zfsv1.GroupVersion.Group, d.Name, "--ignore-not-found")
			}
		}
	})

	l.Item(t, "reclaim-class-change", 30*time.Minute, func(c *labtest.C) {
		// Defect Z5: a StorageClass's reclaimPolicy is immutable, so the
		// change reaches the cluster only because Argo CD deletes and
		// recreates the classes (Force=true,Replace=true). Retain first,
		// then back to Delete, so later phases get the classes phase 4 set
		// up.
		defer func() {
			if !c.Failed() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if out, err := l.Node1.Bootyctl(ctx, "platform", "storage", "--reclaim-policy", string(platform.StorageReclaimDelete)); err != nil {
				c.Logf("putting the reclaim policy back to Delete: %v\n%s", err, out)
			}
		}()
		var sc zfslab.StorageClass
		for _, policy := range []platform.StorageReclaimPolicy{platform.StorageReclaimRetain, platform.StorageReclaimDelete} {
			out := zfsCtl(c, "platform", "storage", "--reclaim-policy", string(policy))
			if !strings.Contains(out, p4StorageDone) {
				c.Errorf("bootyctl platform storage --reclaim-policy %s printed %q, want %q", policy, out, p4StorageDone)
			}
			sc = p4ClassReclaim(c, platform.StorageClassDataset, "democratic-csi-dataset", policy, true)
			p4ClassReclaim(c, platform.StorageClassZvol, "democratic-csi-zvol", policy, false)
			zfsArgoReady(c, 10*time.Minute, "democratic-csi-dataset", "democratic-csi-zvol")
		}

		// A sync that changes nothing keeps the class: the democratic-csi
		// Apps apply only what is out of sync (ApplyOutOfSyncOnly=true).
		p4Resync(c, "democratic-csi-dataset")
		var after zfslab.StorageClass
		if err := zfsKubeJSON(c.Ctx(), l, &after, "get", "storageclass", platform.StorageClassDataset, "-o", "json"); err != nil {
			c.Fatalf("%v", err)
		}
		if after.UID != sc.UID {
			c.Errorf("a sync of democratic-csi-dataset that changed nothing recreated StorageClass %s (uid %s, was %s)", platform.StorageClassDataset, after.UID, sc.UID)
		}
	})
}

// zfsKubeJSON runs kubectl on node1 and decodes its JSON output into v.
func zfsKubeJSON(ctx context.Context, l *labtest.Lab, v any, args ...string) error {
	out, err := l.Node1.Kubectl(ctx, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(out), v)
}

// zfsArgoReady waits until every named Argo CD Application in argocd is
// Synced and Healthy.
func zfsArgoReady(c *labtest.C, timeout time.Duration, names ...string) {
	for _, name := range names {
		zfsWait(c, "Argo CD Application "+name, timeout, 15*time.Second, func(ctx context.Context) error {
			var app zfslab.ArgoApp
			if err := zfsKubeJSON(ctx, c.Lab(), &app, "-n", "argocd", "get", "applications.argoproj.io", name, "-o", "json"); err != nil {
				return err
			}
			return app.Ready()
		})
	}
}

// p4Apply pipes a manifest to kubectl apply on node1.
func p4Apply(c *labtest.C, manifest string) {
	zfsSh(c, c.Lab().Node1, "printf '%s' "+labenv.ShellQuote(manifest)+" | "+zfsK0s+" apply -f -")
}

// p4Classes checks the StorageClass and the VolumeSnapshotClass the addon
// renders for one driver (pkg/platform/storage_templates.go:92-180).
func p4Classes(c *labtest.C, class, driver string, wantDefault bool) {
	l := c.Lab()
	var sc zfslab.StorageClass
	zfsWait(c, "StorageClass "+class, 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		return zfsKubeJSON(ctx, l, &sc, "get", "storageclass", class, "-o", "json")
	})
	if sc.Provisioner != driver || sc.VolumeBindingMode != "WaitForFirstConsumer" || sc.ReclaimPolicy != string(platform.StorageReclaimDelete) {
		c.Errorf("StorageClass %s: provisioner %q, binding mode %q, reclaim policy %q; want %s, WaitForFirstConsumer, Delete",
			class, sc.Provisioner, sc.VolumeBindingMode, sc.ReclaimPolicy, driver)
	}
	if sc.IsDefault() != wantDefault {
		c.Errorf("StorageClass %s: default class %v, want %v", class, sc.IsDefault(), wantDefault)
	}
	var vsc zfslab.VolumeSnapshotClass
	zfsWait(c, "VolumeSnapshotClass "+class, 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		return zfsKubeJSON(ctx, l, &vsc, "get", "volumesnapshotclass."+zfslab.SnapshotGroup, class, "-o", "json")
	})
	if vsc.Driver != driver || vsc.DeletionPolicy != "Delete" {
		c.Errorf("VolumeSnapshotClass %s: driver %q, deletion policy %q; want %s, Delete", class, vsc.Driver, vsc.DeletionPolicy, driver)
	}
}

// p4ClassReclaim waits until StorageClass class has reclaim policy want,
// checks that it is still the default class or not, as wantDefault says,
// and returns it. While the policy differs, the wait reports the state of
// Application app, whose sync fails on the immutable field when Argo CD
// does not recreate the class.
func p4ClassReclaim(c *labtest.C, class, app string, want platform.StorageReclaimPolicy, wantDefault bool) zfslab.StorageClass {
	l := c.Lab()
	var sc zfslab.StorageClass
	zfsWait(c, "StorageClass "+class+" with reclaim policy "+string(want), 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
		var got zfslab.StorageClass
		if err := zfsKubeJSON(ctx, l, &got, "get", "storageclass", class, "-o", "json"); err != nil {
			return err
		}
		sc = got
		if got.ReclaimPolicy == string(want) {
			return nil
		}
		var a zfslab.ArgoApp
		if err := zfsKubeJSON(ctx, l, &a, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
			return fmt.Errorf("StorageClass %s has reclaim policy %q (Application %s: %v)", class, got.ReclaimPolicy, app, err)
		}
		state := "Application " + app + " is Synced/Healthy"
		if err := a.Ready(); err != nil {
			state = err.Error()
		}
		return fmt.Errorf("StorageClass %s has reclaim policy %q; %s", class, got.ReclaimPolicy, state)
	})
	c.Logf("StorageClass %s has reclaim policy %s (uid %s)", class, sc.ReclaimPolicy, sc.UID)
	if sc.IsDefault() != wantDefault {
		c.Errorf("StorageClass %s: default class %v after the change, want %v", class, sc.IsDefault(), wantDefault)
	}
	return sc
}

// p4Resync starts a sync of Argo CD Application app with the App's own
// sync options, as an automated sync or the Argo CD UI does, and waits
// until that sync succeeded. Only an operation that started after the
// patch counts, so an older sync by p4SyncUser cannot stand in for it
// (with 5s of slack, because Argo CD records startedAt in whole seconds).
func p4Resync(c *labtest.C, app string) {
	l := c.Lab()
	var a struct {
		Spec struct {
			SyncPolicy struct {
				SyncOptions []string `json:"syncOptions"`
			} `json:"syncPolicy"`
		} `json:"spec"`
	}
	if err := zfsKubeJSON(c.Ctx(), l, &a, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
		c.Fatalf("%v", err)
	}
	patch, err := json.Marshal(map[string]any{"operation": map[string]any{
		"initiatedBy": map[string]any{"username": p4SyncUser},
		"sync":        map[string]any{"syncOptions": a.Spec.SyncPolicy.SyncOptions},
	}})
	if err != nil {
		c.Fatalf("%v", err)
	}
	start := time.Now().Add(-5 * time.Second)
	zfsKubectl(c, "-n", "argocd", "patch", "applications.argoproj.io", app, "--type=merge", "-p", string(patch))
	zfsWait(c, "the lab's sync of Application "+app, 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		var s struct {
			Operation json.RawMessage `json:"operation"`
			Status    struct {
				OperationState struct {
					Operation struct {
						InitiatedBy struct {
							Username string `json:"username"`
						} `json:"initiatedBy"`
					} `json:"operation"`
					Phase     string    `json:"phase"`
					Message   string    `json:"message"`
					StartedAt time.Time `json:"startedAt"`
				} `json:"operationState"`
			} `json:"status"`
		}
		if err := zfsKubeJSON(ctx, l, &s, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
			return err
		}
		op := s.Status.OperationState
		if (len(s.Operation) > 0 && string(s.Operation) != "null") || op.Operation.InitiatedBy.Username != p4SyncUser || !op.StartedAt.After(start) {
			return fmt.Errorf("Argo CD has not finished the sync yet (last operation by %q, started %s: %s)", op.Operation.InitiatedBy.Username, op.StartedAt.Format(time.RFC3339), op.Phase)
		}
		if op.Phase != "Succeeded" {
			return fmt.Errorf("the sync is %s: %s", op.Phase, op.Message)
		}
		return nil
	})
}

// p4Bind creates claim (class "" for the default class) with a pod of the
// same name on node1, checks the volume on node1 and in its ZFSDataset,
// and writes p4Marker into it.
func p4Bind(c *labtest.C, claim, class, typ string) zfslab.PVC {
	p4Apply(c, zfslab.NamespaceYAML(p4NS))
	p4Apply(c, zfslab.PVCYAML(p4NS, claim, class, ""))
	p4Apply(c, zfslab.PodYAML(p4NS, claim, claim, labenv.Node1.Name, p4Image))
	p4PodReady(c, claim)
	pvc := p4Claim(c, claim)
	pv, ds := p4Volume(c, claim)
	p4CheckVolume(c, pv, ds, typ)
	p4Exec(c, claim, "echo "+p4Marker+" > "+zfslab.PodDataDir+"/marker && sync")
	return pvc
}

// p4PodReady waits for a pod in p4NS to be Ready. When it is not, it saves
// `kubectl describe pods,pvc` of the namespace as an artifact.
func p4PodReady(c *labtest.C, pod string) {
	l := c.Lab()
	if _, err := l.Node1.Kubectl(c.Ctx(), "-n", p4NS, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout=10m"); err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		desc, derr := l.Node1.Kubectl(ctx, "-n", p4NS, "describe", "pods,pvc")
		if derr != nil {
			desc += "\n" + derr.Error()
		}
		c.Fatalf("pod %s/%s not Ready: %v (kubectl describe: %s)", p4NS, pod, err, c.Artifact("p4-describe-"+pod+".txt", []byte(desc)))
	}
}

// p4Claim waits until claim is Bound and returns it.
func p4Claim(c *labtest.C, claim string) zfslab.PVC {
	var pvc zfslab.PVC
	zfsWait(c, "PVC "+p4NS+"/"+claim+" Bound", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		if err := zfsKubeJSON(ctx, c.Lab(), &pvc, "-n", p4NS, "get", "pvc", claim, "-o", "json"); err != nil {
			return err
		}
		if pvc.Status.Phase != "Bound" || pvc.Spec.VolumeName == "" {
			return fmt.Errorf("phase %q volume %q", pvc.Status.Phase, pvc.Spec.VolumeName)
		}
		return nil
	})
	return pvc
}

// p4Volume returns the PV bound to claim and its dataset or zvol on node1.
func p4Volume(c *labtest.C, claim string) (zfslab.PV, string) {
	pvc := p4Claim(c, claim)
	var pv zfslab.PV
	if err := zfsKubeJSON(c.Ctx(), c.Lab(), &pv, "get", "pv", pvc.Spec.VolumeName, "-o", "json"); err != nil {
		c.Fatalf("%v", err)
	}
	ds, err := pv.Dataset(zfslab.StorageParent)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return pv, ds
}

// p4CheckVolume checks that `zfs list -r tank/k8s` on node1 shows the
// volume with type typ, and that the agent adopted it as a ZFSDataset whose
// status.csiVolumeRef is the PV (pkg/zfs/agent/reconcile.go:634,654-684).
func p4CheckVolume(c *labtest.C, pv zfslab.PV, ds, typ string) {
	l := c.Lab()
	out := zfsSh(c, l.Node1, "zfs list -H -o name,type -r "+zfslab.StorageParent)
	c.Logf("zfs list -r %s:\n%s", zfslab.StorageParent, out)
	zl, err := zfslab.ParseZFSList(out)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if got := zl[ds]; got != typ {
		c.Errorf("zfs list -r %s: %s has type %q, want %s", zfslab.StorageParent, ds, got, typ)
	}
	var cr zfsv1.ZFSDataset
	zfsWait(c, "ZFSDataset of "+ds+" with csiVolumeRef "+pv.Name, 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		var dl zfsv1.ZFSDatasetList
		if err := zfsKubeJSON(ctx, l, &dl, "get", "zfsdatasets."+zfsv1.GroupVersion.Group, "-o", "json"); err != nil {
			return err
		}
		d, ok := zfslab.DatasetByPath(dl.Items, labenv.Node1.Name, ds)
		if !ok {
			return fmt.Errorf("no ZFSDataset with spec.path %s on %s among %d", ds, labenv.Node1.Name, len(dl.Items))
		}
		cr = d
		if d.Status.CSIVolumeRef != pv.Name {
			return fmt.Errorf("ZFSDataset %s has csiVolumeRef %q, want %q", d.Name, d.Status.CSIVolumeRef, pv.Name)
		}
		return nil
	})
	if string(cr.Spec.Type) != typ {
		c.Errorf("ZFSDataset %s has spec.type %q, want %s", cr.Name, cr.Spec.Type, typ)
	}
}

// p4SnapshotRestore snapshots claim, checks the snapshot on node1, restores
// it into a new claim with a pod of the same name, and reads p4Marker back.
func p4SnapshotRestore(c *labtest.C, claim, snap, restore, class string) {
	l := c.Lab()
	p4Apply(c, zfslab.VolumeSnapshotYAML(p4NS, snap, class, claim))
	var vs zfslab.VolumeSnapshot
	zfsWait(c, "VolumeSnapshot "+p4NS+"/"+snap+" ready", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		if err := zfsKubeJSON(ctx, l, &vs, "-n", p4NS, "get", "volumesnapshot."+zfslab.SnapshotGroup, snap, "-o", "json"); err != nil {
			return err
		}
		return vs.Ready()
	})
	_, ds := p4Volume(c, claim)
	detached := zfslab.StorageSnapshotParent + "/" + path.Base(path.Dir(ds))
	out := zfsSh(c, l.Node1, "zfs list -H -o name -t all -r "+labenv.ShellQuote(ds, zfslab.StorageSnapshotParent))
	if found := zfslab.CSISnapshots(strings.Fields(out), ds, detached); len(found) == 0 {
		c.Errorf("VolumeSnapshot %s is ready (content %s), but node1 has no snapshot of %s and nothing below %s:\n%s",
			snap, vs.Status.BoundVolumeSnapshotContentName, ds, detached, out)
	} else {
		c.Logf("VolumeSnapshot %s on node1: %s", snap, strings.Join(found, " "))
	}
	p4Apply(c, zfslab.PVCYAML(p4NS, restore, class, snap))
	p4Apply(c, zfslab.PodYAML(p4NS, restore, restore, labenv.Node1.Name, p4Image))
	p4PodReady(c, restore)
	if got := strings.TrimSpace(p4Exec(c, restore, "cat "+zfslab.PodDataDir+"/marker")); got != p4Marker {
		c.Errorf("marker in the restored claim %s = %q, want %q", restore, got, p4Marker)
	}
	_, rds := p4Volume(c, restore)
	c.Logf("restored %s into %s (origin %s)", snap, rds, zfsHostProp(c, l.Node1, "origin", rds))
}

// p4Exec runs a shell script in a test pod.
func p4Exec(c *labtest.C, pod, script string) string {
	return zfsKubectl(c, "-n", p4NS, "exec", pod, "--", "sh", "-c", script)
}

// p4DeleteClaim deletes a test claim and the pod of the same name.
func p4DeleteClaim(c *labtest.C, claim string) {
	zfsKubectl(c, "-n", p4NS, "delete", "pod", claim, "--ignore-not-found", "--wait=true", "--timeout=3m")
	zfsKubectl(c, "-n", p4NS, "delete", "pvc", claim, "--ignore-not-found", "--wait=true", "--timeout=3m")
}

// p4Exists reports whether a dataset, zvol or snapshot exists on node1. It
// lists tank first, so a broken zfs command is an error, not "absent".
func p4Exists(ctx context.Context, l *labtest.Lab, name string) (bool, error) {
	out, err := l.Node1.Run(ctx, "zfs list -H -o name tank >/dev/null && if zfs list -H -o name "+labenv.ShellQuote(name)+
		" >/dev/null 2>&1; then echo yes; else echo no; fi")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "yes", nil
}
