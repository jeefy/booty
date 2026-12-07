package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/zfs/agent"
	"github.com/jeefy/booty/pkg/zfs/service"
)

type zfsFakeKube struct{ created []service.Object }

var zfsTestPool = service.Object{"apiVersion": service.APIVersion, "kind": "ZFSPool",
	"metadata": map[string]any{"name": "tank", "resourceVersion": "1"},
	"spec":     map[string]any{"nodeName": "n1", "poolName": "tank"},
	"status":   map[string]any{"health": "ONLINE"}}

func cp(o service.Object) service.Object {
	var c service.Object
	b, _ := json.Marshal(o)
	_ = json.Unmarshal(b, &c)
	return c
}

func (f *zfsFakeKube) List(_ context.Context, k service.KindInfo, _ string) ([]service.Object, error) {
	if k.Kind == "ZFSPool" {
		return []service.Object{cp(zfsTestPool)}, nil
	}
	return nil, nil
}
func (f *zfsFakeKube) Get(_ context.Context, k service.KindInfo, _, name string) (service.Object, error) {
	if k.Kind == "ZFSPool" && name == "tank" {
		return cp(zfsTestPool), nil
	}
	return nil, service.ErrNotFound
}
func (f *zfsFakeKube) Apply(context.Context, service.KindInfo, service.Object) error { return nil }
func (f *zfsFakeKube) Create(_ context.Context, _ service.KindInfo, o service.Object) error {
	f.created = append(f.created, o)
	return nil
}
func (f *zfsFakeKube) Events(context.Context) ([]service.Event, error) { return nil, nil }
func (f *zfsFakeKube) Agent(context.Context, string, string, url.Values) (*http.Response, error) {
	return nil, service.ErrNoAgent
}

func zfsTestServer() (*Server, *zfsFakeKube) {
	k := &zfsFakeKube{}
	return &Server{zfsSvc: &service.Service{Kube: k}}, k
}

func TestZFSAPIListGetJob(t *testing.T) {
	s, k := zfsTestServer()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleZFS(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	if w := do("GET", "/api/zfs/pools", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"tank"`) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/zfs/pools/tank", ""); w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/zfs/pools/nope", ""); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
	if w := do("GET", "/api/zfs/bogus", ""); w.Code != 404 {
		t.Fatalf("bogus: %d", w.Code)
	}
	job := `{"action":"pool.scrub","targetRef":{"kind":"ZFSPool","name":"tank"}`
	if w := do("POST", "/api/zfs/jobs", job+`}`); w.Code != 422 || !strings.Contains(w.Body.String(), "confirmName") {
		t.Fatalf("unconfirmed: %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/zfs/jobs", job+`,"confirm":"tank"}`); w.Code != 201 || len(k.created) != 1 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/zfs/preview", `{"object":{"kind":"ZFSJob","spec":{"action":"pool.scrub","targetRef":{"kind":"ZFSPool","name":"tank"}}}}`); w.Code != 200 || !strings.Contains(w.Body.String(), "zpool scrub tank") {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/zfs/metrics?node=n1", ""); w.Code != 503 {
		t.Fatalf("metrics: %d", w.Code)
	}
}

func TestZFSAPIStream(t *testing.T) {
	s, _ := zfsTestServer()
	old := zfsStreamInterval
	zfsStreamInterval = 10 * time.Millisecond
	defer func() { zfsStreamInterval = old }()
	srv := httptest.NewServer(http.HandlerFunc(s.handleZFS))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/zfs/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	var saw []string
	for sc.Scan() {
		if l := sc.Text(); strings.HasPrefix(l, "event: ") {
			saw = append(saw, l[7:])
			if l == "event: ready" {
				break
			}
		}
	}
	if len(saw) != 2 || saw[0] != "object" {
		t.Fatalf("events: %v", saw)
	}
}

// Booty creates the browse token Secret on first use and sends it to
// the agent through the pod proxy; later calls reuse the same token.
func TestZFSAgentProxySendsBrowseToken(t *testing.T) {
	var mu sync.Mutex
	stored := ""
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/pods") && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"agent-x"},"status":{"phase":"Running"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/secrets/booty-zfs-agent-token") && r.Method == http.MethodGet:
			if stored == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"kind":"Status","code":404}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"token": base64.StdEncoding.EncodeToString([]byte(stored))}})
		case strings.HasSuffix(r.URL.Path, "/secrets/booty-zfs-agent-token"):
			var body struct {
				Data map[string]string `json:"data"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			raw, _ := base64.StdEncoding.DecodeString(body.Data["token"])
			stored = string(raw)
			_, _ = io.WriteString(w, `{}`)
		case strings.Contains(r.URL.Path, "/pods/agent-x:9850/proxy/"):
			sent = append(sent, r.Header.Get(agent.BrowseTokenHeader))
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	z := zfsKube{k8s.FromConfig(kubeadm.KubeConfig{APIServer: srv.URL})}
	for range 2 {
		resp, err := z.Agent(context.Background(), "n1", "/api/v1/snapshots", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if stored == "" || len(sent) != 2 || sent[0] != stored || sent[1] != stored {
		t.Fatalf("stored %q, sent %q", stored, sent)
	}
}

func TestZFSApplyQuiesceHooksNeedAdmin(t *testing.T) {
	s, _ := zfsTestServer()
	body := `{"object":{"apiVersion":"storage.bluefin.io/v1alpha1","kind":"ZFSSnapshotPolicy","metadata":{"name":"p","namespace":"ns"},` +
		`"spec":{"targetSelector":{"nodeName":"n1","datasetPatterns":["tank/*"]},"retention":{"hourly":1},"csiQuiesce":{"enabled":true,"preHook":"id"}}}}`
	for _, tc := range []struct {
		role   auth.Role
		forbid bool
	}{{auth.RoleOperator, true}, {auth.RoleAdmin, false}} {
		r := httptest.NewRequest("POST", "/api/zfs/objects", strings.NewReader(body))
		r = r.WithContext(auth.WithIdentity(r.Context(), &auth.Identity{Username: "u", Role: tc.role}))
		w := httptest.NewRecorder()
		s.handleZFS(w, r)
		if (w.Code == http.StatusForbidden) != tc.forbid {
			t.Errorf("%s: %d %s", tc.role, w.Code, w.Body)
		}
	}
	if hasQuiesceHooks(service.Object{"kind": "ZFSSnapshotPolicy", "spec": map[string]any{"csiQuiesce": map[string]any{"enabled": false, "preHook": "id"}}}) {
		t.Error("disabled hooks counted")
	}
}
