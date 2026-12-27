package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

type fakeKube struct {
	objs    map[string]Object // kind/ns/name
	applied []Object
	created []Object
	events  []Event
	agent   func(node, path string, q url.Values) (*http.Response, error)
}

func key(k KindInfo, ns, name string) string { return k.Kind + "/" + ns + "/" + name }

func (f *fakeKube) add(o Object) {
	k, _ := KindByName(str(o, "kind"))
	md := meta(o)
	f.objs[key(k, str(md, "namespace"), str(md, "name"))] = o
}

func (f *fakeKube) List(_ context.Context, k KindInfo, ns string) ([]Object, error) {
	var out []Object
	for kk, o := range f.objs {
		if strings.HasPrefix(kk, k.Kind+"/"+ns) {
			var c Object
			_ = decode(o, &c)
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeKube) Get(_ context.Context, k KindInfo, ns, name string) (Object, error) {
	o, ok := f.objs[key(k, ns, name)]
	if !ok {
		return nil, ErrNotFound
	}
	var c Object
	_ = decode(o, &c)
	return c, nil
}

func (f *fakeKube) Apply(_ context.Context, _ KindInfo, o Object) error {
	f.applied = append(f.applied, o)
	return nil
}

func (f *fakeKube) Create(_ context.Context, _ KindInfo, o Object) error {
	f.created = append(f.created, o)
	return nil
}

func (f *fakeKube) Events(context.Context) ([]Event, error) { return f.events, nil }

func (f *fakeKube) Agent(_ context.Context, node, path string, q url.Values) (*http.Response, error) {
	return f.agent(node, path, q)
}

type fakeGit struct {
	files   map[string]bool
	commits []string
}

func (g *fakeGit) Exists(_ context.Context, p string) (bool, error) { return g.files[p], nil }
func (g *fakeGit) Commit(_ context.Context, p string, _ []byte, _ string) (string, error) {
	g.commits = append(g.commits, p)
	return "abc123", nil
}

func fixture() (*Service, *fakeKube, *fakeGit) {
	k := &fakeKube{objs: map[string]Object{}}
	k.add(Object{"apiVersion": APIVersion, "kind": "ZFSPool", "metadata": map[string]any{"name": "tank", "resourceVersion": "1"},
		"spec":   map[string]any{"nodeName": "n1", "poolName": "tank"},
		"status": map[string]any{"health": "ONLINE", "sizeBytes": 100, "allocBytes": 10}})
	k.add(Object{"apiVersion": APIVersion, "kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-data", "resourceVersion": "1",
		"labels": map[string]any{ArgoInstance: "booty-zfs"}},
		"spec": map[string]any{"nodeName": "n1", "path": "tank/data"}})
	g := &fakeGit{files: map[string]bool{}}
	return &Service{Kube: k, Git: g, GitOpsApp: "booty-zfs", ResourcesDir: "zfs/resources"}, k, g
}

func TestCreateJobConfirmation(t *testing.T) {
	s, k, _ := fixture()
	ctx := context.Background()
	req := JobRequest{Action: "pool.scrub", TargetRef: tref("ZFSPool", "tank")}
	_, err := s.CreateJob(ctx, req, "alice")
	if !errors.Is(err, ErrConfirmation) {
		t.Fatalf("want confirmation error, got %v", err)
	}
	req.Confirm = "tank"
	res, err := s.CreateJob(ctx, req, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(k.created) != 1 || res.Namespace != DefaultJobNamespace || !strings.HasPrefix(res.Name, "pool-scrub-") {
		t.Fatalf("unexpected result %+v", res)
	}
	md := meta(k.created[0])
	if md["annotations"].(map[string]any)[AnnotationRequestedBy] != "alice" {
		t.Error("requested-by missing")
	}
	if k.created[0]["spec"].(map[string]any)["nodeName"] != "n1" {
		t.Error("nodeName not defaulted from target")
	}
	if !strings.Contains(res.Preview.CLI, "zpool scrub tank") {
		t.Errorf("cli: %q", res.Preview.CLI)
	}
	// a dry run of a non-destructive action needs no confirmation
	if _, err := s.CreateJob(ctx, JobRequest{Action: "pool.scrub", TargetRef: tref("ZFSPool", "tank"), DryRun: true}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestApplyGitOps(t *testing.T) {
	s, k, g := fixture()
	ctx := context.Background()
	ds := Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-data"},
		"spec": map[string]any{"nodeName": "n1", "path": "tank/data", "properties": map[string]any{"compression": "zstd"}}}
	// managed by booty-zfs, but not in Booty's repo -> patch only
	res, err := s.Apply(ctx, ApplyRequest{Object: ds, Confirm: "tank/data"}, "bob")
	if err != nil || res.Mode != ModePatch || !strings.Contains(res.Preview.GitOps.Patch, "compression") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	g.files["zfs/resources/zfsdatasets/tank-data.yaml"] = true
	res, err = s.Apply(ctx, ApplyRequest{Object: ds, Confirm: "tank/data"}, "bob")
	if err != nil || res.Mode != ModeCommitted || len(g.commits) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(k.applied) != 0 {
		t.Error("GitOps object applied directly")
	}
	// unmanaged new pool -> applied
	pool := Object{"kind": "ZFSPool", "metadata": map[string]any{"name": "p2"}, "spec": map[string]any{"nodeName": "n1", "poolName": "p2"}}
	if _, err := s.Apply(ctx, ApplyRequest{Object: pool, Confirm: "wrong"}, ""); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("want confirmation error, got %v", err)
	}
	res, err = s.Apply(ctx, ApplyRequest{Object: pool, Confirm: "p2"}, "")
	if err != nil || res.Mode != ModeApplied || len(k.applied) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestMergePatch(t *testing.T) {
	p := MergePatch(map[string]any{"a": 1.0, "b": map[string]any{"c": 1.0, "d": 2.0}, "x": 1.0},
		map[string]any{"a": 1.0, "b": map[string]any{"c": 3.0, "d": 2.0}})
	got := YAML(p)
	if got != "b:\n    c: 3\nx: null\n" {
		t.Errorf("patch:\n%s", got)
	}
}

func TestParseMetrics(t *testing.T) {
	in := "# HELP x\nbooty_zfs_pool_health{pool=\"tank\",node=\"n\\\"1\"} 1\nother 2\nbooty_zfs_arc_size_bytes 3e+09\n"
	s, err := ParseMetrics(strings.NewReader(in), MetricsPrefix, 10)
	if err != nil || len(s) != 2 || s[0].Labels["node"] != `n"1` || s[1].Value != 3e9 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSnapshotProxyNode(t *testing.T) {
	s, k, _ := fixture()
	var gotNode, gotPath string
	k.agent = func(node, path string, q url.Values) (*http.Response, error) {
		gotNode, gotPath = node, path+"?"+q.Encode()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	}
	q := url.Values{"dataset": {"tank/data/sub"}, "evil": {"x"}}
	resp, err := s.Snapshot(context.Background(), "list", "", q)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if gotNode != "n1" || gotPath != "/api/v1/snapshots?dataset=tank%2Fdata%2Fsub" {
		t.Errorf("node=%s path=%s", gotNode, gotPath)
	}
}

func TestWatchDeltas(t *testing.T) {
	s, k, _ := fixture()
	ctx, cancel := context.WithCancel(context.Background())
	var evs []StreamEvent
	n := 0
	err := s.Watch(ctx, time.Millisecond, func(e StreamEvent) error {
		evs = append(evs, e)
		if e.Event == "ready" {
			delete(k.objs, "ZFSPool//tank")
		}
		if d, ok := e.Data.(ObjectDelta); ok && d.Type == "DELETED" {
			n++
			cancel()
		}
		return nil
	})
	if err != nil || n != 1 {
		t.Fatalf("err=%v deletes=%d events=%d", err, n, len(evs))
	}
	if evs[0].Data.(ObjectDelta).Type != "ADDED" {
		t.Error("first pass not ADDED")
	}
}

func tref(kind, name string) zfsv1.TargetRef { return zfsv1.TargetRef{Kind: kind, Name: name} }

func TestCreateJobDestructiveDryRunNeedsConfirm(t *testing.T) {
	s, k, _ := fixture()
	ctx := context.Background()
	// The agent checks spec.confirm before it stops a dry run, so Booty
	// refuses a destructive dry run without the typed confirmation itself.
	for _, confirm := range []string{"", "wrong"} {
		_, err := s.CreateJob(ctx, JobRequest{Action: "pool.export", TargetRef: tref("ZFSPool", "tank"), DryRun: true, Confirm: confirm}, "")
		var pe *PreviewError
		if !errors.Is(err, ErrConfirmation) || !errors.As(err, &pe) || !pe.Preview.Destructive || pe.Preview.ConfirmName != "tank" {
			t.Errorf("destructive dry run with confirm %q: err=%v, want %v with the preview", confirm, err, ErrConfirmation)
		}
	}
	if len(k.created) != 0 {
		t.Fatalf("created %d ZFSJobs for refused dry runs", len(k.created))
	}
	res, err := s.CreateJob(ctx, JobRequest{Action: "pool.export", TargetRef: tref("ZFSPool", "tank"), DryRun: true, Confirm: "tank"}, "")
	if err != nil {
		t.Fatal(err)
	}
	spec := res.Job["spec"].(map[string]any)
	if spec["dryRun"] != true || spec["confirm"] != "tank" {
		t.Errorf("spec = %v, want dryRun true and confirm tank for the agent's check", spec)
	}
}
