package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/platform"
	"gopkg.in/yaml.v3"
)

const (
	AppsStateFileName  = "apps.json"
	ReposStateFileName = "helm-repos.json"
)

var validAppNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// InstalledApp describes a user-installed application tracked in Booty's local
// registry and backed by GitOps manifests in homelab/homelab.
type InstalledApp struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	Source      string `json:"source"` // curated, artifacthub, custom
	PresetID    string `json:"presetId,omitempty"`
	RepoURL     string `json:"repoURL"`
	Chart       string `json:"chart"`
	Version     string `json:"version"`
	ValuesYAML  string `json:"valuesYAML,omitempty"`
	Expose      bool   `json:"expose"`
	Hostname    string `json:"hostname,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
	ServicePort int    `json:"servicePort,omitempty"`
	Stateful    bool   `json:"stateful,omitempty"`
	InstalledAt string `json:"installedAt"`
	UpdatedAt   string `json:"updatedAt"`
	CommitSHA   string `json:"commitSHA,omitempty"`
}

// AppRuntimeStatus enriches an InstalledApp with live Argo CD sync/health,
// pod counts, and pending Renovate PRs.
type AppRuntimeStatus struct {
	InstalledApp
	SyncStatus   string         `json:"syncStatus,omitempty"`
	HealthStatus string         `json:"healthStatus,omitempty"`
	ReadyPods    int            `json:"readyPods"`
	TotalPods    int            `json:"totalPods"`
	OpenPRs      []AppPendingPR `json:"openPRs,omitempty"`
}

// AppPendingPR summarizes an open Renovate PR affecting an app.
type AppPendingPR struct {
	Number  int64    `json:"number"`
	Title   string   `json:"title"`
	HTMLURL string   `json:"htmlURL"`
	Labels  []string `json:"labels,omitempty"`
}

// InstallRequest is the payload accepted by POST /apps.
type InstallRequest struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace,omitempty"`
	Source      string `json:"source,omitempty"`
	PresetID    string `json:"presetId,omitempty"`
	RepoURL     string `json:"repoURL"`
	Chart       string `json:"chart"`
	Version     string `json:"version"`
	ValuesYAML  string `json:"valuesYAML,omitempty"`
	Expose      bool   `json:"expose"`
	Hostname    string `json:"hostname,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
	ServicePort int    `json:"servicePort,omitempty"`
	Stateful    bool   `json:"stateful,omitempty"`
}

// UpdateRequest is the payload accepted by PUT /apps/{name}.
type UpdateRequest struct {
	Version     string  `json:"version,omitempty"`
	ValuesYAML  *string `json:"valuesYAML,omitempty"`
	Expose      *bool   `json:"expose,omitempty"`
	Hostname    *string `json:"hostname,omitempty"`
	ServiceName *string `json:"serviceName,omitempty"`
	ServicePort *int    `json:"servicePort,omitempty"`
	Stateful    *bool   `json:"stateful,omitempty"`
}

// Manager coordinates app installation, updates, removal, custom Helm repos,
// Artifact Hub lookups, and live runtime status aggregation.
type Manager struct {
	mu           sync.RWMutex
	dir          string
	apps         map[string]InstalledApp
	inFlight     map[string]bool
	repos        map[string]HelmRepo
	ArtifactHub  *ArtifactHubClient
	Platform     *platform.Manager
	GiteaURL     string // external URL Booty uses to commit to Gitea
	GiteaRepo    string // owner/repo (default homelab/homelab)
	InternalRepo string // cluster-internal .git URL written into Argo CD Applications
}

// Open loads or initializes the persisted app & custom Helm repo registries
// under dir (typically --dataDir/platform).
func Open(dir string, pm *platform.Manager) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating catalog dir: %w", err)
	}
	m := &Manager{
		dir:          dir,
		apps:         map[string]InstalledApp{},
		inFlight:     map[string]bool{},
		repos:        map[string]HelmRepo{},
		ArtifactHub:  NewArtifactHubClient(os.Getenv("BOOTY_ARTIFACTHUB_URL")),
		Platform:     pm,
		GiteaURL:     platform.DefaultGiteaInternalURL,
		GiteaRepo:    platform.DefaultGiteaRepo,
		InternalRepo: platform.DefaultGiteaInternalURL + "/" + platform.DefaultGiteaRepo + ".git",
	}
	if raw, err := os.ReadFile(filepath.Join(dir, AppsStateFileName)); err == nil {
		var list []InstalledApp
		if err := json.Unmarshal(raw, &list); err == nil {
			for _, a := range list {
				if a.Name != "" {
					m.apps[a.Name] = a
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, ReposStateFileName)); err == nil {
		var list []HelmRepo
		if err := json.Unmarshal(raw, &list); err == nil {
			for _, r := range list {
				if r.Name != "" {
					m.repos[r.Name] = r
				}
			}
		}
	}
	return m, nil
}

func (m *Manager) saveAppsLocked() error {
	list := make([]InstalledApp, 0, len(m.apps))
	for _, a := range m.apps {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, AppsStateFileName), append(raw, '\n'), 0o600)
}

func (m *Manager) saveReposLocked() error {
	list := make([]HelmRepo, 0, len(m.repos))
	for _, r := range m.repos {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, ReposStateFileName), append(raw, '\n'), 0o600)
}

// ListRepos returns all user-registered custom Helm repositories.
func (m *Manager) ListRepos() []HelmRepo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]HelmRepo, 0, len(m.repos))
	for _, r := range m.repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// AddRepo validates and persists a custom HTTP or OCI Helm repository.
func (m *Manager) AddRepo(name, repoURL string) (HelmRepo, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !validAppNameRe.MatchString(name) {
		return HelmRepo{}, fmt.Errorf("invalid repo name %q (lowercase alphanumeric and hyphens only)", name)
	}
	oci, cleaned, err := ValidateHelmRepoURL(repoURL)
	if err != nil {
		return HelmRepo{}, err
	}
	repo := HelmRepo{
		Name:    name,
		URL:     cleaned,
		OCI:     oci,
		AddedAt: time.Now().UTC().Format(time.RFC3339),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.repos[name] = repo
	if err := m.saveReposLocked(); err != nil {
		return HelmRepo{}, err
	}
	return repo, nil
}

// DeleteRepo removes a registered custom Helm repository.
func (m *Manager) DeleteRepo(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.repos[name]; !ok {
		return os.ErrNotExist
	}
	delete(m.repos, name)
	return m.saveReposLocked()
}

// ListInstalled returns all installed apps (without live K8s status).
func (m *Manager) ListInstalled() []InstalledApp {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]InstalledApp, 0, len(m.apps))
	for _, a := range m.apps {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetInstalled fetches a single installed app record.
func (m *Manager) GetInstalled(name string) (InstalledApp, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.apps[name]
	return a, ok
}

// Install validates req, applies curated preset defaults if PresetID is set,
// renders GitOps manifests (Argo CD Application, values.yaml, optional
// HTTPRoute), commits them to Gitea (when bootstrapped), and saves local state.
func (m *Manager) Install(ctx context.Context, req InstallRequest) (InstalledApp, error) {
	if req.PresetID != "" {
		preset, ok := FindCurated(req.PresetID)
		if !ok {
			return InstalledApp{}, fmt.Errorf("unknown curated preset %q", req.PresetID)
		}
		if req.Name == "" {
			req.Name = preset.ID
		}
		if req.Namespace == "" {
			req.Namespace = preset.Namespace
		}
		if req.RepoURL == "" {
			req.RepoURL = preset.RepoURL
		}
		if req.Chart == "" {
			req.Chart = preset.Chart
		}
		if req.Version == "" {
			req.Version = preset.Version
		}
		if req.ValuesYAML == "" {
			req.ValuesYAML = preset.DefaultValues
		}
		if req.ServiceName == "" {
			req.ServiceName = preset.ServiceName
		}
		if req.ServicePort == 0 {
			req.ServicePort = preset.ServicePort
		}
		if !req.Stateful {
			req.Stateful = preset.Stateful
		}
		if req.Source == "" {
			req.Source = "curated"
		}
		if req.Expose && req.Hostname == "" && m.Platform != nil {
			req.Hostname = m.Platform.State().ServiceHost(preset.DefaultSubhost)
		}
	}

	req.Name = strings.ToLower(strings.TrimSpace(req.Name))
	if !validAppNameRe.MatchString(req.Name) || len(req.Name) > 63 {
		return InstalledApp{}, fmt.Errorf("invalid app name %q (lowercase DNS label required)", req.Name)
	}
	if req.Namespace == "" {
		req.Namespace = req.Name
	}
	if !validAppNameRe.MatchString(req.Namespace) {
		return InstalledApp{}, fmt.Errorf("invalid namespace %q", req.Namespace)
	}
	if _, cleanedURL, err := ValidateHelmRepoURL(req.RepoURL); err != nil {
		return InstalledApp{}, err
	} else {
		req.RepoURL = cleanedURL
	}
	req.Chart = strings.TrimSpace(req.Chart)
	req.Version = strings.TrimSpace(req.Version)
	if req.Chart == "" || req.Version == "" {
		return InstalledApp{}, errors.New("chart and version are required")
	}
	if strings.ContainsAny(req.Chart, "\r\n \t") || strings.ContainsAny(req.Version, "\r\n \t") {
		return InstalledApp{}, errors.New("chart and version must not contain whitespace or control characters")
	}
	if err := validateYAML(req.ValuesYAML); err != nil {
		return InstalledApp{}, fmt.Errorf("invalid valuesYAML: %w", err)
	}
	if req.Expose {
		if req.Hostname == "" && m.Platform != nil {
			req.Hostname = m.Platform.State().ServiceHost(req.Name)
		}
		if err := platform.ValidateDomain(req.Hostname); err != nil {
			return InstalledApp{}, err
		}
		if req.ServiceName == "" {
			req.ServiceName = req.Name
		}
		if !validAppNameRe.MatchString(req.ServiceName) || len(req.ServiceName) > 63 {
			return InstalledApp{}, fmt.Errorf("invalid serviceName %q (lowercase DNS label required)", req.ServiceName)
		}
		if req.ServicePort <= 0 {
			req.ServicePort = 80
		}
	}
	if req.Source == "" {
		req.Source = "custom"
	}

	m.mu.Lock()
	if _, exists := m.apps[req.Name]; exists || m.inFlight[req.Name] {
		m.mu.Unlock()
		return InstalledApp{}, fmt.Errorf("app %q is already installed", req.Name)
	}
	m.inFlight[req.Name] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.inFlight, req.Name)
		m.mu.Unlock()
	}()

	now := time.Now().UTC().Format(time.RFC3339)
	app := InstalledApp{
		Name:        req.Name,
		Namespace:   req.Namespace,
		Source:      req.Source,
		PresetID:    req.PresetID,
		RepoURL:     req.RepoURL,
		Chart:       req.Chart,
		Version:     req.Version,
		ValuesYAML:  req.ValuesYAML,
		Expose:      req.Expose,
		Hostname:    req.Hostname,
		ServiceName: req.ServiceName,
		ServicePort: req.ServicePort,
		Stateful:    req.Stateful,
		InstalledAt: now,
		UpdatedAt:   now,
	}

	sha, err := m.commitApp(ctx, app, nil, fmt.Sprintf("feat(apps): install %s %s", app.Name, app.Version))
	if err != nil {
		return InstalledApp{}, err
	}
	app.CommitSHA = sha

	m.mu.Lock()
	m.apps[app.Name] = app
	err = m.saveAppsLocked()
	m.mu.Unlock()
	if err != nil {
		return InstalledApp{}, err
	}
	return app, nil
}

// Update modifies an installed app's chart version, values.yaml, or exposure
// settings and commits the updated manifests to Gitea.
func (m *Manager) Update(ctx context.Context, name string, req UpdateRequest) (InstalledApp, error) {
	m.mu.RLock()
	app, ok := m.apps[name]
	m.mu.RUnlock()
	if !ok {
		return InstalledApp{}, os.ErrNotExist
	}

	// Renovate (or an operator) may have bumped the chart version or values
	// in Git since apps.json was written; start from Git so an unrelated edit
	// does not downgrade the app.
	if err := m.refreshFromGit(ctx, &app, req.Version == "", req.ValuesYAML == nil); err != nil {
		return InstalledApp{}, err
	}
	if req.Version != "" {
		ver := strings.TrimSpace(req.Version)
		if strings.ContainsAny(ver, "\r\n \t") {
			return InstalledApp{}, errors.New("version must not contain whitespace or control characters")
		}
		app.Version = ver
	}
	if req.ValuesYAML != nil {
		if err := validateYAML(*req.ValuesYAML); err != nil {
			return InstalledApp{}, fmt.Errorf("invalid valuesYAML: %w", err)
		}
		app.ValuesYAML = *req.ValuesYAML
	}
	if req.Expose != nil {
		app.Expose = *req.Expose
	}
	if req.Hostname != nil {
		h := strings.TrimSpace(*req.Hostname)
		if err := platform.ValidateDomain(h); err != nil {
			return InstalledApp{}, err
		}
		app.Hostname = h
	}
	if req.ServiceName != nil {
		svc := strings.TrimSpace(*req.ServiceName)
		if svc != "" && (!validAppNameRe.MatchString(svc) || len(svc) > 63) {
			return InstalledApp{}, fmt.Errorf("invalid serviceName %q (lowercase DNS label required)", svc)
		}
		app.ServiceName = svc
	}
	if req.ServicePort != nil && *req.ServicePort > 0 {
		app.ServicePort = *req.ServicePort
	}
	if req.Stateful != nil {
		app.Stateful = *req.Stateful
	}
	if app.Expose && app.Hostname == "" && m.Platform != nil {
		app.Hostname = m.Platform.State().ServiceHost(app.Name)
	}
	app.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	var deletes []string
	if !app.Expose {
		deletes = append(deletes, fmt.Sprintf("envoy-gateway/routes/%s.yaml", app.Name))
	}
	sha, err := m.commitApp(ctx, app, deletes, fmt.Sprintf("chore(apps): update %s (%s)", app.Name, app.Version))
	if err != nil {
		return InstalledApp{}, err
	}
	if sha != "" {
		app.CommitSHA = sha
	}

	m.mu.Lock()
	m.apps[app.Name] = app
	err = m.saveAppsLocked()
	m.mu.Unlock()
	if err != nil {
		return InstalledApp{}, err
	}
	return app, nil
}

// Uninstall removes an app's GitOps manifests from Gitea and deletes it from
// Booty's local registry.
func (m *Manager) Uninstall(ctx context.Context, name string) error {
	m.mu.RLock()
	_, ok := m.apps[name]
	m.mu.RUnlock()
	if !ok {
		return os.ErrNotExist
	}
	deletes := []string{
		fmt.Sprintf("argocd-apps/%s.yaml", name),
		fmt.Sprintf("apps/%s/values.yaml", name),
		fmt.Sprintf("envoy-gateway/routes/%s.yaml", name),
	}
	if gc := m.giteaClient(); gc != nil {
		if _, err := gc.UpsertFiles(ctx, m.giteaRepo(), "main",
			fmt.Sprintf("chore(apps): uninstall %s", name),
			gitea.Author{Name: "booty", Email: "booty@homelab.local"},
			nil, deletes,
		); err != nil {
			return fmt.Errorf("committing uninstall to gitea: %w", err)
		}
	}
	m.mu.Lock()
	delete(m.apps, name)
	err := m.saveAppsLocked()
	m.mu.Unlock()
	return err
}

// RenderAppFiles builds the GitOps files for a single InstalledApp.
func (m *Manager) RenderAppFiles(app InstalledApp) map[string][]byte {
	values := app.ValuesYAML
	if strings.TrimSpace(values) == "" {
		values = "{}\n"
	}
	repoURL := m.InternalRepo
	if repoURL == "" {
		repoURL = platform.DefaultGiteaInternalURL + "/" + m.giteaRepo() + ".git"
	}
	chartRepo := app.RepoURL
	if strings.HasPrefix(strings.ToLower(chartRepo), "oci://") {
		// Argo CD expects OCI repoURL without the oci:// scheme prefix and
		// without duplicating the trailing /<chart> segment when chart is set.
		chartRepo = chartRepo[len("oci://"):]
		if suffix := "/" + app.Chart; app.Chart != "" && strings.HasSuffix(chartRepo, suffix) {
			chartRepo = strings.TrimSuffix(chartRepo, suffix)
		}
	}

	argoApp := fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %q
  namespace: argocd
  labels:
    booty.homelab/managed: "true"
    booty.homelab/stateful: "%t"
  finalizers:
    - resources-finalizer.argocd.argoproj.io
spec:
  project: default
  sources:
    - repoURL: %q
      chart: %q
      targetRevision: %q
      helm:
        releaseName: %q
        valueFiles:
          - $values/apps/%s/values.yaml
    - repoURL: %q
      targetRevision: main
      ref: values
  destination:
    server: https://kubernetes.default.svc
    namespace: %q
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
`, app.Name, app.Stateful, chartRepo, app.Chart, app.Version, app.Name, app.Name, repoURL, app.Namespace)

	files := map[string][]byte{
		fmt.Sprintf("argocd-apps/%s.yaml", app.Name): []byte(argoApp),
		fmt.Sprintf("apps/%s/values.yaml", app.Name): []byte(values),
	}
	if app.Expose && app.Hostname != "" {
		svc := app.ServiceName
		if svc == "" {
			svc = app.Name
		}
		port := app.ServicePort
		if port <= 0 {
			port = 80
		}
		files[fmt.Sprintf("envoy-gateway/routes/%s.yaml", app.Name)] = []byte(
			platform.RenderHTTPRoute(app.Name, app.Namespace, svc, port, app.Hostname),
		)
	}
	return files
}

// UpsertAppSecret writes sensitive key-value pairs directly into a Kubernetes
// Secret inside the app's namespace (never committed to Git).
func (m *Manager) UpsertAppSecret(ctx context.Context, client *k8s.Client, appName, secretName string, data map[string]string) error {
	if client == nil {
		return errors.New("kubernetes client unavailable")
	}
	app, ok := m.GetInstalled(appName)
	if !ok {
		return os.ErrNotExist
	}
	if secretName == "" {
		secretName = appName + "-secrets"
	}
	if !validAppNameRe.MatchString(secretName) {
		return fmt.Errorf("invalid secret name %q", secretName)
	}
	if err := client.ApplyYAML(ctx, []byte(fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", app.Namespace)), "booty"); err != nil {
		return err
	}
	// Merge with existing keys: the upsert replaces the whole Secret, so
	// saving one key must not drop the others. An empty value deletes a key.
	raw := map[string][]byte{}
	existing, err := client.GetSecret(ctx, app.Namespace, secretName)
	switch {
	case err == nil:
		for k, v := range existing.Data {
			raw[k] = v
		}
	case !k8s.IsNotFound(err):
		return fmt.Errorf("reading secret %s/%s: %w", app.Namespace, secretName, err)
	}
	for k, v := range data {
		if v == "" {
			delete(raw, k)
			continue
		}
		raw[k] = []byte(v)
	}
	return client.UpsertSecret(ctx, k8s.Secret{
		Namespace: app.Namespace,
		Name:      secretName,
		Labels:    map[string]string{"booty.homelab/app": app.Name, "booty.homelab/managed": "true"},
		Data:      raw,
	})
}

// ListWithStatus enriches all installed apps with live Argo CD Application
// health/sync status, pod readiness counts, and matching open Renovate PRs.
func (m *Manager) ListWithStatus(ctx context.Context, client *k8s.Client) []AppRuntimeStatus {
	installed := m.ListInstalled()
	out := make([]AppRuntimeStatus, len(installed))
	for i, a := range installed {
		out[i] = AppRuntimeStatus{InstalledApp: a}
	}
	if len(installed) == 0 {
		return out
	}

	// 1. Live Argo CD Application status & pod counts (best-effort).
	if client != nil {
		var appList struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Status struct {
					Sync struct {
						Status string `json:"status"`
					} `json:"sync"`
					Health struct {
						Status string `json:"status"`
					} `json:"health"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := client.ListResources(ctx, "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications", &appList); err == nil {
			byName := map[string][2]string{}
			for _, it := range appList.Items {
				byName[it.Metadata.Name] = [2]string{it.Status.Sync.Status, it.Status.Health.Status}
			}
			for i := range out {
				if st, ok := byName[out[i].Name]; ok {
					out[i].SyncStatus = st[0]
					out[i].HealthStatus = st[1]
				}
			}
		}

		var podList struct {
			Items []struct {
				Metadata struct {
					Namespace string `json:"namespace"`
				} `json:"metadata"`
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := client.ListResources(ctx, "/api/v1/pods", &podList); err == nil {
			totals := map[string]int{}
			readys := map[string]int{}
			for _, p := range podList.Items {
				totals[p.Metadata.Namespace]++
				for _, c := range p.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
						readys[p.Metadata.Namespace]++
						break
					}
				}
			}
			for i := range out {
				out[i].TotalPods = totals[out[i].Namespace]
				out[i].ReadyPods = readys[out[i].Namespace]
			}
		}
	}

	// 2. Open Renovate PRs matching each app (best-effort).
	if gc := m.giteaClient(); gc != nil {
		if prs, err := gc.ListPullRequests(ctx, m.giteaRepo(), "open", 0); err == nil {
			for _, pr := range prs {
				lowerTitle := strings.ToLower(pr.Title)
				labels := make([]string, 0, len(pr.Labels))
				for _, l := range pr.Labels {
					labels = append(labels, l.Name)
				}
				for i := range out {
					if strings.Contains(lowerTitle, strings.ToLower(out[i].Name)) ||
						strings.Contains(lowerTitle, strings.ToLower(out[i].Chart)) {
						out[i].OpenPRs = append(out[i].OpenPRs, AppPendingPR{
							Number:  pr.Number,
							Title:   pr.Title,
							HTMLURL: pr.HTMLURL,
							Labels:  labels,
						})
					}
				}
			}
		}
	}

	return out
}

// refreshFromGit overwrites app.Version and/or app.ValuesYAML with the
// current contents of the GitOps repo, when present.
func (m *Manager) refreshFromGit(ctx context.Context, app *InstalledApp, version, values bool) error {
	gc := m.giteaClient()
	if gc == nil || (!version && !values) {
		return nil
	}
	if version {
		entry, err := gc.GetFile(ctx, m.giteaRepo(), fmt.Sprintf("argocd-apps/%s.yaml", app.Name), "main")
		switch {
		case errors.Is(err, gitea.ErrNotFound):
		case err != nil:
			return fmt.Errorf("reading %s Application from Git: %w", app.Name, err)
		default:
			raw, err := entry.Decoded()
			if err != nil {
				return err
			}
			if v := chartTargetRevision(raw, app.Chart); v != "" {
				app.Version = v
			}
		}
	}
	if values {
		entry, err := gc.GetFile(ctx, m.giteaRepo(), fmt.Sprintf("apps/%s/values.yaml", app.Name), "main")
		switch {
		case errors.Is(err, gitea.ErrNotFound):
		case err != nil:
			return fmt.Errorf("reading %s values from Git: %w", app.Name, err)
		default:
			raw, err := entry.Decoded()
			if err != nil {
				return err
			}
			app.ValuesYAML = string(raw)
		}
	}
	return nil
}

// chartTargetRevision returns spec.sources[].targetRevision for the source
// whose chart matches, or "" when it cannot be determined.
func chartTargetRevision(appYAML []byte, chart string) string {
	var doc struct {
		Spec struct {
			Source  *argoSource  `yaml:"source"`
			Sources []argoSource `yaml:"sources"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(appYAML, &doc); err != nil {
		return ""
	}
	srcs := doc.Spec.Sources
	if doc.Spec.Source != nil {
		srcs = append(srcs, *doc.Spec.Source)
	}
	for _, s := range srcs {
		if s.Chart != "" && s.Chart == chart {
			return strings.TrimSpace(s.TargetRevision)
		}
	}
	return ""
}

type argoSource struct {
	Chart          string `yaml:"chart"`
	TargetRevision string `yaml:"targetRevision"`
}

func (m *Manager) commitApp(ctx context.Context, app InstalledApp, deletes []string, message string) (string, error) {
	gc := m.giteaClient()
	if gc == nil {
		return "", nil
	}
	files := m.RenderAppFiles(app)
	return gc.UpsertFiles(ctx, m.giteaRepo(), "main", message, gitea.Author{
		Name:  "booty",
		Email: "booty@homelab.local",
	}, files, deletes)
}

func (m *Manager) giteaClient() *gitea.Client {
	if m.Platform == nil {
		return nil
	}
	tok := m.Platform.GiteaToken()
	if tok == "" {
		return nil
	}
	u := m.GiteaURL
	if u == "" {
		u = platform.DefaultGiteaInternalURL
	}
	return gitea.New(u, tok)
}

func (m *Manager) giteaRepo() string {
	if m.GiteaRepo != "" {
		return m.GiteaRepo
	}
	return platform.DefaultGiteaRepo
}

func validateYAML(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var node yaml.Node
	return yaml.Unmarshal([]byte(s), &node)
}
