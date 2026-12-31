package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// memKube stores objects as JSON maps; status applies merge into status.
type memKube struct {
	mu     sync.Mutex
	objs   map[string]map[string]map[string]any
	events []map[string]any
	// secrets are keyed namespace/name.
	secrets map[string]map[string][]byte
}

func newMemKube() *memKube {
	return &memKube{objs: map[string]map[string]map[string]any{}, secrets: map[string]map[string][]byte{}}
}

func (k *memKube) Get(_ context.Context, kind, name string, dst any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	o, ok := k.objs[kind][name]
	if !ok {
		return k8s.ErrNotFound
	}
	b, _ := json.Marshal(o)
	return json.Unmarshal(b, dst)
}

func (k *memKube) List(_ context.Context, kind string, dst any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	items := []any{}
	for _, o := range k.objs[kind] {
		items = append(items, o)
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return json.Unmarshal(b, dst)
}

func roundtrip(obj any) map[string]any {
	b, _ := json.Marshal(obj)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func (k *memKube) Apply(_ context.Context, kind, name string, obj any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.objs[kind] == nil {
		k.objs[kind] = map[string]map[string]any{}
	}
	m := roundtrip(obj)
	m["metadata"].(map[string]any)["uid"] = "uid-" + name
	if old, ok := k.objs[kind][name]; ok {
		m["status"] = old["status"]
	}
	k.objs[kind][name] = m
	return nil
}

func (k *memKube) ApplyStatus(_ context.Context, kind, name string, obj any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	o, ok := k.objs[kind][name]
	if !ok {
		return k8s.ErrNotFound
	}
	o["status"] = roundtrip(obj)["status"]
	return nil
}

func (k *memKube) CreateEvent(_ context.Context, _ string, ev any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.events = append(k.events, roundtrip(ev))
	return nil
}

func (k *memKube) ListJobs(ctx context.Context, dst any) error {
	return k.List(ctx, KindJob, dst)
}

func (k *memKube) ApplyJobStatus(_ context.Context, namespace, name string, obj any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	o, ok := k.objs[KindJob][namespace+"/"+name]
	if !ok {
		return k8s.ErrNotFound
	}
	o["status"] = roundtrip(obj)["status"]
	return nil
}

func (k *memKube) ListAll(ctx context.Context, kind string, dst any) error {
	return k.List(ctx, kind, dst)
}

func (k *memKube) ApplyStatusNS(_ context.Context, kind, namespace, name string, obj any) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	o, ok := k.objs[kind][namespace+"/"+name]
	if !ok {
		return k8s.ErrNotFound
	}
	o["status"] = roundtrip(obj)["status"]
	return nil
}

func (k *memKube) GetSecret(_ context.Context, namespace, name string) (map[string][]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, ok := k.secrets[namespace+"/"+name]
	if !ok {
		return nil, k8s.ErrNotFound
	}
	return s, nil
}

// put stores obj (any typed object) under kind/key as JSON.
func (k *memKube) put(kind, key string, obj any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.objs[kind] == nil {
		k.objs[kind] = map[string]map[string]any{}
	}
	k.objs[kind][key] = roundtrip(obj)
}

func fx(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "exec", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeHost builds /dev/disk/by-id and /sys/class/block for one SATA disk
// (sda, with partition sda1) and one USB disk (sdb).
func fakeHost(t *testing.T) Host {
	root := t.TempDir()
	mk := func(p string) { _ = os.MkdirAll(filepath.Join(root, p), 0o755) }
	ln := func(target, p string) {
		mk(filepath.Dir(p))
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	wr := func(p, s string) { mk(filepath.Dir(p)); _ = os.WriteFile(filepath.Join(root, p), []byte(s), 0o644) }
	for _, d := range []string{"sda", "sda1", "sdb", "loop0"} {
		wr("/dev/"+d, "")
	}
	ln("../../sda", "/dev/disk/by-id/ata-DISK_A")
	ln("../../sda", "/dev/disk/by-id/wwn-0x5000")
	ln("../../sda1", "/dev/disk/by-id/ata-DISK_A-part1")
	ln("../../sdb", "/dev/disk/by-id/usb-Bridge_B-0:0")
	ln("../../loop0", "/dev/disk/by-id/loop-x")
	mk("/sys/devices/pci0/ata1/host0/block/sda/sda1")
	mk("/sys/devices/pci0/usb2/2-1/host1/block/sdb")
	wr("/sys/devices/pci0/ata1/host0/block/sda/size", "2048\n")
	wr("/sys/devices/pci0/ata1/host0/block/sda/sda1/partition", "1\n")
	ln("../../devices/pci0/ata1/host0/block/sda", "/sys/class/block/sda")
	ln("../../devices/pci0/ata1/host0/block/sda/sda1", "/sys/class/block/sda1")
	ln("../../devices/pci0/usb2/2-1/host1/block/sdb", "/sys/class/block/sdb")
	return Host{Root: root}
}

func TestDisks(t *testing.T) {
	h := fakeHost(t)
	ds, err := h.Disks()
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 2 {
		t.Fatalf("disks = %+v", ds)
	}
	if ds[0].ByID != "/dev/disk/by-id/ata-DISK_A" || ds[0].Bus != "sata" || ds[0].SizeBytes != 2048*512 || len(ds[0].Aliases) != 2 {
		t.Errorf("sata = %+v", ds[0])
	}
	if ds[1].Bus != "usb" || ds[1].Kernel != "sdb" {
		t.Errorf("usb = %+v", ds[1])
	}
	if k, ok := h.DiskOf("/dev/disk/by-id/ata-DISK_A-part1"); !ok || k != "sda" {
		t.Errorf("DiskOf part = %q %v", k, ok)
	}
	if _, ok := h.DiskOf("/tmp/file"); ok {
		t.Error("file vdev resolved")
	}
}

func newTestAgent(t *testing.T) (*Agent, *memKube, *zexec.FakeRunner) {
	r := zexec.NewFakeRunner()
	r.Set("zpool status -jp", fx(t, "zpool_status.json"), nil)
	r.Set("zpool list -jp", fx(t, "zpool_list.json"), nil)
	r.Set("zfs list -jp -t filesystem,volume -o "+strings.Join(datasetProps, ","), fx(t, "zfs_list.json"), nil)
	r.Set("smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A", fx(t, "smartctl_sata_smr.json"), nil)
	kube := newMemKube()
	now := time.Unix(1_800_000_000, 0)
	a := &Agent{Node: "n1", Runner: r, Host: fakeHost(t), Kube: kube, Now: func() time.Time { return now }, SMARTInterval: time.Hour}
	a.Events = &EventSink{Kube: kube, Node: "n1"}
	return a, kube, r
}

func TestReconcileAdopts(t *testing.T) {
	a, kube, r := newTestAgent(t)
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Calls {
		for _, bad := range []string{"create", "destroy", " set ", "import", "export"} {
			if strings.Contains(c, bad) {
				t.Errorf("mutating command %q", c)
			}
		}
	}
	var pool zfsv1.ZFSPool
	if err := kube.Get(ctx, KindPool, "n1-bootyfx", &pool); err != nil {
		t.Fatal(err)
	}
	if pool.Annotations[AnnotationAdopted] != "true" || pool.Spec.PoolName != "bootyfx" || pool.Status.Health != "ONLINE" || pool.Status.SizeBytes == 0 || len(pool.Status.VdevStatuses) == 0 {
		t.Errorf("pool = %+v", pool)
	}
	var ds zfsv1.ZFSDatasetList
	_ = kube.List(ctx, KindDataset, &ds)
	if len(ds.Items) != 3 { // bootyfx, bootyfx/data, bootyfx/vol (snapshot skipped)
		t.Errorf("datasets = %d", len(ds.Items))
	}
	var bd zfsv1.ZFSBlockDeviceList
	_ = kube.List(ctx, KindBlockDevice, &bd)
	if len(bd.Items) != 2 {
		t.Fatalf("block devices = %d", len(bd.Items))
	}
	for _, d := range bd.Items {
		if d.Spec.ByIDPath == "/dev/disk/by-id/ata-DISK_A" && (!d.Status.IsSMR || d.Status.BusType != "sata" || d.Status.SMARTHealth != "PASSED") {
			t.Errorf("sata status = %+v", d.Status)
		}
		if strings.Contains(d.Spec.ByIDPath, "usb") && (d.Status.BusType != "usb" || d.Status.SMARTHealth != "UNKNOWN") {
			t.Errorf("usb status = %+v", d.Status)
		}
	}
	nAdopt := len(kube.events)
	if nAdopt != 4 {
		t.Errorf("adoption events = %d", nAdopt)
	}
	// Second pass: nothing new adopted, smartctl cached.
	calls := len(r.Calls)
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(kube.events) != nAdopt {
		t.Errorf("re-adopted: %d events", len(kube.events))
	}
	for _, c := range r.Calls[calls:] {
		if strings.HasPrefix(c, "smartctl") {
			t.Errorf("smartctl not cached: %s", c)
		}
	}

	var buf bytes.Buffer
	WriteMetrics(&buf, "n1", a.Snapshot(), zexec.ARCStats{"size": 10, "c_max": 20}, true)
	for _, want := range []string{
		`booty_zfs_pool_health{node="n1",pool="bootyfx",state="ONLINE"} 1`,
		`booty_zfs_pool_capacity_percent{node="n1",pool="bootyfx"}`,
		`booty_zfs_disk_smart_passed{node="n1",device="/dev/disk/by-id/ata-DISK_A",bus="sata",pool=""} 1`,
		`booty_zfs_arc_size_bytes{node="n1"} 10`,
		`booty_zfs_reconcile_success{node="n1"} 1`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics missing %s", want)
		}
	}

	// zed event -> Event on the pool.
	n := len(kube.events)
	if err := a.HandleZEvent(ctx, zexec.ZEvent{Class: "ereport.fs.zfs.checksum", Pool: "bootyfx", Time: time.Unix(1_900_000_000, 0)}, time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	_ = a.HandleZEvent(ctx, zexec.ZEvent{Class: "sysevent.fs.zfs.history_event", Pool: "bootyfx"}, time.Time{})
	_ = a.HandleZEvent(ctx, zexec.ZEvent{Class: "ereport.fs.zfs.io", Pool: "bootyfx", Time: time.Unix(1, 0)}, time.Unix(1_800_000_000, 0))
	if len(kube.events) != n+1 {
		t.Fatalf("events = %d, want %d", len(kube.events), n+1)
	}
	ev := kube.events[n]
	if ev["reason"] != "ZFSChecksum" || ev["type"] != "Warning" || ev["involvedObject"].(map[string]any)["name"] != "n1-bootyfx" {
		t.Errorf("event = %v", ev)
	}
}

func TestReconcileMissingPool(t *testing.T) {
	a, kube, _ := newTestAgent(t)
	ctx := context.Background()
	_ = kube.Apply(ctx, KindPool, "gone", map[string]any{"metadata": map[string]any{"name": "gone"}, "spec": zfsv1.ZFSPoolSpec{NodeName: "n1", PoolName: "tank"}})
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var p zfsv1.ZFSPool
	_ = kube.Get(ctx, KindPool, "gone", &p)
	if len(p.Status.Conditions) != 1 || p.Status.Conditions[0].Reason != "NotImported" {
		t.Errorf("conds = %+v", p.Status.Conditions)
	}
}

func TestObjectName(t *testing.T) {
	if got := objectName("n1", "tank"); got != "n1-tank" {
		t.Errorf("got %s", got)
	}
	a, b := objectName("n1", "tank/A"), objectName("n1", "tank/a")
	if a == b || strings.ContainsAny(a, "/A") {
		t.Errorf("names %s %s", a, b)
	}
	if len(objectName(strings.Repeat("x", 400))) > 253 {
		t.Error("too long")
	}
}

func TestReconcileCSIVolumeRef(t *testing.T) {
	a, kube, _ := newTestAgent(t)
	a.Cluster = &fakeCluster{vols: []CSIVolume{
		{Name: "pvc-vol", Driver: "org.democratic-csi.zfs-local-zvol", Handle: "vol", ClaimNS: "ns", ClaimName: "c"},
		{Name: "pvc-other", Driver: "other.csi.example", Handle: "data", ClaimNS: "ns", ClaimName: "d"},
	}}
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var ds zfsv1.ZFSDatasetList
	_ = kube.List(ctx, KindDataset, &ds)
	got := map[string]string{}
	for _, d := range ds.Items {
		got[d.Spec.Path] = d.Status.CSIVolumeRef
	}
	if got["bootyfx/vol"] != "pvc-vol" || got["bootyfx/data"] != "" || got["bootyfx"] != "" {
		t.Errorf("csiVolumeRef = %v", got)
	}
}

func TestDemocraticCSIRefs(t *testing.T) {
	got := democraticCSIRefs([]CSIVolume{
		{Name: "pv1", Driver: "org.democratic-csi.zfs-local-dataset", Handle: "pvc-1"},
		{Name: "pv2", Driver: "org.democratic-csi.nfs", Handle: "pvc-2"},
		{Name: "pv3", Driver: "org.democratic-csi.zfs-local-zvol", Handle: ""},
	})
	if len(got) != 1 || got["pvc-1"] != "pv1" {
		t.Errorf("refs = %v", got)
	}
}
