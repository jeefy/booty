package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	osexec "os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// Condition types the agent maintains.
const (
	CondReady          = "Ready"
	CondAdopted        = "Adopted"
	CondPresent        = "Present"
	CondSMARTAvailable = "SMARTAvailable"
)

// datasetProps are the properties `zfs list` is asked for: status fields
// plus the managed properties whose inheritance is reported.
var datasetProps = []string{
	"name", "type", "used", "referenced", "usedbysnapshots", "usedbychildren",
	"compressratio", "encryptionroot", "keystatus", "volsize",
	"compression", "recordsize", "volblocksize", "atime", "sync", "copies",
	"dedup", "direct", "quota", "refquota", "reservation",
}

// managedProps are DatasetProperties' ZFS names.
var managedProps = []string{"compression", "recordsize", "volblocksize", "atime", "sync", "copies", "dedup", "direct", "quota", "refquota", "reservation"}

// Agent discovers and reports one node's ZFS state, runs ZFSJobs and
// reconciles user-created ZFSPool/ZFSDataset objects. It never destroys
// data implicitly: pools and datasets are only created or grown, never
// removed, and destructive jobs need typed confirmation.
type Agent struct {
	Node   string
	Runner zexec.Runner
	Host   Host
	Kube   Kube
	Log    *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
	// SMARTInterval is how often each disk's SMART data is refreshed
	// (smartctl -n standby, so sleeping disks are not woken). It also
	// spaces out the zpool import listings for a managed pool that stays
	// not imported, which do read every disk.
	SMARTInterval time.Duration
	// DatasetExclude skips matching dataset names from adoption.
	DatasetExclude *regexp.Regexp
	// MaxDatasets caps how many datasets are adopted per node (0: no cap).
	MaxDatasets int
	// Events receives Kubernetes Events (adoption, zed); may be nil.
	Events *EventSink
	// Namespace holds key Secrets (default DefaultNamespace).
	Namespace string
	// PollInterval is how often a running job's progress is refreshed
	// (default 10s).
	PollInterval time.Duration
	// ManageAdopted lets desired-state reconcile act on adopted objects
	// too (otherwise only objects users created are reconciled).
	ManageAdopted bool

	// Cluster is core-API access for CSI quiesce hooks and replication
	// target node addresses; may be nil.
	Cluster Cluster

	// SSHCommand is the ssh client run on the host for replication
	// (default "ssh").
	SSHCommand string
	// SSHDir is the host directory where replication keys are staged
	// (default DefaultSSHDir).
	SSHDir string

	jobs     jobState
	policies policyState
	repl     replState
	imports  importState

	// smartMissing warns once that the host has no smartctl.
	smartMissing sync.Once

	mu          sync.Mutex
	smart       map[string]smartEntry
	smartLogged map[string]bool
	snap        Snapshot
	refs        objectRefs
}

type smartEntry struct {
	info *zexec.SMARTInfo
	err  error
	at   time.Time
}

// objectRef identifies a Kubernetes object for Events.
type objectRef struct {
	Kind string
	Name string
	UID  string
}

type objectRefs struct {
	pools map[string]objectRef // pool name
	disks map[string]objectRef // kernel name
}

// PoolObs is one pool as last observed.
type PoolObs struct {
	Status zexec.PoolStatus
	List   zexec.PoolList
}

// DiskObs is one disk as last observed.
type DiskObs struct {
	Disk  Disk
	Bus   string
	SMART *zexec.SMARTInfo
	// SMARTNotInstalled is set when the last smartctl run failed because
	// the host has no smartctl.
	SMARTNotInstalled bool
	Pool              string
}

// Snapshot is the last reconcile's observations, for /metrics.
type Snapshot struct {
	At       time.Time
	Pools    []PoolObs
	Disks    []DiskObs
	Datasets []zexec.Dataset
	// Errors counts failures per stage (zpool, zfs, disks, kube) in the
	// last reconcile.
	Errors map[string]int
	// OK is false when the last reconcile failed outright.
	OK bool
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Snapshot returns the last observations.
func (a *Agent) Snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap
}

func (a *Agent) poolRef(pool string) (objectRef, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.refs.pools[pool]
	return r, ok
}

func (a *Agent) diskRef(kernel string) (objectRef, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.refs.disks[kernel]
	return r, ok
}

// Reconcile observes the host once and brings the objects' status in line.
// Kubernetes errors are counted, logged and returned joined; host
// observation errors leave the affected objects untouched.
func (a *Agent) Reconcile(ctx context.Context) error {
	now := a.now()
	snap := Snapshot{At: now, Errors: map[string]int{}}
	var errs []error
	fail := func(stage string, err error) {
		snap.Errors[stage]++
		errs = append(errs, fmt.Errorf("%s: %w", stage, err))
	}

	disks, err := a.Host.Disks()
	if err != nil {
		fail("disks", err)
	}
	statuses, serr := zexec.ZpoolStatus(ctx, a.Runner)
	lists, lerr := zexec.ZpoolList(ctx, a.Runner)
	poolsOK := serr == nil && lerr == nil
	if !poolsOK {
		fail("zpool", errors.Join(serr, lerr))
	}
	var datasets []zexec.Dataset
	datasetsOK := false
	if poolsOK && len(lists) > 0 {
		datasets, err = zexec.ZfsList(ctx, a.Runner, "-t", "filesystem,volume", "-o", strings.Join(datasetProps, ","))
		if err != nil {
			fail("zfs", err)
		} else {
			datasetsOK = true
			kept := datasets[:0]
			for _, d := range datasets {
				if d.Type != "SNAPSHOT" && !strings.Contains(d.Name, "@") {
					kept = append(kept, d)
				}
			}
			datasets = kept
		}
	} else if poolsOK {
		datasetsOK = true
	}

	byName := map[string]zexec.PoolList{}
	for _, l := range lists {
		byName[l.Name] = l
	}
	for _, s := range statuses {
		snap.Pools = append(snap.Pools, PoolObs{Status: s, List: byName[s.Name]})
	}
	diskPool := a.diskPools(statuses)
	for _, d := range disks {
		info, smartErr := a.refreshSMART(ctx, d, now)
		bus := d.Bus
		if bus == "" && info != nil {
			bus = info.Bus
		}
		if bus == "" {
			bus = "unknown"
		}
		snap.Disks = append(snap.Disks, DiskObs{Disk: d, Bus: bus, SMART: info, SMARTNotInstalled: smartctlMissing(smartErr), Pool: diskPool[d.Kernel]})
	}
	snap.Datasets = datasets

	refs := objectRefs{pools: map[string]objectRef{}, disks: map[string]objectRef{}}
	if a.Kube != nil {
		if err := a.reconcileDisks(ctx, snap.Disks, refs.disks, now); err != nil {
			fail("kube", err)
		}
		if poolsOK {
			if err := a.reconcilePools(ctx, snap.Pools, datasets, refs.pools, now); err != nil {
				fail("kube", err)
			}
		}
		if poolsOK && datasetsOK {
			if err := a.reconcileDatasets(ctx, datasets, refs.pools, a.csiVolumeRefs(ctx)); err != nil {
				fail("kube", err)
			}
		}
	}
	snap.OK = len(errs) == 0
	a.mu.Lock()
	a.snap = snap
	a.refs = refs
	a.mu.Unlock()
	return errors.Join(errs...)
}

// diskPools maps whole-disk kernel names to the pool any of their
// partitions belongs to.
func (a *Agent) diskPools(pools []zexec.PoolStatus) map[string]string {
	out := map[string]string{}
	for _, p := range pools {
		for _, v := range allLeaves(p) {
			if k, ok := a.Host.DiskOf(v.Path); ok {
				out[k] = p.Name
			}
		}
	}
	return out
}

func allLeaves(p zexec.PoolStatus) []zexec.Vdev {
	out := p.Root.Leaves()
	for _, group := range [][]zexec.Vdev{p.Logs, p.Special, p.Dedup, p.L2Cache, p.Spares} {
		for _, v := range group {
			out = append(out, v.Leaves()...)
		}
	}
	return out
}

// refreshSMART returns the disk's SMART data, read at most once per
// SMARTInterval, and the error of the last smartctl run.
func (a *Agent) refreshSMART(ctx context.Context, d Disk, now time.Time) (*zexec.SMARTInfo, error) {
	a.mu.Lock()
	if a.smart == nil {
		a.smart = map[string]smartEntry{}
	}
	e, ok := a.smart[d.ByID]
	a.mu.Unlock()
	if ok && now.Sub(e.at) < a.SMARTInterval {
		return e.info, e.err
	}
	info, err := zexec.SmartctlWith(ctx, a.Runner, d.ByID, "-n", "standby")
	if err != nil {
		if smartctlMissing(err) {
			a.smartMissing.Do(func() {
				a.logger().Warn("smartctl is not installed on the host: disks report no SMART data (SMARTAvailable False, reason NotInstalled)", "device", d.ByID, "error", err)
			})
		} else {
			a.mu.Lock()
			first := !a.smartLogged[d.ByID]
			if a.smartLogged == nil {
				a.smartLogged = map[string]bool{}
			}
			a.smartLogged[d.ByID] = true
			a.mu.Unlock()
			if first {
				msg := "smartctl failed; the disk reports no SMART data until it succeeds"
				if e.info != nil {
					msg = "smartctl failed; the disk keeps its last SMART reading until it succeeds"
				}
				a.logger().Info(msg, "device", d.ByID, "error", err)
			} else {
				a.logger().Debug("smartctl", "device", d.ByID, "error", err)
			}
		}
		// Keep the last good reading (the disk may just be asleep).
		info = e.info
	}
	a.mu.Lock()
	a.smart[d.ByID] = smartEntry{info: info, err: err, at: now}
	a.mu.Unlock()
	return info, err
}

// smartctlMissing tells whether a smartctl run failed because the host has
// no smartctl: os/exec found no smartctl on PATH, or env (under the
// chroot) or nsenter could not execute it and exited 127.
func smartctlMissing(err error) bool {
	var xe *osexec.Error
	if errors.As(err, &xe) {
		return path.Base(xe.Name) == "smartctl" && errors.Is(xe.Err, osexec.ErrNotFound)
	}
	var ee *zexec.ExitError
	return errors.As(err, &ee) && ee.Code == 127 && strings.Contains(ee.Stderr, "smartctl") && strings.Contains(ee.Stderr, "No such file")
}

func (a *Agent) logger() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// ---------------------------------------------------------------------------
// ZFSBlockDevice

func (a *Agent) reconcileDisks(ctx context.Context, disks []DiskObs, refs map[string]objectRef, now time.Time) error {
	var list zfsv1.ZFSBlockDeviceList
	if err := a.Kube.List(ctx, KindBlockDevice, &list); err != nil {
		return err
	}
	existing := map[string]*zfsv1.ZFSBlockDevice{}
	for i := range list.Items {
		o := &list.Items[i]
		if o.Spec.NodeName == a.Node {
			existing[o.Spec.ByIDPath] = o
		}
	}
	var errs []error
	seen := map[string]bool{}
	for _, d := range disks {
		serial, wwn := d.Disk.Serial, d.Disk.WWN
		if d.SMART != nil {
			serial, wwn = cmp.Or(d.SMART.Serial, serial), cmp.Or(d.SMART.WWN, wwn)
		}
		obj := findDisk(existing, d.Disk)
		if obj == nil {
			name := objectName(a.Node, filepath.Base(d.Disk.ByID))
			spec := zfsv1.ZFSBlockDeviceSpec{NodeName: a.Node, ByIDPath: d.Disk.ByID, WWN: wwn, Serial: serial}
			o, err := a.adopt(ctx, KindBlockDevice, name, spec, false)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			obj = &zfsv1.ZFSBlockDevice{ObjectMeta: o}
			obj.Spec = spec
		} else if err := a.backfillIdentity(ctx, obj, serial, wwn); err != nil {
			errs = append(errs, err)
		}
		seen[obj.Name] = true
		refs[d.Disk.Kernel] = objectRef{Kind: KindBlockDevice, Name: obj.Name, UID: string(obj.UID)}
		st := blockDeviceStatus(d, obj.Status.Conditions, now)
		if err := a.Kube.ApplyStatus(ctx, KindBlockDevice, obj.Name, statusPatch(KindBlockDevice, obj.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	for _, o := range existing {
		if seen[o.Name] {
			continue
		}
		st := o.Status
		st.Conditions = append([]metav1.Condition(nil), st.Conditions...)
		if c := meta.FindStatusCondition(st.Conditions, CondPresent); c != nil && c.Status == metav1.ConditionFalse {
			continue
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondPresent, Status: metav1.ConditionFalse, Reason: "NotFound", Message: o.Spec.ByIDPath + " is not on the node"})
		if err := a.Kube.ApplyStatus(ctx, KindBlockDevice, o.Name, statusPatch(KindBlockDevice, o.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// backfillIdentity fills an existing object's empty spec.serial and
// spec.wwn, e.g. when the disk was asleep or smartctl was missing at
// adoption. A value already set is never overwritten: the first writer
// wins, so a disk's identity stays stable even when its sources disagree.
// The apply repeats the adoption's metadata and identity fields, which the
// agent's field manager owns, and nothing else.
func (a *Agent) backfillIdentity(ctx context.Context, obj *zfsv1.ZFSBlockDevice, serial, wwn string) error {
	spec := zfsv1.ZFSBlockDeviceSpec{NodeName: obj.Spec.NodeName, ByIDPath: obj.Spec.ByIDPath, Serial: obj.Spec.Serial, WWN: obj.Spec.WWN}
	if (spec.Serial != "" || serial == "") && (spec.WWN != "" || wwn == "") {
		return nil
	}
	spec.Serial, spec.WWN = cmp.Or(spec.Serial, serial), cmp.Or(spec.WWN, wwn)
	if _, err := a.adopt(ctx, KindBlockDevice, obj.Name, spec, false); err != nil {
		return err
	}
	obj.Spec.Serial, obj.Spec.WWN = spec.Serial, spec.WWN
	return nil
}

// findDisk matches an existing object by any of the disk's by-id aliases,
// so an object created against a WWN link still matches.
func findDisk(existing map[string]*zfsv1.ZFSBlockDevice, d Disk) *zfsv1.ZFSBlockDevice {
	for _, alias := range d.Aliases {
		if o, ok := existing[alias]; ok {
			return o
		}
	}
	return nil
}

func blockDeviceStatus(d DiskObs, conds []metav1.Condition, now time.Time) zfsv1.ZFSBlockDeviceStatus {
	t := metav1.NewTime(now.UTC().Truncate(time.Second))
	st := zfsv1.ZFSBlockDeviceStatus{
		BusType:        zfsv1.BusType(d.Bus),
		CapacityBytes:  d.Disk.SizeBytes,
		SMARTHealth:    "UNKNOWN",
		Model:          d.Disk.Model,
		PoolAssignment: d.Pool,
		LastUpdated:    &t,
		Conditions:     append([]metav1.Condition(nil), conds...),
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondPresent, Status: metav1.ConditionTrue, Reason: "Discovered", Message: d.Disk.Kernel})
	s := d.SMART
	if s == nil && d.SMARTNotInstalled {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondSMARTAvailable, Status: metav1.ConditionFalse, Reason: "NotInstalled", Message: "smartctl is not installed on the host"})
		return st
	}
	if s == nil {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondSMARTAvailable, Status: metav1.ConditionFalse, Reason: "NoData", Message: "smartctl returned no data (unsupported bridge, or the disk was asleep)"})
		return st
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondSMARTAvailable, Status: metav1.ConditionTrue, Reason: "Read", Message: s.Protocol})
	st.IsSMR = s.SMR
	st.Model = cmp.Or(s.Model, st.Model)
	st.Firmware = s.Firmware
	if s.CapacityBytes > 0 {
		st.CapacityBytes = s.CapacityBytes
	}
	if s.TempC != nil {
		v := int32(*s.TempC)
		st.TempC = &v
	}
	if s.NVMeWearPct != nil {
		v := int32(*s.NVMeWearPct)
		st.NVMeWearPct = &v
	}
	st.TBWBytes = s.NVMeWrittenBytes
	if s.Passed != nil {
		st.SMARTHealth = "FAILED"
		if *s.Passed {
			st.SMARTHealth = "PASSED"
		}
	}
	return st
}

// adopt creates an object for something found on the host. Only metadata
// and spec identity fields are written, once; users own the rest.
func (a *Agent) adopt(ctx context.Context, kind, name string, spec any, markAdopted bool) (metav1.ObjectMeta, error) {
	md := map[string]any{"name": name, "labels": map[string]string{LabelNode: a.Node}}
	if markAdopted {
		md["annotations"] = map[string]string{AnnotationAdopted: "true"}
	}
	obj := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": md, "spec": spec}
	if err := a.Kube.Apply(ctx, kind, name, obj); err != nil {
		return metav1.ObjectMeta{}, err
	}
	var got struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := a.Kube.Get(ctx, kind, name, &got); err != nil && !k8s.IsNotFound(err) {
		return metav1.ObjectMeta{}, err
	}
	if got.Metadata.Name == "" {
		got.Metadata.Name = name
	}
	if markAdopted {
		a.Events.Emit(ctx, objectRef{Kind: kind, Name: name, UID: string(got.Metadata.UID)}, "Normal", "Adopted", fmt.Sprintf("adopted existing %s from node %s", strings.TrimPrefix(kind, "ZFS"), a.Node))
	}
	return got.Metadata, nil
}

// ---------------------------------------------------------------------------
// ZFSPool

func (a *Agent) reconcilePools(ctx context.Context, pools []PoolObs, datasets []zexec.Dataset, refs map[string]objectRef, now time.Time) error {
	var list zfsv1.ZFSPoolList
	if err := a.Kube.List(ctx, KindPool, &list); err != nil {
		return err
	}
	existing := map[string]*zfsv1.ZFSPool{}
	for i := range list.Items {
		o := &list.Items[i]
		if o.Spec.NodeName == a.Node {
			existing[o.Spec.PoolName] = o
		}
	}
	rootDS := map[string]zexec.Dataset{}
	for _, d := range datasets {
		if d.Name == d.Pool {
			rootDS[d.Name] = d
		}
	}
	var errs []error
	for _, p := range pools {
		name := p.Status.Name
		obj := existing[name]
		delete(existing, name)
		if obj == nil {
			spec := zfsv1.ZFSPoolSpec{NodeName: a.Node, PoolName: name}
			md, err := a.adopt(ctx, KindPool, objectName(a.Node, name), spec, true)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			obj = &zfsv1.ZFSPool{ObjectMeta: md, Spec: spec}
			if obj.Annotations == nil {
				obj.Annotations = map[string]string{AnnotationAdopted: "true"}
			}
		}
		refs[name] = objectRef{Kind: KindPool, Name: obj.Name, UID: string(obj.UID)}
		st := poolStatus(p, rootDS[name], obj, now)
		if err := a.Kube.ApplyStatus(ctx, KindPool, obj.Name, statusPatch(KindPool, obj.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	// Objects for pools that are not imported here get a condition; a
	// managed pool with vdevs is created by ReconcileDesired, unless zpool
	// import lists it: then ReconcileDesired reports it Importable.
	for _, o := range existing {
		st := o.Status
		st.Conditions = append([]metav1.Condition(nil), st.Conditions...)
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "NotImported", Message: "pool " + o.Spec.PoolName + " is not imported on " + a.Node + "; see the Reconciled condition", ObservedGeneration: o.Generation})
		st.ObservedGeneration = o.Generation
		if err := a.Kube.ApplyStatus(ctx, KindPool, o.Name, statusPatch(KindPool, o.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func poolStatus(p PoolObs, root zexec.Dataset, obj *zfsv1.ZFSPool, now time.Time) zfsv1.ZFSPoolStatus {
	props := p.List.Properties
	health := p.List.Health()
	if health == "" {
		health = p.Status.State
	}
	st := zfsv1.ZFSPoolStatus{
		Health:             zfsv1.PoolHealth(health),
		DedupRatio:         props.String("dedupratio"),
		CompressRatio:      root.Properties.String("compressratio"),
		ObservedGeneration: obj.Generation,
		Conditions:         append([]metav1.Condition(nil), obj.Status.Conditions...),
	}
	st.SizeBytes, _ = props.Int("size")
	st.AllocBytes, _ = props.Int("allocated")
	st.FreeBytes, _ = props.Int("free")
	if f, ok := props.Int("fragmentation"); ok {
		v := int32(f)
		st.FragPct = &v
	}
	if s := p.Status.Scan; s.Active() {
		as := &zfsv1.ActiveScan{Type: strings.ToLower(s.Function), Pct: fmt.Sprintf("%.2f", s.Pct()), RepairedBytes: s.Processed.V}
		if eta, ok := s.ETA(now); ok {
			secs := int64(eta / time.Second)
			as.ETASeconds = &secs
		}
		st.ActiveScan = as
	}
	st.VdevStatuses = vdevStatuses(p.Status)
	if health == "ONLINE" {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionTrue, Reason: "Online", Message: "pool is ONLINE", ObservedGeneration: obj.Generation})
	} else {
		msg := "pool is " + health
		if p.Status.Status != "" {
			msg += ": " + p.Status.Status
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: titleCase(health), Message: msg, ObservedGeneration: obj.Generation})
	}
	setAdopted(&st.Conditions, obj.Annotations, obj.Generation)
	return st
}

func setAdopted(conds *[]metav1.Condition, ann map[string]string, gen int64) {
	if ann[AnnotationAdopted] == "true" {
		meta.SetStatusCondition(conds, metav1.Condition{Type: CondAdopted, Status: metav1.ConditionTrue, Reason: "Discovered", Message: "found on the node and adopted; the agent reports status only", ObservedGeneration: gen})
	}
}

func titleCase(s string) string {
	if s == "" {
		return "Unknown"
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

func vdevStatuses(p zexec.PoolStatus) []zfsv1.VdevStatus {
	var out []zfsv1.VdevStatus
	var walk func(v zexec.Vdev, class string)
	walk = func(v zexec.Vdev, class string) {
		if v.Class != "" {
			class = v.Class
		}
		out = append(out, zfsv1.VdevStatus{Name: v.Name, Class: class, Type: v.Type, State: v.State, Read: v.ReadErrors.V, Write: v.WriteErrs.V, Cksum: v.CksumErrs.V})
		for _, c := range v.Children {
			walk(c, class)
		}
	}
	for _, c := range p.Root.Children {
		walk(c, "normal")
	}
	for _, g := range []struct {
		class string
		vs    []zexec.Vdev
	}{{"log", p.Logs}, {"special", p.Special}, {"dedup", p.Dedup}, {"l2cache", p.L2Cache}, {"spare", p.Spares}} {
		for _, v := range g.vs {
			walk(v, g.class)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// ZFSDataset

func (a *Agent) reconcileDatasets(ctx context.Context, datasets []zexec.Dataset, pools map[string]objectRef, csiRefs map[string]string) error {
	var list zfsv1.ZFSDatasetList
	if err := a.Kube.List(ctx, KindDataset, &list); err != nil {
		return err
	}
	existing := map[string]*zfsv1.ZFSDataset{}
	for i := range list.Items {
		o := &list.Items[i]
		if o.Spec.NodeName == a.Node {
			existing[o.Spec.Path] = o
		}
	}
	sort.Slice(datasets, func(i, j int) bool { return datasets[i].Name < datasets[j].Name })
	var errs []error
	adopted := 0
	for _, d := range datasets {
		obj := existing[d.Name]
		delete(existing, d.Name)
		if obj == nil {
			if a.DatasetExclude != nil && a.DatasetExclude.MatchString(d.Name) {
				continue
			}
			pool, ok := pools[d.Pool]
			if !ok {
				continue
			}
			if a.MaxDatasets > 0 && adopted >= a.MaxDatasets {
				continue
			}
			spec := zfsv1.ZFSDatasetSpec{NodeName: a.Node, PoolRef: pool.Name, Path: d.Name, Type: "filesystem"}
			if d.Type == "VOLUME" {
				spec.Type = "volume"
				if n, ok := d.Properties.Int("volsize"); ok {
					spec.VolSize = resource.NewQuantity(n, resource.BinarySI)
				}
			}
			md, err := a.adopt(ctx, KindDataset, objectName(a.Node, d.Name), spec, true)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			adopted++
			obj = &zfsv1.ZFSDataset{ObjectMeta: md, Spec: spec}
			if obj.Annotations == nil {
				obj.Annotations = map[string]string{AnnotationAdopted: "true"}
			}
		}
		st := datasetStatus(d, obj)
		st.CSIVolumeRef = csiRefs[path.Base(d.Name)]
		if err := a.Kube.ApplyStatus(ctx, KindDataset, obj.Name, statusPatch(KindDataset, obj.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	for _, o := range existing {
		st := o.Status
		st.Conditions = append([]metav1.Condition(nil), st.Conditions...)
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "NotFound", Message: "dataset " + o.Spec.Path + " does not exist on " + a.Node + "; see the Reconciled condition", ObservedGeneration: o.Generation})
		st.ObservedGeneration = o.Generation
		if err := a.Kube.ApplyStatus(ctx, KindDataset, o.Name, statusPatch(KindDataset, o.Name, st)); err != nil {
			errs = append(errs, err)
		}
	}
	if a.MaxDatasets > 0 && adopted >= a.MaxDatasets {
		a.logger().Warn("dataset adoption cap reached; raise --max-datasets or set --dataset-exclude", "cap", a.MaxDatasets)
	}
	return errors.Join(errs...)
}

// democraticCSIDriverPrefix matches the CSIDriver names Booty's storage
// addon registers (org.democratic-csi.zfs-local-dataset / -zvol).
const democraticCSIDriverPrefix = "org.democratic-csi.zfs-local-"

// csiVolumeRefs maps volume handles of democratic-csi zfs-local PVs to the
// PV name. democratic-csi names each volume's dataset/zvol
// <parentDataset>/<volume handle>, so a dataset's last path component keys
// the lookup. Lookup failures only leave csiVolumeRef empty.
func (a *Agent) csiVolumeRefs(ctx context.Context) map[string]string {
	if a.Cluster == nil {
		return nil
	}
	vols, err := a.Cluster.CSIVolumes(ctx)
	if err != nil {
		a.logger().Warn("listing CSI volumes for csiVolumeRef", "err", err)
		return nil
	}
	return democraticCSIRefs(vols)
}

func democraticCSIRefs(vols []CSIVolume) map[string]string {
	out := map[string]string{}
	for _, v := range vols {
		h := path.Base(strings.Trim(v.Handle, "/"))
		if !strings.HasPrefix(v.Driver, democraticCSIDriverPrefix) || h == "" || h == "." {
			continue
		}
		out[h] = v.Name
	}
	return out
}

func datasetStatus(d zexec.Dataset, obj *zfsv1.ZFSDataset) zfsv1.ZFSDatasetStatus {
	p := d.Properties
	st := zfsv1.ZFSDatasetStatus{
		CompressRatio:      p.String("compressratio"),
		ObservedGeneration: obj.Generation,
		Conditions:         append([]metav1.Condition(nil), obj.Status.Conditions...),
	}
	st.UsedBytes, _ = p.Int("used")
	st.ReferencedBytes, _ = p.Int("referenced")
	st.UsedBySnapshotsBytes, _ = p.Int("usedbysnapshots")
	st.UsedByChildrenBytes, _ = p.Int("usedbychildren")
	if er := p.String("encryptionroot"); er != "-" {
		st.EncryptionRoot = er
	}
	switch ks := p.String("keystatus"); ks {
	case "available", "unavailable":
		st.KeyStatus = ks
	default:
		st.KeyStatus = "none"
	}
	for _, name := range managedProps {
		if pr, ok := p[name]; ok && pr.Source.Type == "INHERITED" && pr.Source.Data != "" && pr.Source.Data != "-" {
			if st.InheritedProperties == nil {
				st.InheritedProperties = map[string]string{}
			}
			st.InheritedProperties[name] = pr.Source.Data
		}
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionTrue, Reason: "Exists", Message: "dataset exists", ObservedGeneration: obj.Generation})
	setAdopted(&st.Conditions, obj.Annotations, obj.Generation)
	return st
}
