//go:build lab

package lab_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/bootstrap"
	"github.com/jeefy/booty/e2e/lab/fleetlab"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/config"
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
	// change is saved and committed (newPlatformStorageCmd in
	// cmd/bootyctl/platform.go).
	p4StorageDone = "Storage (democratic-csi) configuration updated."
	// p4SyncUser starts the Argo CD sync that p4Resync waits for.
	p4SyncUser = "booty-lab-phase4"
	// p4CompareOptions picks Argo CD's diff for one Application. Both
	// democratic-csi Applications say ServerSideDiff=false (defect Z5).
	p4CompareOptions = "argocd.argoproj.io/compare-options"
	// p4RefreshAnnotation asks Argo CD to compare an Application with Git
	// now. The controller removes it once it has.
	p4RefreshAnnotation = "argocd.argoproj.io/refresh"
	// p4ClassWait bounds the wait for a storage setting to reach both
	// StorageClasses: the commit, Argo CD noticing it at its periodic
	// refresh (up to about 5 minutes), and the recreate.
	p4ClassWait = 10 * time.Minute
	// p4AppWait bounds the wait for one democratic-csi Application to be
	// Synced and Healthy once its class is in place.
	p4AppWait = 3 * time.Minute
	// p4RefreshWait bounds the wait for Argo CD to act on a refresh
	// annotation.
	p4RefreshWait = 3 * time.Minute
	// p4LocalClass is the StorageClass `bootyctl up` installs
	// (pkg/platform LocalPathManifest).
	p4LocalClass = "local-path"
	// p4LocalClaim names the local-path claim of local-path-not-served and
	// the pod that mounts it.
	p4LocalClaim = "p4-local"
	// p4LocalCanary is the canary volume local-path-not-served puts below
	// <data dir>/local-path, named like the provisioner's
	// pvc-<uid>_<namespace>_<claim> directories.
	p4LocalCanary = "pvc-booty-lab-canary_" + p4NS + "_" + p4LocalClaim
	// p4TFTPPod runs busybox tftp in node1's network namespace: node1's
	// firewall does not open UDP 69 to the lab host.
	p4TFTPPod = "p4-tftp"
)

// p4CSIApps are the storage addon's democratic-csi Applications, one per
// StorageClass (not its snapshot-controller Application).
var p4CSIApps = []string{"democratic-csi-dataset", "democratic-csi-zvol"}

// phase4CSI covers the democratic-csi storage addon on node1's tank, with
// dataset and zvol volumes, VolumeSnapshots, both reclaim policies, and a
// reclaim-policy and a default-class change of the classes (defect Z5).
// It also checks where local-path volumes live and that Booty does not
// serve them (S7).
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

	// S7: a local-path claim gets a volume outside Booty's data dir, and the
	// directory where hosts set up before the move keep their volumes
	// (<data dir>/local-path) is not served over /data/ or TFTP, nor opened
	// by the template editor.
	l.Item(t, "local-path-not-served", 15*time.Minute, func(c *labtest.C) {
		p4LocalPathVolume(c)
		p4LocalPathNotServed(c)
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
		// NotFound (Agent.reconcileDatasets; docs/zfs.md, storage addon).
		// They own nothing, so deleting them destroys nothing.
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

	l.Item(t, "reclaim-class-change", 70*time.Minute, func(c *labtest.C) {
		// Defect Z5: a StorageClass's reclaimPolicy is immutable, so the
		// change reaches the cluster only because Argo CD deletes and
		// recreates the classes (Force=true,Replace=true). Argo CD must
		// diff the democratic-csi Applications client-side
		// (ServerSideDiff=false): its Server-Side Diff dry-runs the apply,
		// which the API server rejects for the immutable field. Retain
		// first, then back to Delete, so later phases get the classes
		// phase 4 set up.
		//
		// Worst case: 2 x (2m CLI + 10m classes + 2 x 3m Applications) =
		// 36m, 2 x (3m idle + 5m sync) p4Resync, 2 x 3m p4Refresh, 2 x 3m
		// Applications and 1m for the deferred restore: 65m of the 70m.
		// The kubectl reads in between take seconds.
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
		p4ClientSideDiff(c)
		ds, zv := p4Class(c, platform.StorageClassDataset), p4Class(c, platform.StorageClassZvol)
		for _, policy := range []platform.StorageReclaimPolicy{platform.StorageReclaimRetain, platform.StorageReclaimDelete} {
			out := zfsCtl(c, "platform", "storage", "--reclaim-policy", string(policy))
			if !strings.Contains(out, p4StorageDone) {
				c.Errorf("bootyctl platform storage --reclaim-policy %s printed %q, want %q", policy, out, p4StorageDone)
			}
			nds, nzv := p4ClassState(c, policy, platform.StorageDefaultDataset)
			for _, sc := range [][2]zfslab.StorageClass{{ds, nds}, {zv, nzv}} {
				was, now := sc[0], sc[1]
				c.Logf("StorageClass %s has reclaim policy %s (uid %s, was %s)", now.Name, now.ReclaimPolicy, now.UID, was.UID)
				// A cheap sanity check: reclaimPolicy is immutable, so a
				// class with the new policy is a new object, unless it had
				// that policy before the change.
				if now.UID == was.UID {
					c.Errorf("StorageClass %s has reclaim policy %s under its old uid %s: it had that policy before the change", now.Name, now.ReclaimPolicy, now.UID)
				}
			}
			ds, zv = nds, nzv
			zfsArgoReady(c, p4AppWait, p4CSIApps...)
		}

		// The checks below start from the classes as they are once both
		// Applications have settled. p4ClassState returns as soon as the
		// classes match, and an automated sync of a stale comparison can
		// still recreate a class after that.
		p4Settled(c, &ds, &zv)

		// A sync that changes nothing keeps the classes: the democratic-csi
		// Applications apply only what is out of sync
		// (ApplyOutOfSyncOnly=true).
		for _, app := range p4CSIApps {
			p4Resync(c, app)
		}
		p4KeptClasses(c, "a sync that changed nothing", ds, zv)

		// So does a refresh: the client-side diff must find no difference
		// on an unchanged class, or selfHeal would recreate it.
		for _, app := range p4CSIApps {
			p4Refresh(c, app)
		}
		zfsArgoReady(c, p4AppWait, p4CSIApps...)
		p4KeptClasses(c, "an Argo CD refresh", ds, zv)
	})

	l.Item(t, "default-class-change", 40*time.Minute, func(c *labtest.C) {
		// Defect Z5: the chart marks only the default class, and Argo CD's
		// diff does not see an annotation that disappears, so Booty renders
		// is-default-class "true" or "false" on both classes and a switch
		// changes both. Annotations are mutable, so only the class's
		// Force=true,Replace=true makes Argo CD recreate a class instead
		// of patching it: each switch must give both classes a new uid.
		// zvol first, then back to dataset, as phase 4 set it up. Only the
		// two zfs classes are checked: local-path may be a default class
		// too.
		//
		// Worst case: 2 x (2m CLI + 10m classes + 2 x 3m Applications) =
		// 36m and 1m for the deferred restore: 37m of the 40m. The kubectl
		// reads take seconds.
		defer func() {
			if !c.Failed() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if out, err := l.Node1.Bootyctl(ctx, "platform", "storage", "--default-class", string(platform.StorageDefaultDataset)); err != nil {
				c.Logf("putting the default class back to dataset: %v\n%s", err, out)
			}
		}()
		ds, zv := p4Class(c, platform.StorageClassDataset), p4Class(c, platform.StorageClassZvol)
		for _, def := range []platform.StorageDefaultClass{platform.StorageDefaultZvol, platform.StorageDefaultDataset} {
			out := zfsCtl(c, "platform", "storage", "--default-class", string(def))
			if !strings.Contains(out, p4StorageDone) {
				c.Errorf("bootyctl platform storage --default-class %s printed %q, want %q", def, out, p4StorageDone)
			}
			nds, nzv := p4ClassState(c, platform.StorageReclaimDelete, def)
			for _, sc := range [][2]zfslab.StorageClass{{ds, nds}, {zv, nzv}} {
				was, now := sc[0], sc[1]
				v := now.Annotations[zfslab.DefaultClassAnnotation]
				c.Logf("StorageClass %s has %s %q (uid %s, was %s)", now.Name, zfslab.DefaultClassAnnotation, v, now.UID, was.UID)
				if now.UID == was.UID {
					c.Errorf("StorageClass %s has %s %q under its old uid %s: Argo CD patched it instead of recreating it", now.Name, zfslab.DefaultClassAnnotation, v, now.UID)
				}
			}
			ds, zv = nds, nzv
			zfsArgoReady(c, p4AppWait, p4CSIApps...)
			// The next switch's baseline is the classes as they are once
			// both Applications have settled, so a stale selfHeal
			// recreate cannot hide a broken Replace.
			p4Settled(c, &ds, &zv)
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
// renders for one driver (renderDemocraticCSIValues in
// pkg/platform/storage_templates.go).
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

// p4ClientSideDiff ends the item unless both democratic-csi Applications
// carry compare-options ServerSideDiff=false. Without it Argo CD diffs
// them server-side, and a reclaimPolicy change ends in a ComparisonError
// (defect Z5).
func p4ClientSideDiff(c *labtest.C) {
	for _, app := range p4CSIApps {
		var a zfslab.ArgoApp
		if err := zfsKubeJSON(c.Ctx(), c.Lab(), &a, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
			c.Fatalf("%v", err)
		}
		if got := a.Annotations[p4CompareOptions]; got != "ServerSideDiff=false" {
			c.Fatalf("Application %s has %s %q, want ServerSideDiff=false", app, p4CompareOptions, got)
		}
	}
}

// p4Class reads StorageClass class once and ends the item when it cannot.
func p4Class(c *labtest.C, class string) zfslab.StorageClass {
	var sc zfslab.StorageClass
	if err := zfsKubeJSON(c.Ctx(), c.Lab(), &sc, "get", "storageclass", class, "-o", "json"); err != nil {
		c.Fatalf("%v", err)
	}
	return sc
}

// p4Settled re-reads each class in classes once the democratic-csi
// Applications have settled: call it after zfsArgoReady. It logs a class
// that was recreated since it was last read.
func p4Settled(c *labtest.C, classes ...*zfslab.StorageClass) {
	for _, sc := range classes {
		now := p4Class(c, sc.Name)
		if now.UID != sc.UID {
			c.Logf("StorageClass %s was recreated again before its Application settled (uid %s, was %s)", now.Name, now.UID, sc.UID)
		}
		*sc = now
	}
}

// p4ClassState waits until both StorageClasses of the storage addon have
// reclaim policy policy and an explicit default-class annotation, "true"
// on the class def names and "false" on the other, and returns them. While
// they differ, the error carries the state of both democratic-csi
// Applications, whose conditions name a comparison that failed.
func p4ClassState(c *labtest.C, policy platform.StorageReclaimPolicy, def platform.StorageDefaultClass) (ds, zv zfslab.StorageClass) {
	l := c.Lab()
	want := map[string]string{
		platform.StorageClassDataset: fmt.Sprint(def == platform.StorageDefaultDataset),
		platform.StorageClassZvol:    fmt.Sprint(def == platform.StorageDefaultZvol),
	}
	what := fmt.Sprintf("StorageClasses with reclaim policy %s and default class %s", policy, def)
	zfsWait(c, what, p4ClassWait, 15*time.Second, func(ctx context.Context) error {
		var got [2]zfslab.StorageClass
		var diffs []string
		for i, class := range []string{platform.StorageClassDataset, platform.StorageClassZvol} {
			// A fresh value each poll: decoding into a used one keeps
			// annotations the class no longer has.
			var sc zfslab.StorageClass
			if err := zfsKubeJSON(ctx, l, &sc, "get", "storageclass", class, "-o", "json"); err != nil {
				diffs = append(diffs, fmt.Sprintf("StorageClass %s: %v", class, err))
				continue
			}
			got[i] = sc
			if sc.ReclaimPolicy != string(policy) {
				diffs = append(diffs, fmt.Sprintf("StorageClass %s has reclaim policy %q", class, sc.ReclaimPolicy))
			}
			if v, ok := sc.Annotations[zfslab.DefaultClassAnnotation]; !ok {
				diffs = append(diffs, fmt.Sprintf("StorageClass %s has no %s annotation, want %q", class, zfslab.DefaultClassAnnotation, want[class]))
			} else if v != want[class] {
				diffs = append(diffs, fmt.Sprintf("StorageClass %s has %s %q, want %q", class, zfslab.DefaultClassAnnotation, v, want[class]))
			}
		}
		ds, zv = got[0], got[1]
		if len(diffs) == 0 {
			return nil
		}
		for _, app := range p4CSIApps {
			var a zfslab.ArgoApp
			if err := zfsKubeJSON(ctx, l, &a, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
				diffs = append(diffs, fmt.Sprintf("Application %s: %v", app, err))
			} else if err := a.Ready(); err != nil {
				diffs = append(diffs, err.Error())
			} else {
				diffs = append(diffs, "Application "+app+" is Synced/Healthy")
			}
		}
		return errors.New(strings.Join(diffs, "; "))
	})
	return ds, zv
}

// p4KeptClasses checks that the StorageClasses in before still have their
// UIDs: what changed nothing, so Argo CD must not have recreated them. A
// new UID means Argo CD found a difference on an unchanged class.
func p4KeptClasses(c *labtest.C, what string, before ...zfslab.StorageClass) {
	for _, b := range before {
		if now := p4Class(c, b.Name); now.UID != b.UID {
			c.Errorf("%s recreated StorageClass %s (uid %s, was %s)", what, b.Name, now.UID, b.UID)
		}
	}
}

// p4Refresh asks Argo CD to compare Application app with Git again, as its
// periodic refresh or the UI's Refresh button does, and waits until the
// controller has: it removes the refresh annotation and records
// reconciledAt. Only a reconcile after the annotation counts (with 5s of
// slack, because Argo CD records reconciledAt in whole seconds).
func p4Refresh(c *labtest.C, app string) {
	l := c.Lab()
	start := time.Now().Add(-5 * time.Second)
	var reconciled time.Time
	zfsKubectl(c, "-n", "argocd", "annotate", "applications.argoproj.io", app, p4RefreshAnnotation+"=normal", "--overwrite")
	zfsWait(c, "Argo CD's refresh of Application "+app, p4RefreshWait, 5*time.Second, func(ctx context.Context) error {
		var a struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Status struct {
				ReconciledAt time.Time `json:"reconciledAt"`
			} `json:"status"`
		}
		if err := zfsKubeJSON(ctx, l, &a, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json"); err != nil {
			return err
		}
		if v, ok := a.Metadata.Annotations[p4RefreshAnnotation]; ok || !a.Status.ReconciledAt.After(start) {
			return fmt.Errorf("Argo CD has not refreshed the Application yet (refresh annotation %q, reconciled %s)", v, a.Status.ReconciledAt.Format(time.RFC3339))
		}
		reconciled = a.Status.ReconciledAt
		return nil
	})
	c.Logf("Argo CD refreshed Application %s at %s", app, reconciled.Format(time.RFC3339))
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
	zfsWait(c, "Application "+app+" idle", p4AppWait, 5*time.Second, func(ctx context.Context) error {
		a, err := p4App(ctx, l, app)
		if err != nil {
			return err
		}
		if a.Requested || a.OpPhase == "Running" || a.OpPhase == "Terminating" {
			return fmt.Errorf("operation by %q is %s", a.OpUser, a.OpPhase)
		}
		return nil
	})
	start := time.Now().Add(-5 * time.Second)
	zfsKubectl(c, "-n", "argocd", "patch", "applications.argoproj.io", app, "--type=merge", "-p", string(patch))
	var result fleetlab.App
	zfsWait(c, "the lab's sync of Application "+app, 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		a, err := p4App(ctx, l, app)
		if err != nil {
			return err
		}
		if a.Requested || a.OpUser != p4SyncUser || !a.OpStarted.After(start) {
			return fmt.Errorf("Argo CD has not finished the sync yet (last operation by %q, started %s: %s)", a.OpUser, a.OpStarted.Format(time.RFC3339), a.OpPhase)
		}
		result = a
		return nil
	})
	if result.OpPhase != "Succeeded" {
		c.Fatalf("the lab's sync of Application %s is %s: %s", app, result.OpPhase, result.OpMessage)
	}
	c.Logf("the lab's sync of Application %s succeeded", app)
}

// p4App reads Argo CD Application app.
func p4App(ctx context.Context, l *labtest.Lab, app string) (fleetlab.App, error) {
	out, err := l.Node1.Kubectl(ctx, "-n", "argocd", "get", "applications.argoproj.io", app, "-o", "json")
	if err != nil {
		return fleetlab.App{}, err
	}
	return fleetlab.ParseApp([]byte(out))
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

// p4LocalPathVolume binds p4LocalClaim on the local-path class with a pod of
// the same name on node1, checks that the volume is a directory below
// platform.LocalPathStorageDir, outside Booty's data dir, and deletes the
// claim again. The pods run LocalPathHelperImage, which the provisioner's
// helper pods pull onto node1 anyway.
func p4LocalPathVolume(c *labtest.C) {
	l := c.Lab()
	p4Apply(c, zfslab.NamespaceYAML(p4NS))
	p4Apply(c, zfslab.PVCYAML(p4NS, p4LocalClaim, p4LocalClass, ""))
	p4Apply(c, zfslab.PodYAML(p4NS, p4LocalClaim, p4LocalClaim, labenv.Node1.Name, platform.LocalPathHelperImage))
	p4PodReady(c, p4LocalClaim)
	pvc := p4Claim(c, p4LocalClaim)
	var pv zfslab.PV
	if err := zfsKubeJSON(c.Ctx(), l, &pv, "get", "pv", pvc.Spec.VolumeName, "-o", "json"); err != nil {
		c.Fatalf("%v", err)
	}
	dir, err := pv.LocalPath()
	if err != nil {
		c.Fatalf("%v", err)
	}
	c.Logf("local-path volume %s of %s/%s is %s on node1", pv.Name, p4NS, p4LocalClaim, dir)
	if !strings.HasPrefix(dir, platform.LocalPathStorageDir+"/") || strings.HasPrefix(dir, platform.DefaultDataDir+"/") {
		c.Errorf("local-path volume %s of %s/%s is %s, want a directory below %s, outside Booty's data dir %s",
			pv.Name, p4NS, p4LocalClaim, dir, platform.LocalPathStorageDir, platform.DefaultDataDir)
	}
	p4Exec(c, p4LocalClaim, "echo "+p4Marker+" > "+zfslab.PodDataDir+"/marker && sync")
	if got := strings.TrimSpace(zfsSh(c, l.Node1, "cat "+labenv.ShellQuote(path.Join(dir, "marker")))); got != p4Marker {
		c.Errorf("%s/marker on node1 = %q, want %q: PV %s does not point at the claim's directory", dir, got, p4Marker, pv.Name)
	}
	p4DeleteClaim(c, p4LocalClaim)
	zfsWait(c, dir+" removed on node1", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		out, err := l.Node1.Run(ctx, "if test -e "+labenv.ShellQuote(dir)+"; then echo present; else echo gone; fi")
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) != "gone" {
			return fmt.Errorf("%s still exists", dir)
		}
		return nil
	})
}

// p4LocalPathNotServed puts a canary volume where hosts set up before the
// local-path move keep their volumes and checks that node1's Booty serves
// none of it: /data/ answers 404 for the canary but serves a control file
// at the data dir's root, TFTP refuses the canary with the deny list, and
// the template editor rejects its name. It removes the canary and the
// control file again.
func p4LocalPathNotServed(c *labtest.C) {
	l := c.Lab()
	legacy := path.Join(platform.DefaultDataDir, config.LocalPathDir)
	vol := path.Join(legacy, p4LocalCanary)
	file := path.Join(vol, "config.yaml")
	rel := strings.TrimPrefix(file, platform.DefaultDataDir+"/")
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	secret := p4Marker + "-local-path-" + suffix
	// control is at the data dir's root, outside every tree
	// config.DeniedDataPathFor denies, so /data/ serves it.
	control := path.Join(platform.DefaultDataDir, "lab-p4-control-"+suffix+".txt")
	controlMarker := p4Marker + "-control-" + suffix
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Ctx()), 2*time.Minute)
		defer cancel()
		// rmdir keeps legacy when it holds real volumes, as on a host
		// set up before the move.
		if _, err := l.Node1.Run(ctx, "rm -rf "+labenv.ShellQuote(vol)+" "+labenv.ShellQuote(control)+" && { rmdir "+labenv.ShellQuote(legacy)+" 2>/dev/null || true; }"); err != nil {
			c.Errorf("remove the canary %s and the control file %s: %v", vol, control, err)
		}
	}()
	zfsSh(c, l.Node1, labenv.WriteFileScript(file, "booty-lab: "+secret+"\n", 0o600))
	zfsSh(c, l.Node1, labenv.WriteFileScript(control, "booty-lab: "+controlMarker+"\n", 0o644))

	controlURL, err := bootstrap.DataURL(labenv.Node1Booty, control)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if code, body := p4Get(c, controlURL, ""); code != http.StatusOK || !strings.Contains(body, controlMarker) {
		c.Fatalf("GET %s: status %d body %.300q; want 200 with %q, or the 404 below proves nothing", controlURL, code, body, controlMarker)
	}
	target, err := bootstrap.DataURL(labenv.Node1Booty, file)
	if err != nil {
		c.Fatalf("%v", err)
	}
	ok := true
	if code, body := p4Get(c, target, ""); code != http.StatusNotFound || strings.Contains(body, secret) {
		c.Errorf("GET %s: status %d, canary in the body %t; want 404", target, code, strings.Contains(body, secret))
		ok = false
	}

	p4Apply(c, zfslab.HostNetworkPodYAML(p4NS, p4TFTPPod, labenv.Node1.Name, platform.LocalPathHelperImage))
	// The delete after the TFTP reads reports a failure; this one also
	// removes the host-network pod when the item ends early.
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Ctx()), 3*time.Minute)
		defer cancel()
		_, _ = l.Node1.Kubectl(ctx, "-n", p4NS, "delete", "pod", p4TFTPPod, "--ignore-not-found", "--wait=true", "--timeout=3m")
	}()
	p4PodReady(c, p4TFTPPod)
	// pkg/tftp always serves the booty.ipxe stub, so a pass there shows
	// that the probe reaches node1's TFTP server.
	if rc, err := bootstrap.TFTPExit(p4Exec(c, p4TFTPPod, bootstrap.TFTPGetScript("127.0.0.1", "booty.ipxe"))); err != nil || rc != 0 {
		c.Fatalf("TFTP booty.ipxe on node1: exit %d, %v; want 0, or the denied read below proves nothing", rc, err)
	}
	if err := bootstrap.TFTPDenied(p4Exec(c, p4TFTPPod, bootstrap.TFTPGetScript("127.0.0.1", rel)), secret); err != nil {
		c.Errorf("TFTP %s on node1: %v", rel, err)
		ok = false
	}
	zfsKubectl(c, "-n", p4NS, "delete", "pod", p4TFTPPod, "--ignore-not-found", "--wait=true", "--timeout=3m")

	// p2AdminToken checks that bootyctl on node1 is still logged in as phase
	// 2's Dex admin (dexAdminEmail in values.json, which checkpoints keep)
	// and returns its ID token.
	editor := labenv.Node1Booty + "/config/template?name=" + url.QueryEscape(rel)
	if code, body := p4Get(c, editor, p2AdminToken(c)); code != http.StatusBadRequest || !strings.Contains(body, "not a template") || strings.Contains(body, secret) {
		c.Errorf("GET %s as the admin: status %d body %.300q, want 400 \"not a template\"", editor, code, body)
		ok = false
	}
	if ok {
		c.Logf("canary %s: /data/ 404 (control %s 200), TFTP \"is not served\", template editor 400", file, control)
	}
}

// p4Get GETs target from the lab host without following redirects, like
// `curl -s`, with token as the bearer token unless it is "". It returns the
// status and up to 1 MiB of the body.
func p4Get(c *labtest.C, target, token string) (int, string) {
	client := *c.Lab().HTTP()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(c.Ctx(), http.MethodGet, target, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		c.Fatalf("GET %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		c.Fatalf("GET %s: read the body: %v", target, err)
	}
	return resp.StatusCode, string(body)
}
