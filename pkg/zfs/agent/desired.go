package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/guard"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// CondReconciled reports desired-state reconcile of a pool or dataset.
const CondReconciled = "Reconciled"

// managed says whether desired-state reconcile may act on an object:
// objects users created, or adopted ones explicitly opted in.
func (a *Agent) managed(o metav1.ObjectMeta) bool {
	if o.Annotations[AnnotationAdopted] != "true" {
		return true
	}
	return a.ManageAdopted || o.Annotations[AnnotationManage] == "true"
}

// resolveDevice turns a vdev device entry (a path or a /dev/disk/by-id
// base name) into a path.
func resolveDevice(d string) string {
	if filepath.IsAbs(d) {
		return d
	}
	return "/dev/disk/by-id/" + d
}

func resolveVdevs(vs []zfsv1.Vdev) ([]zfsv1.Vdev, []string) {
	out := make([]zfsv1.Vdev, len(vs))
	var devs []string
	for i, v := range vs {
		v.Devices = slices.Clone(v.Devices)
		for j, d := range v.Devices {
			v.Devices[j] = resolveDevice(d)
		}
		devs = append(devs, v.Devices...)
		out[i] = v
	}
	return out, devs
}

// ReconcileDesired creates or grows the managed ZFSPools and ZFSDatasets
// of this node and syncs their mutable properties. It never destroys,
// shrinks, forces (-f) or removes vdevs; a blocking guardrail stops the
// change and is reported in the Reconciled condition.
func (a *Agent) ReconcileDesired(ctx context.Context) error {
	if a.Kube == nil {
		return nil
	}
	snap := a.Snapshot()
	if !snap.OK {
		return nil
	}
	return errors.Join(a.desiredPools(ctx, snap), a.desiredDatasets(ctx, snap))
}

func (a *Agent) setReconciled(ctx context.Context, kind, name string, gen int64, status any, conds *[]metav1.Condition, ok bool, reason, msg string) error {
	s := metav1.ConditionTrue
	if !ok {
		s = metav1.ConditionFalse
	}
	meta.SetStatusCondition(conds, metav1.Condition{Type: CondReconciled, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen})
	return a.Kube.ApplyStatus(ctx, kind, name, statusPatch(kind, name, status))
}

func (a *Agent) desiredPools(ctx context.Context, snap Snapshot) error {
	var list zfsv1.ZFSPoolList
	if err := a.Kube.List(ctx, KindPool, &list); err != nil {
		return err
	}
	pools := map[string]PoolObs{}
	for _, p := range snap.Pools {
		pools[p.Status.Name] = p
	}
	facts := a.Facts()
	var errs []error
	for i := range list.Items {
		o := &list.Items[i]
		if o.Spec.NodeName != a.Node || !a.managed(o.ObjectMeta) {
			continue
		}
		st := o.Status
		st.Conditions = slices.Clone(st.Conditions)
		ok, reason, msg := a.desiredPool(ctx, o, pools, facts)
		if err := a.setReconciled(ctx, KindPool, o.Name, o.Generation, &st, &st.Conditions, ok, reason, msg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *Agent) run(ctx context.Context, s plan.Step) error {
	a.logger().Info("desired state", "cmd", plan.Quote(s.Argv))
	_, err := a.Runner.Run(ctx, s.Argv[0], s.Argv[1:]...)
	return err
}

func (a *Agent) desiredPool(ctx context.Context, o *zfsv1.ZFSPool, pools map[string]PoolObs, f guard.Facts) (bool, string, string) {
	spec := o.Spec
	obs, exists := pools[spec.PoolName]
	if !exists {
		// A pool that is only not imported (after a reboot, or exported)
		// must not be created again over its own disks. Importing is left
		// to a pool.import job: the agent never imports on its own. A pool
		// with no spec.vdevs (adopted pools have none) gets the same hint.
		if a.importable(ctx, spec.PoolName) {
			return false, "Importable", fmt.Sprintf("pool %s is not imported, but zpool import finds it in %s; import it with a pool.import ZFSJob (bootyctl zfs job create pool.import --target ZFSPool/%s --param dir=%s --confirm %s)", spec.PoolName, ByIDDir, o.Name, ByIDDir, spec.PoolName)
		}
		if len(spec.Vdevs) == 0 {
			return false, "NotImported", "pool is not imported and spec.vdevs is empty; nothing to create"
		}
		vdevs, devs := resolveVdevs(spec.Vdevs)
		if fs := guard.PoolCreate(spec, devs, f); fs.Blocked() {
			return false, "Blocked", "guardrails: " + fs.Of(guard.Block).String()
		}
		step, err := plan.PoolCreate(spec, vdevs)
		if err != nil {
			return false, "Invalid", err.Error()
		}
		if err := a.run(ctx, step); err != nil {
			return false, "CreateFailed", err.Error()
		}
		return true, "Created", "created: " + plan.Quote(step.Argv)
	}
	// Imported: if it is exported again, look for it at once.
	a.imports.forget(spec.PoolName)
	// Expand: vdevs none of whose devices are in the pool yet.
	inPool := map[string]bool{}
	for _, v := range allLeaves(obs.Status) {
		inPool[v.Path] = true
		inPool[filepath.Base(v.Path)] = true
		if d, ok := f.Device(v.Path); ok {
			inPool[d.Path] = true
		}
	}
	// zpool status names a whole-disk vdev by its partition (-part1), so
	// also count every disk whose partitions are in the pool, under all
	// of its names (by-id aliases, /dev/<kernel>, kernel name), as the
	// service preview does (pkg/zfs/service/preview.go).
	for k, d := range f.Devices {
		if d.Pool == spec.PoolName {
			inPool[k] = true
		}
	}
	var add []zfsv1.Vdev
	var addDevs []string
	resolved, _ := resolveVdevs(spec.Vdevs)
	for _, v := range resolved {
		present := 0
		for _, d := range v.Devices {
			if inPool[d] || inPool[filepath.Base(d)] {
				present++
			}
		}
		switch {
		case present == 0:
			add = append(add, v)
			addDevs = append(addDevs, v.Devices...)
		case present < len(v.Devices):
			return false, "PartialVdev", fmt.Sprintf("vdev %v is partly in the pool; use a pool.replace or pool.raidzExpand ZFSJob", v.Devices)
		}
	}
	var done []string
	if len(add) > 0 {
		if fs := guard.PoolExpand(spec, add, addDevs, f); fs.Blocked() {
			return false, "Blocked", "guardrails: " + fs.Of(guard.Block).String()
		}
		step, err := plan.PoolAdd(spec.PoolName, add)
		if err != nil {
			return false, "Invalid", err.Error()
		}
		if err := a.run(ctx, step); err != nil {
			return false, "ExpandFailed", err.Error()
		}
		done = append(done, plan.Quote(step.Argv))
	}
	want := plan.PoolProperties(spec)
	for _, k := range plan.MutablePoolProperties {
		v, ok := want[k]
		if !ok || plan.SameValue(v, obs.List.Properties.String(k)) {
			continue
		}
		step := plan.Step{Argv: []string{"zpool", "set", k + "=" + v, spec.PoolName}}
		if err := a.run(ctx, step); err != nil {
			return false, "PropertyFailed", err.Error()
		}
		done = append(done, plan.Quote(step.Argv))
	}
	if len(done) == 0 {
		return true, "InSync", "pool matches spec"
	}
	return true, "Updated", strings.Join(done, "; ")
}

// importState remembers, per pool name, whether the last zpool import
// listing found a managed pool that is not imported.
type importState struct {
	mu   sync.Mutex
	last map[string]importCheck
}

type importCheck struct {
	at         time.Time
	importable bool
}

func (s *importState) forget(pool string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.last, pool)
}

// importable tells whether `zpool import -d ByIDDir` lists the pool. The
// listing reads the labels of every disk in ByIDDir, which wakes disks that
// are spun down, so for a pool that stays not imported (a deliberate
// export) the answer is reused for SMARTInterval. A failed listing counts
// as not found: zpool create, run without -f, still refuses disks in use.
func (a *Agent) importable(ctx context.Context, pool string) bool {
	now := a.now()
	a.imports.mu.Lock()
	c, ok := a.imports.last[pool]
	a.imports.mu.Unlock()
	if ok && now.Sub(c.at) < a.SMARTInterval {
		return c.importable
	}
	names, err := zexec.ZpoolImportable(ctx, a.Runner, ByIDDir)
	if err != nil {
		a.logger().Warn("zpool import listing failed; treating the pool as not importable until the next listing", "pool", pool, "error", err)
	}
	c = importCheck{at: now, importable: slices.Contains(names, pool)}
	a.imports.mu.Lock()
	defer a.imports.mu.Unlock()
	if a.imports.last == nil {
		a.imports.last = map[string]importCheck{}
	}
	a.imports.last[pool] = c
	return c.importable
}

func (a *Agent) desiredDatasets(ctx context.Context, snap Snapshot) error {
	var list zfsv1.ZFSDatasetList
	if err := a.Kube.List(ctx, KindDataset, &list); err != nil {
		return err
	}
	have := map[string]zexec.Dataset{}
	for _, d := range snap.Datasets {
		have[d.Name] = d
	}
	pools := map[string]bool{}
	for _, p := range snap.Pools {
		pools[p.Status.Name] = true
	}
	items := list.Items
	// Parents first.
	slices.SortFunc(items, func(x, y zfsv1.ZFSDataset) int { return strings.Compare(x.Spec.Path, y.Spec.Path) })
	var errs []error
	for i := range items {
		o := &items[i]
		if o.Spec.NodeName != a.Node || !a.managed(o.ObjectMeta) {
			continue
		}
		st := o.Status
		st.Conditions = slices.Clone(st.Conditions)
		ok, reason, msg := a.desiredDataset(ctx, o, have, pools)
		if reason == "Created" {
			have[o.Spec.Path] = zexec.Dataset{Name: o.Spec.Path}
		}
		if err := a.setReconciled(ctx, KindDataset, o.Name, o.Generation, &st, &st.Conditions, ok, reason, msg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *Agent) desiredDataset(ctx context.Context, o *zfsv1.ZFSDataset, have map[string]zexec.Dataset, pools map[string]bool) (bool, string, string) {
	spec := o.Spec
	pool, _, _ := strings.Cut(spec.Path, "/")
	if !pools[pool] {
		return false, "PoolMissing", "pool " + pool + " is not imported on " + a.Node
	}
	d, exists := have[spec.Path]
	if !exists {
		parent := filepath.Dir(spec.Path)
		if _, ok := have[parent]; !ok && parent != pool {
			return false, "ParentMissing", "parent dataset " + parent + " does not exist yet"
		}
		var jwe string
		var key *sealedKey
		if e := spec.Encryption; e != nil && e.Enabled {
			if err := plan.ValidateEncryption(*e); err != nil {
				return false, "Invalid", err.Error()
			}
			if e.KeyProvider != "raw-keyfile" {
				k, err := a.newKey(ctx, *e)
				if err != nil {
					return false, "KeyUnavailable", err.Error()
				}
				key, jwe = &k, k.jwe
			}
		}
		step, err := plan.DatasetCreate(spec, jwe)
		if err != nil {
			return false, "Invalid", err.Error()
		}
		a.logger().Info("desired state", "cmd", plan.Quote(redactJWE(step.Argv[:len(step.Argv)-1]))+" "+spec.Path)
		if step.Key != nil {
			_, err = a.keyedStep(ctx, step, spec.Path, key)
		} else {
			_, err = a.Runner.Run(ctx, step.Argv[0], step.Argv[1:]...)
		}
		if err != nil {
			return false, "CreateFailed", err.Error()
		}
		return true, "Created", "created " + spec.Path
	}
	var done []string
	for k, v := range plan.DatasetProperties(spec.Properties) {
		if slices.Contains(plan.CreateOnlyDatasetProperties, k) {
			continue
		}
		if (k == "recordsize" && spec.Type == "volume") || plan.SameValue(v, d.Properties.String(k)) {
			continue
		}
		step := plan.Step{Argv: []string{"zfs", "set", k + "=" + v, spec.Path}}
		if err := a.run(ctx, step); err != nil {
			return false, "PropertyFailed", err.Error()
		}
		done = append(done, plan.Quote(step.Argv))
	}
	slices.Sort(done)
	if len(done) == 0 {
		return true, "InSync", "dataset matches spec"
	}
	return true, "Updated", strings.Join(done, "; ")
}

// redactJWE replaces a clevis JWE property value so sealed key material
// never reaches the logs (the preview redacts it the same way).
func redactJWE(argv []string) []string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if k, _, ok := strings.Cut(a, "="); ok && strings.HasPrefix(k, plan.JWEProperty) {
			a = k + "=<clevis-jwe>"
		}
		out[i] = a
	}
	return out
}
