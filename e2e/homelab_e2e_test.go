//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	bootyBin    string
	bootyctlBin string
)

func TestMain(m *testing.M) { os.Exit(run(m, buildBins)) }

// run builds the binaries into a fresh temp dir, runs the tests and
// returns their exit code. TestMain calls os.Exit only after run has
// returned, so the deferred RemoveAll runs on every return path (os.Exit
// skips deferred calls, which leaked one booty-e2e-bins-* dir per run; a
// panic or a -timeout still exits without it).
func run(m interface{ Run() int }, build func(dir string) error) int {
	tmp, err := os.MkdirTemp("", "booty-e2e-bins-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdir temp: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := build(tmp); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// buildBins builds booty and bootyctl into dir and points bootyBin and
// bootyctlBin at them.
func buildBins(dir string) error {
	root, err := filepath.Abs("..")
	if err != nil {
		return fmt.Errorf("abs root: %w", err)
	}
	bootyBin = filepath.Join(dir, "booty")
	bootyctlBin = filepath.Join(dir, "bootyctl")
	if out, err := buildBin(root, bootyBin, "./cmd"); err != nil {
		return fmt.Errorf("build booty failed: %w\n%s", err, out)
	}
	if out, err := buildBin(root, bootyctlBin, "./cmd/bootyctl"); err != nil {
		return fmt.Errorf("build bootyctl failed: %w\n%s", err, out)
	}
	return nil
}

func buildBin(dir, outPath, pkg string) (string, error) {
	cmd := exec.Command("go", "build", "-o", outPath, pkg)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// fakeGitea implements enough of Gitea's REST v1 API for full Day-0 bootstrap,
// GitOps app install/uninstall, AlertmanagerConfig sync, pr-gate, and deploy-watchdog.
type fakeGitea struct {
	mu       sync.Mutex
	srv      *httptest.Server
	orgMade  bool
	repoMade bool
	files    map[string]string
	commits  []string
	statuses map[string][]map[string]any
	comments map[int][]string
	labels   map[string]int64
	prs      []map[string]any
	tokenSeq int
}

func newFakeGitea(t *testing.T) *fakeGitea {
	t.Helper()
	g := &fakeGitea{
		files:    map[string]string{},
		statuses: map[string][]map[string]any{},
		comments: map[int][]string{},
		labels:   map[string]int64{},
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.handle))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitea) handle(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	p := r.URL.Path
	switch {
	case p == "/api/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"pass"}`))

	case strings.HasPrefix(p, "/api/v1/users/") && strings.HasSuffix(p, "/tokens") && r.Method == http.MethodPost:
		u, pw, ok := r.BasicAuth()
		if !ok || u != "booty-admin" || strings.TrimSpace(pw) == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		g.tokenSeq++
		tok := fmt.Sprintf("e2e-gitea-token-%d", g.tokenSeq)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"sha1": tok})

	case p == "/api/v1/orgs/homelab" && r.Method == http.MethodGet:
		if !g.orgMade {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"username": "homelab"})

	case p == "/api/v1/orgs" && r.Method == http.MethodPost:
		g.orgMade = true
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"username": "homelab"})

	case p == "/api/v1/repos/homelab/homelab" && r.Method == http.MethodGet:
		if !g.repoMade {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "homelab", "full_name": "homelab/homelab"})

	case p == "/api/v1/orgs/homelab/repos" && r.Method == http.MethodPost:
		g.repoMade = true
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "homelab", "full_name": "homelab/homelab"})

	case p == "/api/v1/repos/homelab/homelab/contents" && r.Method == http.MethodPost:
		var req struct {
			Message string `json:"message"`
			Files   []struct {
				Operation string `json:"operation"`
				Path      string `json:"path"`
				Content   string `json:"content"`
			} `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, f := range req.Files {
			switch f.Operation {
			case "delete":
				delete(g.files, f.Path)
			default:
				raw, _ := base64.StdEncoding.DecodeString(f.Content)
				g.files[f.Path] = string(raw)
			}
		}
		g.commits = append(g.commits, req.Message)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"sha": fmt.Sprintf("commit-%d", len(g.commits))}})

	case strings.HasPrefix(p, "/api/v1/repos/homelab/homelab/contents/") && r.Method == http.MethodGet:
		fp := strings.TrimPrefix(p, "/api/v1/repos/homelab/homelab/contents/")
		content, ok := g.files[fp]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":    filepath.Base(fp),
			"path":    fp,
			"sha":     "sha-" + fp,
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
		})

	case p == "/api/v1/repos/homelab/homelab/pulls" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(g.prs)

	case p == "/api/v1/repos/homelab/homelab/labels" && r.Method == http.MethodGet:
		out := make([]map[string]any, 0, len(g.labels))
		for name, id := range g.labels {
			out = append(out, map[string]any{"id": id, "name": name})
		}
		_ = json.NewEncoder(w).Encode(out)

	case p == "/api/v1/repos/homelab/homelab/labels" && r.Method == http.MethodPost:
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := int64(len(g.labels) + 1)
		g.labels[body.Name] = id
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": body.Name})

	case strings.HasPrefix(p, "/api/v1/repos/homelab/homelab/statuses/") && r.Method == http.MethodPost:
		sha := strings.TrimPrefix(p, "/api/v1/repos/homelab/homelab/statuses/")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.statuses[sha] = append(g.statuses[sha], body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(body)

	case strings.Contains(p, "/comments") && r.Method == http.MethodPost:
		var body struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.comments[1] = append(g.comments[1], body.Body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": len(g.comments[1])})

	default:
		http.Error(w, "unhandled gitea path: "+r.Method+" "+p, http.StatusNotFound)
	}
}

func (g *fakeGitea) snapshotFiles() map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	cp := make(map[string]string, len(g.files))
	for k, v := range g.files {
		cp[k] = v
	}
	return cp
}

// startFakeK8s starts a TLS fake Kubernetes API that supports /readyz, SSA PATCH,
// Secrets CRUD, nodes, pods, and Argo CD Applications, and writes a kubeconfig.
func startFakeK8s(t *testing.T) (string, map[string]map[string][]byte, *sync.Mutex) {
	t.Helper()
	var secMu sync.Mutex
	secrets := map[string]map[string][]byte{}
	crds := map[string]bool{}
	// apps/v1 workloads applied via server-side apply; once applied they are
	// reported ready, standing in for a kubelet running the pods.
	workloads := map[string]bool{}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/") {
			name := strings.TrimPrefix(r.URL.Path, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/")
			secMu.Lock()
			defer secMu.Unlock()
			switch r.Method {
			case http.MethodGet:
				if !crds[name] {
					http.Error(w, "crd not found", http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"kind":"CustomResourceDefinition"}`))
				return
			case http.MethodPatch, http.MethodPost, http.MethodPut:
				_, _ = io.Copy(io.Discard, r.Body)
				crds[name] = true
				_, _ = w.Write([]byte(`{"kind":"CustomResourceDefinition"}`))
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/apis/apps/v1/namespaces/") {
			secMu.Lock()
			defer secMu.Unlock()
			switch r.Method {
			case http.MethodPatch, http.MethodPost, http.MethodPut:
				_, _ = io.Copy(io.Discard, r.Body)
				workloads[r.URL.Path] = true
				_, _ = w.Write([]byte(`{}`))
				return
			case http.MethodGet:
				if !workloads[r.URL.Path] {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"status":{"readyReplicas":1}}`))
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/apis/argoproj.io/v1alpha1/") && r.Method == http.MethodPatch {
			secMu.Lock()
			hasCRD := crds["applications.argoproj.io"]
			secMu.Unlock()
			if !hasCRD {
				http.Error(w, "the server could not find the requested resource (applications.argoproj.io)", http.StatusNotFound)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") && strings.Contains(r.URL.Path, "/secrets") {
			secMu.Lock()
			defer secMu.Unlock()
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			if len(parts) >= 5 {
				ns := parts[3]
				if r.Method == http.MethodDelete && len(parts) == 6 {
					delete(secrets, ns+"/"+parts[5])
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"status":"Success"}`))
					return
				}
				if r.Method == http.MethodGet && len(parts) == 6 {
					key := ns + "/" + parts[5]
					data, ok := secrets[key]
					if !ok {
						http.Error(w, "not found", http.StatusNotFound)
						return
					}
					encoded := map[string]string{}
					for k, v := range data {
						encoded[k] = base64.StdEncoding.EncodeToString(v)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "v1",
						"kind":       "Secret",
						"metadata":   map[string]any{"name": parts[5], "namespace": ns},
						"data":       encoded,
					})
					return
				}
				if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
					var body struct {
						Metadata struct {
							Name string `json:"name"`
						} `json:"metadata"`
						Data       map[string]string `json:"data"`
						StringData map[string]string `json:"stringData"`
					}
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &body)
					name := body.Metadata.Name
					if name == "" && len(parts) == 6 {
						name = parts[5]
					}
					if name != "" {
						m := map[string][]byte{}
						for k, v := range body.Data {
							dec, _ := base64.StdEncoding.DecodeString(v)
							m[k] = dec
						}
						for k, v := range body.StringData {
							m[k] = []byte(v)
						}
						secrets[ns+"/"+name] = m
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"kind":"Secret"}`))
					return
				}
			}
		}
		if r.Method == http.MethodPatch {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		switch r.URL.Path {
		case "/readyz":
			_, _ = w.Write([]byte("ok"))
		case "/api/v1/nodes":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"solo-node"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`))
		case "/api/v1/pods":
			_, _ = w.Write([]byte(`{"items":[]}`))
		case "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"jellyfin"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"}}}]}`))
		default:
			http.Error(w, "not found: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	caPEM := pemCert(srv.Certificate().Raw)
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: e2e
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: e2e
  context:
    cluster: e2e
    user: e2e
current-context: e2e
users:
- name: e2e
  user:
    token: e2e-k8s-token
`, srv.URL, base64.StdEncoding.EncodeToString(caPEM))

	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcPath, []byte(kc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return kcPath, secrets, &secMu
}

func pemCert(der []byte) []byte {
	var b bytes.Buffer
	b.WriteString("-----BEGIN CERTIFICATE-----\n")
	enc := base64.StdEncoding.EncodeToString(der)
	for len(enc) > 64 {
		b.WriteString(enc[:64] + "\n")
		enc = enc[64:]
	}
	b.WriteString(enc + "\n-----END CERTIFICATE-----\n")
	return b.Bytes()
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freeUDPPort: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

type bootyProc struct {
	cmd    *exec.Cmd
	out    *bytes.Buffer
	base   string
	cancel context.CancelFunc
}

func startBooty(t *testing.T, dataDir, kubeconfig, mode, giteaURL, ahURL, argoInstallURL string) *bootyProc {
	t.Helper()
	httpPort := freeTCPPort(t)
	udpPort := freeUDPPort(t)
	ctx, cancel := context.WithCancel(context.Background())

	cmd := exec.CommandContext(ctx, bootyBin,
		"--platform="+mode,
		"--dataDir="+dataDir,
		fmt.Sprintf("--httpPort=%d", httpPort),
		fmt.Sprintf("--tftpPort=%d", udpPort),
		"--serverIP=127.0.0.1",
		"--kubeconfig="+kubeconfig,
		"--flatcarChannel=none",
		"--coreOSChannel=none",
		"--updateSchedule=0 0 1 1 *",
	)
	cmd.Env = append(os.Environ(),
		"BOOTY_GITEA_URL="+giteaURL,
		"BOOTY_ARTIFACTHUB_URL="+ahURL,
		"BOOTY_ARGOCD_INSTALL_URL="+argoInstallURL,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start booty: %v", err)
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	bp := &bootyProc{cmd: cmd, out: &out, base: base, cancel: cancel}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/platform/status")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return bp
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	bp.stop()
	t.Fatalf("booty did not become ready at %s; output:\n%s", base, out.String())
	return nil
}

func (b *bootyProc) stop() {
	if b == nil {
		return
	}
	b.cancel()
	_ = b.cmd.Wait()
}

func runBootyctl(t *testing.T, serverURL string, args ...string) string {
	t.Helper()
	full := append([]string{"--server", serverURL}, args...)
	cmd := exec.Command(bootyctlBin, full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bootyctl %s failed: %v\noutput:\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func TestHomelabPlatformEndToEnd(t *testing.T) {
	dataDir := t.TempDir()
	kcPath, k8sSecrets, secMu := startFakeK8s(t)
	giteaSrv := newFakeGitea(t)

	ahSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/packages/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"packages": []map[string]any{{
					"package_id":      "pkg-immich",
					"name":            "immich",
					"normalized_name": "immich",
					"description":     "Self-hosted photo and video management",
					"version":         "0.9.0",
					"stars":           500,
					"repository": map[string]any{
						"name":               "immich-charts",
						"url":                "https://immich-app.github.io/immich-charts",
						"official":           true,
						"verified_publisher": true,
					},
				}},
			})
		case "/charts/index.yaml":
			_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  demo:\n    - name: demo\n      version: 1.2.3\n      description: Demo chart\n"))
		case "/argocd-install.yaml":
			_, _ = w.Write([]byte(argoInstallManifest))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(ahSrv.Close)

	var hookMu sync.Mutex
	receivedHooks := map[string][]string{}
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hookMu.Lock()
		receivedHooks[r.URL.Path] = append(receivedHooks[r.URL.Path], string(body))
		hookMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hookSrv.Close)

	// 1. Boot real booty binary in solo mode.
	bp := startBooty(t, dataDir, kcPath, "solo", giteaSrv.srv.URL, ahSrv.URL, ahSrv.URL+"/argocd-install.yaml")
	defer bp.stop()

	// Verify embedded Web UI is served.
	uiResp, err := http.Get(bp.base + "/ui/")
	if err != nil {
		t.Fatalf("GET /ui/: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiBody), "<div id=\"app\">") {
		t.Fatalf("GET /ui/ status=%d body=%q", uiResp.StatusCode, string(uiBody))
	}

	// Verify initial solo status via real bootyctl binary.
	statusOut := runBootyctl(t, bp.base, "status")
	if !strings.Contains(statusOut, "Mode:        solo") {
		t.Fatalf("expected solo mode in status, got:\n%s", statusOut)
	}

	// 2. Day-0 Bootstrap via real bootyctl binary.
	// Bootstrap requires a LoadBalancer pool; the Gitea URL comes from BOOTY_GITEA_URL.
	runBootyctl(t, bp.base, "platform", "config", "--metallb-pool", "192.168.50.240-192.168.50.250")
	// Bootstrap is asynchronous: the POST returns at once and the work runs in
	// the background. Wait for it with `platform status --watch`, which exits
	// non-zero if the bootstrap failed.
	bsOut := runBootyctl(t, bp.base, "platform", "bootstrap")
	if !strings.Contains(bsOut, "Platform bootstrap started") {
		t.Fatalf("expected async bootstrap acknowledgement:\n%s", bsOut)
	}
	bsStatus := runBootyctl(t, bp.base, "platform", "status", "--watch", "--interval", "100ms")
	if !strings.Contains(bsStatus, "Bootstrap:   ready") {
		t.Fatalf("expected bootstrap phase ready, got:\n%s\nbooty log:\n%s", bsStatus, bp.out.String())
	}

	files := giteaSrv.snapshotFiles()
	for _, want := range []string{
		"argocd-apps/gitea.yaml",
		"argocd-apps/envoy-gateway.yaml",
		"argocd-apps/renovate.yaml",
		"argocd-apps/kured.yaml",
		"argocd-apps/descheduler.yaml",
		"argocd-apps/coredns.yaml",
		"argocd-apps/adguard.yaml",
		"envoy-gateway/routes/adguard.yaml",
		"renovate.json",
	} {
		if _, ok := files[want]; !ok {
			t.Fatalf("expected seeded GitOps file %q, got keys=%v", want, keysOf(files))
		}
	}
	if _, ok := files["argocd-apps/velero.yaml"]; ok {
		t.Fatalf("did not expect velero before backups are configured")
	}
	// Spegel needs a second node, so it renders only in fleet mode (#184).
	for _, p := range []string{"argocd-apps/spegel.yaml", "spegel/values.yaml"} {
		if _, ok := files[p]; ok {
			t.Fatalf("did not expect %s in solo mode", p)
		}
	}
	for path, content := range files {
		if strings.Contains(content, "e2e-gitea-token-") {
			t.Fatalf("SECRET LEAK: gitea token found in committed file %s", path)
		}
	}

	// Verify platform addons CLI, Velero zero-secret credentials sync, and GitOps prune on disable.
	addonsOut := runBootyctl(t, bp.base, "platform", "addons")
	for _, want := range []string{"backups", "kured", "descheduler", "spegel", "coredns", "adguard"} {
		if !strings.Contains(addonsOut, want) {
			t.Fatalf("expected %q in `bootyctl platform addons` output:\n%s", want, addonsOut)
		}
	}
	runBootyctl(t, bp.base, "platform", "backups",
		"--enable", "--provider", "s3", "--bucket", "e2e-velero-bucket",
		"--endpoint", "https://minio.local:9000",
		"--access-key", "AKIA_E2E_KEY", "--secret-key", "SUPER_SECRET_E2E_VELERO",
	)
	files = giteaSrv.snapshotFiles()
	for _, want := range []string{"argocd-apps/velero.yaml", "velero/values.yaml", "velero/schedules/schedules.yaml"} {
		if _, ok := files[want]; !ok {
			t.Fatalf("expected Velero file %q in Gitea after enabling backups", want)
		}
	}
	for path, content := range files {
		if strings.Contains(content, "SUPER_SECRET_E2E_VELERO") || strings.Contains(content, "AKIA_E2E_KEY") {
			t.Fatalf("SECRET LEAK: Velero credential found in committed Git file %s", path)
		}
	}
	secMu.Lock()
	veleroSec, ok := k8sSecrets["velero/cloud-credentials"]
	secMu.Unlock()
	if !ok || !strings.Contains(string(veleroSec["cloud"]), "SUPER_SECRET_E2E_VELERO") {
		t.Fatalf("expected velero/cloud-credentials K8s Secret to hold S3 credentials, got ok=%v", ok)
	}
	stateRaw, err := os.ReadFile(filepath.Join(dataDir, "platform", "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if strings.Contains(string(stateRaw), "SUPER_SECRET_E2E_VELERO") || strings.Contains(string(stateRaw), "AKIA_E2E_KEY") {
		t.Fatalf("SECRET LEAK: Velero credential found in state.json")
	}

	// Disabling Kured should cleanly prune kured files from Gitea.
	runBootyctl(t, bp.base, "platform", "kured", "--disable")
	files = giteaSrv.snapshotFiles()
	if _, ok := files["argocd-apps/kured.yaml"]; ok {
		t.Fatalf("expected argocd-apps/kured.yaml to be pruned from Gitea when disabled")
	}

	secMu.Lock()
	for _, wantSec := range []string{"gitea/gitea-admin", "argocd/gitea-repo-secret", "renovate/renovate-token"} {
		if _, ok := k8sSecrets[wantSec]; !ok {
			secMu.Unlock()
			t.Fatalf("expected bootstrap K8s Secret %q to be created", wantSec)
		}
	}
	secMu.Unlock()

	// 3. App catalog, Artifact Hub search, custom Helm repo, install, secrets, uninstall.
	catOut := runBootyctl(t, bp.base, "app", "catalog")
	if !strings.Contains(catOut, "jellyfin") || !strings.Contains(catOut, "homepage") {
		t.Fatalf("unexpected catalog output:\n%s", catOut)
	}

	searchOut := runBootyctl(t, bp.base, "app", "search", "immich")
	if !strings.Contains(searchOut, "immich") {
		t.Fatalf("unexpected search output:\n%s", searchOut)
	}

	runBootyctl(t, bp.base, "app", "repo", "add", "demo-repo", ahSrv.URL+"/charts")
	repoOut := runBootyctl(t, bp.base, "app", "repo", "list")
	if !strings.Contains(repoOut, "demo-repo") {
		t.Fatalf("expected demo-repo in list:\n%s", repoOut)
	}

	runBootyctl(t, bp.base, "app", "install", "jellyfin")
	files = giteaSrv.snapshotFiles()
	for _, want := range []string{
		"argocd-apps/jellyfin.yaml",
		"apps/jellyfin/values.yaml",
		"envoy-gateway/routes/jellyfin.yaml",
	} {
		if _, ok := files[want]; !ok {
			t.Fatalf("expected installed app file %q in Gitea", want)
		}
	}

	// Upsert an app secret via HTTP API and verify it lives ONLY in K8s, never Git.
	secretResp, err := http.Post(bp.base+"/apps/jellyfin/secrets", "application/json",
		strings.NewReader(`{"secretName":"jellyfin-secrets","data":{"API_KEY":"super-secret-value"}}`))
	if err != nil || secretResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /apps/jellyfin/secrets failed: err=%v resp=%v", err, secretResp)
	}
	_ = secretResp.Body.Close()

	secMu.Lock()
	gotSecret := string(k8sSecrets["jellyfin/jellyfin-secrets"]["API_KEY"])
	secMu.Unlock()
	if gotSecret != "super-secret-value" {
		t.Fatalf("expected K8s secret API_KEY=super-secret-value, got %q", gotSecret)
	}
	for path, content := range giteaSrv.snapshotFiles() {
		if strings.Contains(content, "super-secret-value") {
			t.Fatalf("SECRET LEAK: app secret appeared in GitOps file %s", path)
		}
	}

	appListOut := runBootyctl(t, bp.base, "app", "list")
	if !strings.Contains(appListOut, "jellyfin") || !strings.Contains(appListOut, "Healthy") {
		t.Fatalf("expected jellyfin Healthy in app list:\n%s", appListOut)
	}

	runBootyctl(t, bp.base, "app", "uninstall", "jellyfin")
	if _, ok := giteaSrv.snapshotFiles()["argocd-apps/jellyfin.yaml"]; ok {
		t.Fatalf("expected argocd-apps/jellyfin.yaml deleted after uninstall")
	}

	// 4. Alerts: add Discord + ntfy receivers, send test alert, switch monitoring to prometheus.
	runBootyctl(t, bp.base, "alert", "add", "--type", "discord", "--name", "homelab-discord", "--webhook", hookSrv.URL+"/discord")
	runBootyctl(t, bp.base, "alert", "add", "--type", "ntfy", "--name", "homelab-ntfy", "--ntfy-url", hookSrv.URL+"/ntfy", "--topic", "alerts")

	alertList := runBootyctl(t, bp.base, "alert", "list")
	if !strings.Contains(alertList, "homelab-discord") || !strings.Contains(alertList, "homelab-ntfy") {
		t.Fatalf("expected receivers in alert list:\n%s", alertList)
	}

	testOut := runBootyctl(t, bp.base, "alert", "test")
	if !strings.Contains(testOut, "2 receiver(s)") {
		t.Fatalf("expected 2 receivers notified, got:\n%s", testOut)
	}

	hookMu.Lock()
	discordCount := len(receivedHooks["/discord"])
	ntfyCount := len(receivedHooks["/ntfy/alerts"])
	hookMu.Unlock()
	if discordCount != 1 || ntfyCount != 1 {
		t.Fatalf("expected 1 Discord and 1 ntfy delivery, got discord=%d ntfy=%d", discordCount, ntfyCount)
	}

	// Switch to Prometheus monitoring and confirm AlertmanagerConfig + K8s Secret synced without secret leaks.
	runBootyctl(t, bp.base, "platform", "config", "--monitoring", "prometheus")
	files = giteaSrv.snapshotFiles()
	amCfg, ok := files["monitoring/alertmanager-config.yaml"]
	if !ok {
		t.Fatalf("expected monitoring/alertmanager-config.yaml in Gitea")
	}
	if strings.Contains(amCfg, hookSrv.URL+"/discord") {
		t.Fatalf("SECRET LEAK: raw Discord webhook URL found in AlertmanagerConfig YAML")
	}
	secMu.Lock()
	if _, ok := k8sSecrets["monitoring/booty-alert-secrets"]; !ok {
		secMu.Unlock()
		t.Fatalf("expected K8s Secret monitoring/booty-alert-secrets to exist")
	}
	secMu.Unlock()

	// 5. Real `booty pr-gate` binary against fake Gitea + Booty /alerts/notify.
	giteaSrv.mu.Lock()
	giteaSrv.prs = []map[string]any{
		{
			"number":     1,
			"title":      "chore(deps): update jellyfin to 2.4.0",
			"body":       "| Package | Type | Update |\n|---|---|---|\n| jellyfin | helm | minor |\n<!-- pr-gate/soak -->",
			"html_url":   giteaSrv.srv.URL + "/homelab/homelab/pulls/1",
			"created_at": time.Now().Add(-96 * time.Hour).UTC().Format(time.RFC3339),
			"updated_at": time.Now().Add(-96 * time.Hour).UTC().Format(time.RFC3339),
			"head":       map[string]any{"sha": "deadbeef1234", "ref": "renovate/jellyfin"},
			"labels":     []map[string]any{{"id": 1, "name": "soak"}},
		},
		{
			"number":     2,
			"title":      "chore(deps): update redis to 7.4.2",
			"body":       "| Package | Type | Update |\n|---|---|---|\n| redis | helm | patch |",
			"html_url":   giteaSrv.srv.URL + "/homelab/homelab/pulls/2",
			"created_at": time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339),
			"updated_at": time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339),
			"head":       map[string]any{"sha": "cafebabe5678", "ref": "renovate/redis-patch"},
			"labels":     []map[string]any{},
		},
	}
	giteaSrv.mu.Unlock()

	hookMu.Lock()
	beforePRGateDiscord := len(receivedHooks["/discord"])
	hookMu.Unlock()

	// /alerts/notify needs the shared token Booty writes on first start; an
	// unauthenticated sender must be turned away (pr-gate swallows the 401,
	// so without the token the Discord assertion below can only pass by luck).
	unauthNotify, err := http.Post(bp.base+"/alerts/notify", "application/json",
		strings.NewReader(`{"name":"E2EUnauthenticated","state":"firing"}`))
	if err != nil {
		t.Fatalf("POST /alerts/notify without token: %v", err)
	}
	_ = unauthNotify.Body.Close()
	if unauthNotify.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /alerts/notify without token: got HTTP %d, want 401", unauthNotify.StatusCode)
	}
	notifyToken, err := os.ReadFile(filepath.Join(dataDir, "auth", "notify.token"))
	if err != nil {
		t.Fatalf("reading Booty notify token: %v", err)
	}

	prGateCmd := exec.Command(bootyBin, "pr-gate",
		"--gitea-url", giteaSrv.srv.URL,
		"--gitea-token", "e2e-gitea-token-1",
		"--repo", "homelab/homelab",
		"--notify-url", bp.base+"/alerts/notify",
	)
	prGateCmd.Env = append(os.Environ(), "BOOTY_NOTIFY_TOKEN="+strings.TrimSpace(string(notifyToken)))
	if out, err := prGateCmd.CombinedOutput(); err != nil {
		t.Fatalf("booty pr-gate failed: %v\n%s", err, string(out))
	}
	giteaSrv.mu.Lock()
	postedStatuses := len(giteaSrv.statuses["deadbeef1234"])
	giteaSrv.mu.Unlock()
	if postedStatuses == 0 {
		t.Fatalf("expected pr-gate to post commit status on deadbeef1234")
	}
	hookMu.Lock()
	afterPRGateDiscord := len(receivedHooks["/discord"])
	hookMu.Unlock()
	if afterPRGateDiscord <= beforePRGateDiscord {
		t.Fatalf("expected pr-gate to trigger Discord alert via Booty /alerts/notify for stalled PR #2")
	}

	// 6. One-way Solo -> Fleet ratchet & enrollment flow.
	badProm, err := http.Post(bp.base+"/platform/promote", "application/json",
		strings.NewReader(`{"confirm":false,"endpoint":"192.168.50.10"}`))
	if err != nil {
		t.Fatalf("POST /platform/promote: %v", err)
	}
	_ = badProm.Body.Close()
	if badProm.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when confirm=false, got %d", badProm.StatusCode)
	}

	promOut := runBootyctl(t, bp.base, "fleet", "promote", "--endpoint", "192.168.50.10", "--yes")
	if !strings.Contains(promOut, "Promoted cluster") {
		t.Fatalf("unexpected promote output:\n%s", promOut)
	}
	statusOut = runBootyctl(t, bp.base, "status")
	if !strings.Contains(statusOut, "Mode:        fleet") {
		t.Fatalf("expected fleet mode after promote:\n%s", statusOut)
	}
	// Promote's GitOps sync renders Spegel (#184).
	files = giteaSrv.snapshotFiles()
	for _, want := range []string{"argocd-apps/spegel.yaml", "spegel/values.yaml"} {
		if _, ok := files[want]; !ok {
			t.Fatalf("expected %s after fleet promote, got keys=%v", want, keysOf(files))
		}
	}

	tokOut := runBootyctl(t, bp.base, "fleet", "token")
	if !strings.Contains(tokOut, "sudo bootyctl join") {
		t.Fatalf("expected join command in token output:\n%s", tokOut)
	}
	joinScriptResp, err := http.Get(bp.base + "/fleet/join.sh")
	if err != nil || joinScriptResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /fleet/join.sh failed: err=%v resp=%v", err, joinScriptResp)
	}
	_ = joinScriptResp.Body.Close()

	// Promotion is one-way: restarting on the persisted fleet state with
	// --platform=solo (e.g. the stale env file `bootyctl up` wrote) must keep
	// the node in fleet mode rather than downgrade it.
	bp.stop()
	bp2 := startBooty(t, dataDir, kcPath, "solo", giteaSrv.srv.URL, ahSrv.URL, ahSrv.URL+"/argocd-install.yaml")
	defer bp2.stop()
	statusOut = runBootyctl(t, bp2.base, "status")
	if !strings.Contains(statusOut, "Mode:        fleet") {
		t.Fatalf("expected persisted fleet mode to survive a --platform=solo restart:\n%s", statusOut)
	}
	prom2, err := http.Post(bp2.base+"/platform/mode", "application/json", strings.NewReader(`{"mode":"solo"}`))
	if err != nil {
		t.Fatalf("POST /platform/mode: %v", err)
	}
	_ = prom2.Body.Close()
	if prom2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for fleet -> solo mode change, got %d", prom2.StatusCode)
	}
}

// argoInstallManifest is a minimal stand-in for Argo CD's install.yaml: the
// Application CRD plus the controller and repo server Booty waits for.
const argoInstallManifest = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: applications.argoproj.io
spec:
  group: argoproj.io
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: argocd-application-controller
  namespace: argocd
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-repo-server
  namespace: argocd
`

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
