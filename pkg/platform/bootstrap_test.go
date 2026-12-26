package platform

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

func TestRunBootstrapIdempotentAndNoSecretsInGit(t *testing.T) {
	api, client, _ := fake.New(t)

	var mu sync.Mutex
	orgs := map[string]bool{}
	repos := map[string]bool{}
	files := map[string][]byte{}
	commits := 0
	tokenScopes := map[string]string{}
	mints := 0

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/healthz":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/users/") && strings.HasSuffix(r.URL.Path, "/tokens"):
			var req struct {
				Name   string   `json:"name"`
				Scopes []string `json:"scopes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			prefix, _, _ := strings.Cut(req.Name, "-")
			tokenScopes[prefix] = strings.Join(req.Scopes, ",")
			mints++
			_ = json.NewEncoder(w).Encode(map[string]string{"sha1": "gitea-pat-secret-value-" + prefix})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/homelab":
			if !orgs["homelab"] {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"username": "homelab"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs":
			orgs["homelab"] = true
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/homelab/homelab":
			if !repos["homelab/homelab"] {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"full_name": "homelab/homelab"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs/homelab/repos":
			repos["homelab/homelab"] = true
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/"):
			p := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/homelab/homelab/contents/")
			raw, ok := files[p]
			if !ok {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path":    p,
				"sha":     "sha-" + p,
				"content": base64.StdEncoding.EncodeToString(raw),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/homelab/homelab/contents":
			var req struct {
				Files []struct {
					Operation string `json:"operation"`
					Path      string `json:"path"`
					Content   string `json:"content"`
				} `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, f := range req.Files {
				if f.Operation == "delete" {
					delete(files, f.Path)
					continue
				}
				raw, _ := base64.StdEncoding.DecodeString(f.Content)
				files[f.Path] = raw
			}
			commits++
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "commit-sha"}})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer giteaSrv.Close()

	ready := []byte(`{"status":{"readyReplicas":1}}`)
	api.Set("/apis/apps/v1/namespaces/argocd/statefulsets/argocd-application-controller", ready)
	api.Set("/apis/apps/v1/namespaces/argocd/deployments/argocd-repo-server", ready)

	pm, err := Open(t.TempDir(), ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := RunBootstrap(context.Background(), BootstrapConfig{Manager: pm, K8s: client}); !errors.Is(err, ErrLoadBalancerRequired) {
		t.Fatalf("bootstrap without MetalLB pool = %v, want ErrLoadBalancerRequired", err)
	}
	if _, err := pm.UpdateConfig(func(s *State) error { s.Networking.MetalLBPool = "192.168.50.200-192.168.50.210"; return nil }); err != nil {
		t.Fatal(err)
	}

	argoStubManifest := `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: applications.argoproj.io
spec:
  group: argoproj.io
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-server
spec:
  replicas: 1
`
	cfg := BootstrapConfig{
		Manager:               pm,
		K8s:                   client,
		GiteaExternalURL:      giteaSrv.URL,
		GiteaInternalURL:      DefaultGiteaInternalURL,
		Repo:                  DefaultGiteaRepo,
		BootyURL:              "http://192.168.50.10:8080",
		ArgoCDInstallManifest: []byte(argoStubManifest),
		WaitTimeout:           5 * time.Second,
		PollInterval:          10 * time.Millisecond,
	}

	if err := RunBootstrap(context.Background(), cfg); err != nil {
		t.Fatalf("first RunBootstrap: %v", err)
	}
	st := pm.State()
	if st.Bootstrap.Phase != "ready" {
		t.Fatalf("bootstrap phase = %q, want ready", st.Bootstrap.Phase)
	}
	if commits != 1 {
		t.Fatalf("expected 1 seed commit, got %d", commits)
	}
	if len(api.Applied["/apis/apiextensions.k8s.io/v1/customresourcedefinitions/applications.argoproj.io"]) == 0 {
		t.Fatalf("Argo CD CRD was not installed before root Application")
	}
	if len(api.Applied["/apis/apps/v1/namespaces/argocd/deployments/argocd-server"]) == 0 {
		t.Fatalf("Argo CD namespaced resources were not applied into argocd namespace")
	}
	giteaDeploys := api.Applied["/apis/apps/v1/namespaces/gitea/deployments/gitea"]
	if len(giteaDeploys) == 0 || !strings.Contains(giteaDeploys[0], "gitea admin user create") {
		t.Fatalf("expected gitea bootstrap Deployment to seed admin user via initContainer")
	}
	giteaSvcs := api.Applied["/api/v1/namespaces/gitea/services/gitea-http"]
	if len(giteaSvcs) == 0 || !strings.Contains(giteaSvcs[0], "nodePort: 30300") {
		t.Fatalf("expected gitea-http Service to expose NodePort 30300 for host-network Booty")
	}

	// Verify essential files were seeded and no secret value leaked into Git.
	for _, want := range []string{"renovate.json", "argocd-apps/bootstrap.yaml", "argocd-apps/gitea.yaml", "envoy-gateway/gateway.yaml", "renovate/pr-gate-cronjob.yaml", "renovate/deploy-watchdog-cronjob.yaml"} {
		if _, ok := files[want]; !ok {
			t.Errorf("seeded repo missing %q", want)
		}
	}
	for p, raw := range files {
		if strings.Contains(string(raw), "gitea-pat-secret-value") {
			t.Fatalf("secret token leaked into Git file %s", p)
		}
	}

	// Verify Argo CD root app and K8s secrets were applied.
	if len(api.Applied["/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/homelab-apps"]) == 0 {
		t.Fatalf("homelab-apps bootstrap Application was not applied")
	}
	ren, err := client.GetSecret(context.Background(), "renovate", "renovate-token")
	if err != nil {
		t.Fatalf("renovate-token secret missing: %v", err)
	}
	argo, err := client.GetSecret(context.Background(), "argocd", "gitea-repo-secret")
	if err != nil {
		t.Fatalf("gitea-repo-secret missing: %v", err)
	}
	if string(ren.Data["token"]) != "gitea-pat-secret-value-renovate" || string(argo.Data["password"]) != "gitea-pat-secret-value-argocd" ||
		pm.GiteaToken() != "gitea-pat-secret-value-booty" {
		t.Fatalf("consumers do not have their own tokens: renovate %q argocd %q booty %q", ren.Data["token"], argo.Data["password"], pm.GiteaToken())
	}
	wantScopes := map[string]string{
		"booty":    "write:repository,write:organization,write:issue",
		"argocd":   "read:repository",
		"renovate": "write:repository,write:issue,read:user,read:organization",
	}
	for k, v := range wantScopes {
		if tokenScopes[k] != v {
			t.Errorf("%s token scopes %q, want %q", k, tokenScopes[k], v)
		}
	}
	minted := mints

	// Running RunBootstrap a second time must be a no-op commit (idempotent).
	if err := RunBootstrap(context.Background(), cfg); err != nil {
		t.Fatalf("second RunBootstrap: %v", err)
	}
	if commits != 1 {
		t.Fatalf("expected second RunBootstrap to skip unchanged files (commits=%d)", commits)
	}
	if mints != minted {
		t.Fatalf("second RunBootstrap minted new tokens: %v", tokenScopes)
	}
}

// B14: Booty's Applications use ServerSideApply=true. Before 3.6, Argo CD's
// default diff for those uses a compiled-in schema that lags the Kubernetes
// release k0s installs, so every app with a Deployment stays Sync Unknown.
// From 3.6 the default is Server-Side Diff.
func TestArgoCDInstallVersionUsesServerSideDiff(t *testing.T) {
	m := regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`).FindStringSubmatch(ArgoCDInstallVersion)
	if m == nil {
		t.Fatalf("ArgoCDInstallVersion %q is not a release tag vMAJOR.MINOR.PATCH", ArgoCDInstallVersion)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 3 || major == 3 && minor < 6 {
		t.Errorf("ArgoCDInstallVersion %s is older than v3.6.0, the first release that diffs ServerSideApply apps with Server-Side Diff by default (B14)", ArgoCDInstallVersion)
	}
	if want := "/" + ArgoCDInstallVersion + "/manifests/install.yaml"; !strings.Contains(DefaultArgoCDInstallURL, want) {
		t.Errorf("DefaultArgoCDInstallURL %s does not contain %s", DefaultArgoCDInstallURL, want)
	}
}
