package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jeefy/booty/pkg/auth"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/zfs/agent"
	"github.com/jeefy/booty/pkg/zfs/service"
)

// zfsKube implements service.Kube on the Booty k8s client.
type zfsKube struct{ c *k8s.Client }

func (z zfsKube) path(k service.KindInfo, ns, name string) (string, error) {
	return k8s.ResourcePath(service.APIVersion, k.Kind, ns, name)
}

func wrapNotFound(err error) error {
	if k8s.IsNotFound(err) {
		return fmt.Errorf("%w: %w", service.ErrNotFound, err)
	}
	return err
}

func (z zfsKube) List(ctx context.Context, k service.KindInfo, ns string) ([]service.Object, error) {
	p, err := z.path(k, ns, "")
	if err != nil {
		return nil, err
	}
	if k.Namespaced && ns == "" {
		p = "/apis/" + service.APIVersion + "/" + k.Plural
	}
	var list struct {
		Items []service.Object `json:"items"`
	}
	if err := z.c.ListResources(ctx, p, &list); err != nil {
		return nil, wrapNotFound(err)
	}
	for _, o := range list.Items {
		o["apiVersion"], o["kind"] = service.APIVersion, k.Kind
	}
	return list.Items, nil
}

func (z zfsKube) Get(ctx context.Context, k service.KindInfo, ns, name string) (service.Object, error) {
	p, err := z.path(k, ns, name)
	if err != nil {
		return nil, err
	}
	var o service.Object
	if err := z.c.GetResource(ctx, p, &o); err != nil {
		return nil, wrapNotFound(err)
	}
	return o, nil
}

func (z zfsKube) Apply(ctx context.Context, k service.KindInfo, o service.Object) error {
	md, _ := o["metadata"].(map[string]any)
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	p, err := z.path(k, ns, name)
	if err != nil {
		return err
	}
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return z.c.ApplyRaw(ctx, p, b, "application/apply-patch+yaml", service.FieldManager)
}

func (z zfsKube) Create(ctx context.Context, k service.KindInfo, o service.Object) error {
	md, _ := o["metadata"].(map[string]any)
	ns, _ := md["namespace"].(string)
	p, err := z.path(k, ns, "")
	if err != nil {
		return err
	}
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return z.c.CreateResource(ctx, p, b)
}

func (z zfsKube) Events(ctx context.Context) ([]service.Event, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				UID string `json:"uid"`
			} `json:"metadata"`
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			Count          int32  `json:"count"`
			LastTimestamp  string `json:"lastTimestamp"`
			EventTime      string `json:"eventTime"`
			InvolvedObject struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Name       string `json:"name"`
				Namespace  string `json:"namespace"`
			} `json:"involvedObject"`
		} `json:"items"`
	}
	if err := z.c.ListResources(ctx, "/api/v1/events", &list); err != nil {
		return nil, err
	}
	var out []service.Event
	for _, e := range list.Items {
		io := e.InvolvedObject
		if !strings.HasPrefix(io.APIVersion, "storage.bluefin.io/") {
			continue
		}
		ts := e.LastTimestamp
		if ts == "" {
			ts = e.EventTime
		}
		out = append(out, service.Event{UID: e.Metadata.UID, Type: e.Type, Reason: e.Reason, Message: e.Message,
			Kind: io.Kind, Name: io.Name, Namespace: io.Namespace, Count: e.Count, LastTimestamp: ts})
	}
	return out, nil
}

// zfsAgentPort and labels of the booty-zfs-agent DaemonSet.
const (
	zfsAgentPort  = 9850
	zfsAgentLabel = "app.kubernetes.io/name=booty-zfs-agent"
)

// Agent reaches the agent pod on node through the API server pod proxy.
func (z zfsKube) Agent(ctx context.Context, node, path string, q url.Values) (*http.Response, error) {
	var pods struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	lp := fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=%s&fieldSelector=%s", platform.ZFSNamespace,
		url.QueryEscape(zfsAgentLabel), url.QueryEscape("spec.nodeName="+node))
	if err := z.c.ListResources(ctx, lp, &pods); err != nil {
		return nil, err
	}
	pod := ""
	for _, p := range pods.Items {
		if p.Status.Phase == "Running" {
			pod = p.Metadata.Name
			break
		}
	}
	if pod == "" {
		return nil, fmt.Errorf("%w %s", service.ErrNoAgent, node)
	}
	token, err := z.agentToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("zfs agent browse token: %w", err)
	}
	target := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy%s", platform.ZFSNamespace, pod, zfsAgentPort, path)
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	return z.c.API().DoHeader(ctx, http.MethodGet, target, nil, http.Header{agent.BrowseTokenHeader: {token}})
}

// agentToken returns the agents' browse token, creating the Secret on
// first use (the agents pick it up through their optional volume).
func (z zfsKube) agentToken(ctx context.Context) (string, error) {
	sec, err := z.c.GetSecret(ctx, platform.ZFSNamespace, platform.ZFSAgentTokenSecret)
	if err == nil && len(sec.Data["token"]) > 0 {
		return string(sec.Data["token"]), nil
	}
	if err != nil && !k8s.IsNotFound(err) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := z.c.UpsertSecret(ctx, k8s.Secret{Namespace: platform.ZFSNamespace, Name: platform.ZFSAgentTokenSecret,
		Data: map[string][]byte{"token": []byte(tok)}}); err != nil {
		return "", err
	}
	return tok, nil
}

// zfsGit commits to Booty's GitOps repository through Gitea.
type zfsGit struct {
	gc   *gitea.Client
	repo string
}

func (g zfsGit) Exists(ctx context.Context, path string) (bool, error) {
	_, err := g.gc.GetFile(ctx, g.repo, path, "main")
	if errors.Is(err, gitea.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (g zfsGit) Commit(ctx context.Context, path string, content []byte, message string) (string, error) {
	ch := gitea.FileChange{Operation: "create", Path: path, Content: base64.StdEncoding.EncodeToString(content)}
	if e, err := g.gc.GetFile(ctx, g.repo, path, "main"); err == nil {
		ch.Operation, ch.SHA = "update", e.SHA
	} else if !errors.Is(err, gitea.ErrNotFound) {
		return "", err
	}
	return g.gc.ChangeFiles(ctx, g.repo, "main", message, gitea.Author{}, []gitea.FileChange{ch})
}

// zfsService builds the ZFS service for a request (test seam: zfsSvc).
func (s *Server) zfsService() (*service.Service, error) {
	if s.zfsSvc != nil {
		return s.zfsSvc, nil
	}
	c, err := s.k8sClient()
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("no Kubernetes cluster is configured")
	}
	svc := &service.Service{Kube: zfsKube{c}, GitOpsApp: platform.ZFSAppName, ResourcesDir: platform.ZFSResourcesDir}
	if s.platformManager != nil {
		if tok := s.platformManager.GiteaToken(); tok != "" {
			st := s.platformManager.State()
			repo := st.Bootstrap.Repo
			if repo == "" {
				repo = platform.DefaultGiteaRepo
			}
			svc.Git = zfsGit{gc: gitea.New(serverGiteaURL(), tok), repo: repo}
		}
	}
	return svc, nil
}

// zfsActor is the authenticated user recorded as requested-by.
func zfsActor(r *http.Request) string { return auth.Actor(r) }

// zfsRoute is one /api/zfs route. Role is "read" (viewer) or "write"
// (operator); routeRole enforces it before the handler runs.
type zfsRoute struct {
	role    string
	handler func(*service.Service, http.ResponseWriter, *http.Request)
}

func (s *Server) handleZFS(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/zfs"), "/")
	parts := strings.Split(rest, "/")
	route, ok := s.zfsRouteFor(r.Method, parts)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown ZFS endpoint")
		return
	}
	auth.SetAuditTarget(r, strings.Join(parts, "/"))
	svc, err := s.zfsService()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	route.handler(svc, w, r)
}

func (s *Server) zfsRouteFor(method string, parts []string) (zfsRoute, bool) {
	get, post := method == http.MethodGet || method == http.MethodHead, method == http.MethodPost
	switch {
	case len(parts) == 1 && parts[0] == "" && get:
		return zfsRoute{"read", func(_ *service.Service, w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"kinds": service.Kinds})
		}}, true
	case len(parts) == 1 && parts[0] == "preview" && post:
		return zfsRoute{"read", zfsPreview}, true
	case len(parts) == 1 && parts[0] == "jobs" && post:
		return zfsRoute{"write", zfsCreateJob}, true
	case len(parts) == 1 && parts[0] == "objects" && post:
		return zfsRoute{"write", zfsApply}, true
	case len(parts) == 1 && parts[0] == "events" && get:
		return zfsRoute{"read", zfsEvents}, true
	case len(parts) == 1 && parts[0] == "stream" && get:
		return zfsRoute{"read", func(svc *service.Service, w http.ResponseWriter, r *http.Request) {
			withSlot(w, &s.streams, maxStreams, "live-update streams", func() { zfsStream(svc, w, r) })
		}}, true
	case len(parts) == 1 && parts[0] == "metrics" && get:
		return zfsRoute{"read", zfsMetrics}, true
	case len(parts) == 2 && parts[0] == "snapshots" && get:
		ep := parts[1]
		return zfsRoute{"read", func(svc *service.Service, w http.ResponseWriter, r *http.Request) { zfsSnapshot(svc, w, r, ep) }}, true
	}
	if !get {
		return zfsRoute{}, false
	}
	k, ok := service.KindByResource(parts[0])
	if !ok {
		return zfsRoute{}, false
	}
	switch {
	case len(parts) == 1:
		return zfsRoute{"read", func(svc *service.Service, w http.ResponseWriter, r *http.Request) {
			items, err := svc.List(r.Context(), k, r.URL.Query().Get("namespace"))
			if err != nil {
				zfsError(w, err)
				return
			}
			if items == nil {
				items = []service.Object{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": items})
		}}, true
	case len(parts) == 2 && !k.Namespaced, len(parts) == 3 && k.Namespaced:
		ns, name := "", parts[len(parts)-1]
		if k.Namespaced {
			ns = parts[1]
		}
		return zfsRoute{"read", func(svc *service.Service, w http.ResponseWriter, r *http.Request) {
			o, err := svc.Get(r.Context(), k, ns, name)
			if err != nil {
				zfsError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, o)
		}}, true
	}
	return zfsRoute{}, false
}

const zfsMaxBody = 1 << 20

func decodeZFSBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, zfsMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func zfsError(w http.ResponseWriter, err error) {
	var pe *service.PreviewError
	if errors.As(err, &pe) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "preview": pe.Preview})
		return
	}
	switch {
	case errors.Is(err, service.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrNoAgent), k8s.IsUnreachable(err):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusBadGateway, err.Error())
	}
}

func zfsPreview(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	var req service.PreviewRequest
	if !decodeZFSBody(w, r, &req) {
		return
	}
	p, err := svc.Preview(r.Context(), req)
	if err != nil {
		zfsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func zfsCreateJob(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	var req service.JobRequest
	if !decodeZFSBody(w, r, &req) {
		return
	}
	res, err := svc.CreateJob(r.Context(), req, zfsActor(r))
	if err != nil {
		zfsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func zfsApply(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	var req service.ApplyRequest
	if !decodeZFSBody(w, r, &req) {
		return
	}
	if hasQuiesceHooks(req.Object) {
		if id := auth.FromContext(r.Context()); id != nil && id.Role < auth.RoleAdmin {
			writeError(w, http.StatusForbidden, "csiQuiesce hooks run shell commands inside application pods; only admins may set them")
			return
		}
	}
	res, err := svc.Apply(r.Context(), req, zfsActor(r))
	if err != nil {
		zfsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// hasQuiesceHooks reports whether o is a ZFSSnapshotPolicy with enabled
// csiQuiesce hooks (pod exec: admin only).
func hasQuiesceHooks(o service.Object) bool {
	if o == nil || o["kind"] != "ZFSSnapshotPolicy" {
		return false
	}
	spec, _ := o["spec"].(map[string]any)
	q, _ := spec["csiQuiesce"].(map[string]any)
	if q == nil || q["enabled"] != true {
		return false
	}
	pre, _ := q["preHook"].(string)
	post, _ := q["postHook"].(string)
	return pre != "" || post != ""
}

func zfsEvents(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	evs, err := svc.Events(r.Context())
	if err != nil {
		zfsError(w, err)
		return
	}
	if evs == nil {
		evs = []service.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": evs})
}

func zfsMetrics(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	samples, err := svc.Metrics(r.Context(), r.URL.Query().Get("node"))
	if err != nil {
		zfsError(w, err)
		return
	}
	if samples == nil {
		samples = []service.Sample{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples})
}

// zfsStreamInterval is how often the SSE stream polls.
var zfsStreamInterval = 5 * time.Second

func zfsStream(svc *service.Service, w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	_ = svc.Watch(r.Context(), zfsStreamInterval, func(e service.StreamEvent) error {
		b, err := json.Marshal(e.Data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Event, b); err != nil {
			return err
		}
		fl.Flush()
		return nil
	})
}

func zfsSnapshot(svc *service.Service, w http.ResponseWriter, r *http.Request, ep string) {
	q := r.URL.Query()
	resp, err := svc.Snapshot(r.Context(), ep, q.Get("node"), q)
	if err != nil {
		zfsError(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Disposition"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if ep == "file" && w.Header().Get("Content-Disposition") == "" {
		name := q.Get("path")
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
