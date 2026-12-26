package agent

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func TestSnapshotNames(t *testing.T) {
	ts := time.Date(2026, 12, 1, 10, 30, 5, 0, time.UTC)
	n := SnapshotName(Hourly, ts)
	if n != "autosnap_2026-12-01_10:30:05_hourly" {
		t.Fatal(n)
	}
	b, got, ok := ParseSnapshotName(n)
	if !ok || b != Hourly || !got.Equal(ts) {
		t.Fatal(b, got, ok)
	}
	for _, bad := range []string{"manual", "autosnap_2026-12-01_10:30:05_bogus", "autosnap_x_hourly", "autosnap_2026-12-01_10:30:05"} {
		if _, _, ok := ParseSnapshotName(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestPeriods(t *testing.T) {
	ts := time.Date(2026, 12, 3, 10, 37, 0, 0, time.UTC) // Thursday
	cases := map[Bucket][2]time.Time{
		Frequent: {time.Date(2026, 12, 3, 10, 30, 0, 0, time.UTC), time.Date(2026, 12, 3, 10, 45, 0, 0, time.UTC)},
		Hourly:   {time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)},
		Daily:    {time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)},
		Weekly:   {time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)},
		Monthly:  {time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		Yearly:   {time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	for b, want := range cases {
		if s := periodStart(b, ts, 15*time.Minute); !s.Equal(want[0]) {
			t.Errorf("%s start %v", b, s)
		}
		if n := nextPeriod(b, ts, 15*time.Minute); !n.Equal(want[1]) {
			t.Errorf("%s next %v", b, n)
		}
	}
}

func TestSelectDatasets(t *testing.T) {
	names := []string{"tank", "tank/a", "tank/a/b", "tank/a/tmp", "tank/a/tmp/x", "tank/c", "other/a"}
	sel := zfsv1.TargetSelector{DatasetPatterns: []string{"tank/a", "*/c"}, ExcludePatterns: []string{"*/*/tmp"}}
	got := SelectDatasets(sel, true, names)
	if want := []string{"tank/a", "tank/a/b", "tank/c"}; !slices.Equal(got, want) {
		t.Errorf("recursive %v", got)
	}
	if got := SelectDatasets(sel, false, names); !slices.Equal(got, []string{"tank/a", "tank/c"}) {
		t.Errorf("flat %v", got)
	}
}

type fakeCluster struct {
	mu    sync.Mutex
	vols  []CSIVolume
	pods  map[string][]PodRef
	execs []string
	fail  string
}

func (c *fakeCluster) CSIVolumes(context.Context) ([]CSIVolume, error) { return c.vols, nil }
func (c *fakeCluster) ClaimPods(_ context.Context, ns, claim string) ([]PodRef, error) {
	return c.pods[ns+"/"+claim], nil
}
func (c *fakeCluster) Exec(_ context.Context, ns, pod, container string, argv []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cmd := ns + "/" + pod + "/" + container + ": " + strings.Join(argv, " ")
	c.execs = append(c.execs, cmd)
	if c.fail != "" && strings.Contains(cmd, c.fail) {
		return &zexec.ExitError{Cmd: cmd, Code: 1}
	}
	return nil
}
func (c *fakeCluster) NodeAddress(context.Context, string) (string, error) { return "10.0.0.2", nil }

func policyAgent(t *testing.T) (*Agent, *memKube, *zexec.FakeRunner) {
	t.Helper()
	r := zexec.NewFakeRunner()
	kube := newMemKube()
	now := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	a := &Agent{Node: "n1", Runner: r, Kube: kube, Now: func() time.Time { return now }}
	r.Set("zfs list -Hp -o name -t filesystem,volume", []byte("tank\ntank/a\ntank/a/pvc-1\ntank/b\n"), nil)
	r.Set(strings.Join(append([]string{"zfs"}, zexec.SnapshotArgs("tank/a", PropPolicy)...), " "), []byte(
		"tank/a@autosnap_2026-12-01_07:00:00_hourly\t1\t1796108400\tns/p\n"+
			"tank/a@autosnap_2026-12-01_08:00:00_hourly\t2\t1796112000\tns/p\n"+
			"tank/a@autosnap_2026-12-01_09:00:00_hourly\t3\t1796115600\tns/p\n"+
			"tank/a@autosnap_2026-12-01_06:00:00_hourly\t4\t1796104800\tns/other\n"+
			"tank/a@manual\t5\t1796104800\t-\n"+
			"tank/a@autosnap_2026-12-01_00:00:00_daily\t6\t1796083200\tns/p\n"), nil)
	r.Set(strings.Join(append([]string{"zfs"}, zexec.SnapshotArgs("tank/a/pvc-1", PropPolicy)...), " "), nil, nil)
	return a, kube, r
}

func TestPolicyCreatesAndPrunesOwnedOnly(t *testing.T) {
	a, kube, r := policyAgent(t)
	cl := &fakeCluster{
		vols: []CSIVolume{{Name: "pv1", Handle: "pvc-1", ClaimNS: "app", ClaimName: "data"}},
		pods: map[string][]PodRef{"app/data": {{Namespace: "app", Name: "db-0", Node: "n1", FirstContainer: "db", Quiesce: true}, {Namespace: "app", Name: "not-opted-in", Node: "n1", FirstContainer: "db"}, {Namespace: "app", Name: "elsewhere", Node: "n2", FirstContainer: "db", Quiesce: true}}},
	}
	a.Cluster = cl
	snapCmd := "zfs snapshot -o storage.bluefin.io:policy=ns/p tank/a@autosnap_2026-12-01_10:30:00_hourly tank/a/pvc-1@autosnap_2026-12-01_10:30:00_hourly"
	r.Set(snapCmd, nil, nil)
	r.Set("zfs snapshot -o storage.bluefin.io:policy=ns/p tank/a/pvc-1@autosnap_2026-12-01_10:30:00_daily", nil, nil)
	for _, s := range []string{"tank/a@autosnap_2026-12-01_07:00:00_hourly", "tank/a@autosnap_2026-12-01_08:00:00_hourly"} {
		r.Set("zfs destroy "+s, nil, nil)
	}
	for _, b := range []string{"tank/a@autosnap_2026-12-01_10:30:00_hourly", "tank/a/pvc-1@autosnap_2026-12-01_10:30:00_hourly", "tank/a/pvc-1@autosnap_2026-12-01_10:30:00_daily"} {
		ds, short, _ := strings.Cut(b, "@")
		r.Set("zfs bookmark "+b+" "+ds+"#"+short, nil, nil)
	}
	kube.put(KindPolicy, "ns/p", zfsv1.ZFSSnapshotPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Generation: 2},
		Spec: zfsv1.ZFSSnapshotPolicySpec{
			TargetSelector: zfsv1.TargetSelector{NodeName: "n1", DatasetPatterns: []string{"tank/a"}},
			Recursive:      true,
			Retention:      zfsv1.Retention{Hourly: 2, Daily: 1},
			UseBookmarks:   true,
			CSIQuiesce:     &zfsv1.CSIQuiesce{Enabled: true, PreHook: "sync", PostHook: "echo done"},
		},
	})
	kube.put(KindPolicy, "ns/other-node", zfsv1.ZFSSnapshotPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node", Namespace: "ns"},
		Spec:       zfsv1.ZFSSnapshotPolicySpec{TargetSelector: zfsv1.TargetSelector{NodeName: "n2", DatasetPatterns: []string{"*"}}, Retention: zfsv1.Retention{Hourly: 1}},
	})
	if err := a.ReconcilePolicies(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := r.CallsSnapshot()
	var destroyed []string
	snapAt := -1
	for i, c := range calls {
		if s, ok := strings.CutPrefix(c, "zfs destroy "); ok {
			destroyed = append(destroyed, s)
		}
		if c == snapCmd {
			snapAt = i
		}
	}
	if !slices.Equal(destroyed, []string{"tank/a@autosnap_2026-12-01_07:00:00_hourly", "tank/a@autosnap_2026-12-01_08:00:00_hourly"}) {
		t.Errorf("destroyed %v", destroyed)
	}
	if snapAt < 0 {
		t.Fatalf("no snapshot: %v", calls)
	}
	if !slices.Equal(cl.execs, []string{"app/db-0/db: sh -c sync", "app/db-0/db: sh -c echo done"}) {
		t.Errorf("hooks %v", cl.execs)
	}
	var p zfsv1.ZFSSnapshotPolicy
	if err := kube.Get(context.Background(), KindPolicy, "ns/p", &p); err != nil {
		t.Fatal(err)
	}
	st := p.Status
	if st.SnapshotsCreated != 3 || st.SnapshotsPruned != 2 || st.Datasets != 2 || st.LastRunTime == nil || st.NextRunTime == nil ||
		!st.NextRunTime.Equal(&metav1.Time{Time: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)}) {
		t.Errorf("status %+v", st)
	}
	if c := meta.FindStatusCondition(st.Conditions, CondReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("ready %+v", st.Conditions)
	}
	if c := meta.FindStatusCondition(st.Conditions, CondQuiesced); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("quiesced %+v", st.Conditions)
	}
	var other zfsv1.ZFSSnapshotPolicy
	_ = kube.Get(context.Background(), KindPolicy, "ns/other-node", &other)
	if other.Status.LastRunTime != nil {
		t.Error("ran another node's policy")
	}
}

func TestPolicyFailureCondition(t *testing.T) {
	a, kube, r := policyAgent(t)
	r.Set("zfs list -Hp -o name -t filesystem,volume", nil, &zexec.ExitError{Cmd: "zfs list", Code: 1, Stderr: "boom"})
	kube.put(KindPolicy, "ns/p", zfsv1.ZFSSnapshotPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
		Spec:       zfsv1.ZFSSnapshotPolicySpec{TargetSelector: zfsv1.TargetSelector{NodeName: "n1", DatasetPatterns: []string{"tank"}}, Retention: zfsv1.Retention{Daily: 1}},
	})
	if err := a.ReconcilePolicies(context.Background()); err == nil {
		t.Fatal("no error")
	}
	var p zfsv1.ZFSSnapshotPolicy
	_ = kube.Get(context.Background(), KindPolicy, "ns/p", &p)
	if c := meta.FindStatusCondition(p.Status.Conditions, CondReady); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "boom") {
		t.Errorf("conditions %+v", p.Status.Conditions)
	}
	if obs := a.policies.snapshot(); len(obs) != 1 || obs[0].OK || obs[0].Failures != 1 {
		t.Errorf("obs %+v", obs)
	}
}
