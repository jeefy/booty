package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/gitea"
)

const (
	// GiteaTokenFileName stores Booty's own Gitea API token inside
	// --dataDir/platform/ (0600, hidden from /data/).
	GiteaTokenFileName = "gitea.token"

	// Pinned Day-0 Gitea bootstrap image (adopted by Argo CD afterwards).
	GiteaBootstrapImage = "gitea/gitea:1.22.6-rootless"

	// DefaultGiteaNodePort exposes Day-0 Gitea to host-network Booty services.
	DefaultGiteaNodePort = 30300

	// DefaultGiteaHostURL is the loopback NodePort URL used by host-network Booty.
	DefaultGiteaHostURL = "http://127.0.0.1:30300"

	// ArgoCDInstallVersion pins the Argo CD release that Day-0 installs and
	// that the self-managed argocd/kustomization.yaml renders
	// (core_manifests.go). It must be v3.6.0 or later: Booty's Applications
	// use ServerSideApply=true, and 3.6 is the first release that diffs those
	// with Server-Side Diff by default. Earlier releases default to a
	// structured-merge diff whose compiled-in schema lags Kubernetes (B14).
	// The two democratic-csi Applications opt out with compare-options
	// ServerSideDiff=false (defect Z5, storage_templates.go). From 3.6 that
	// selects the client-side diff, not the structured-merge diff 3.6
	// dropped, so B14 does not come back for them. Recheck the opt-out when
	// bumping: argoproj/argo-cd#29348 tracks the server-side diff of
	// immutable fields.
	ArgoCDInstallVersion = "v3.6.7"

	// DefaultArgoCDInstallURL is the pinned upstream Argo CD install manifest applied
	// during Day-0 bootstrap before the root Application CR is created.
	DefaultArgoCDInstallURL = "https://raw.githubusercontent.com/argoproj/argo-cd/" + ArgoCDInstallVersion + "/manifests/install.yaml"
)

// GiteaToken returns Booty's saved Gitea API token, or "" if not yet seeded.
func (m *Manager) GiteaToken() string {
	data, err := os.ReadFile(filepath.Join(m.dir, GiteaTokenFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// SaveGiteaToken persists Booty's Gitea API token atomically with mode 0600.
func (m *Manager) SaveGiteaToken(tok string) error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, GiteaTokenFileName), []byte(strings.TrimSpace(tok)+"\n"), 0o600)
}

// BootstrapConfig supplies the dependencies for running Day-0 platform
// bootstrap against a live (or fake) Kubernetes API and Gitea endpoint.
type BootstrapConfig struct {
	Manager               *Manager
	K8s                   *k8s.Client
	GiteaExternalURL      string       // URL Booty uses to reach Gitea REST API during bootstrap
	GiteaInternalURL      string       // Cluster-internal Gitea URL written into Argo CD / Renovate manifests
	Repo                  string       // e.g. homelab/homelab
	BootyURL              string       // e.g. http://192.168.50.10:8080
	BootyImage            string       // container image for pr-gate / deploy-watchdog CronJobs
	NotifyToken           string       // bearer token for /alerts/notify, stored in renovate/booty-notify-token
	ArgoCDInstallURL      string       // optional override for Argo CD Day-0 install manifest URL
	ArgoCDInstallManifest []byte       // optional pre-loaded Argo CD install manifest (for offline/tests)
	HTTPClient            *http.Client // optional HTTP client for fetching Argo CD manifest
	WaitTimeout           time.Duration
	PollInterval          time.Duration
	// StartedAt is the startedAt MarkBootstrapRunning recorded when the API
	// accepted this run. RunBootstrap keeps it and, should a precheck fail,
	// marks the run failed. Empty: RunBootstrap stamps its own.
	StartedAt string
}

// MarkBootstrapRunning records that a bootstrap run was accepted: phase
// running, a new startedAt, and no result of an earlier run. The bootstrap
// API calls it before it answers 202, so a client polling right after the
// answer sees this run and never the previous one (B3). It returns the new
// startedAt for BootstrapConfig.StartedAt.
//
// It refuses a run that RequireBootstrapGiteaDB refuses. That check must be
// made here, under the lock that sets the phase: once the phase is running,
// RunBootstrap's own check passes (D-B4).
func (m *Manager) MarkBootstrapRunning() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := RequireBootstrapGiteaDB(m.state); err != nil {
		return "", fmt.Errorf("bootstrap: %w", err)
	}
	// saveStateLocked may record Networking.SimpleDomain (D-B8), so a failed
	// save rolls back the whole state.
	prev := m.state
	b := prev.Bootstrap
	b.Phase = "running"
	b.StartedAt = m.nowFunc().UTC().Format(time.RFC3339)
	b.CompletedAt = ""
	b.LastError = ""
	b.Steps = nil
	m.state.Bootstrap = b
	if err := m.saveStateLocked(); err != nil {
		m.state = prev
		return "", err
	}
	return b.StartedAt, nil
}

// RunBootstrap executes the idempotent Day-0 platform bootstrap state machine,
// updating persisted BootstrapState after every step. It is safe to re-run
// after partial failures or restarts.
func RunBootstrap(ctx context.Context, cfg BootstrapConfig) error {
	if cfg.Manager == nil {
		return errors.New("bootstrap: platform manager is nil")
	}
	if cfg.K8s == nil {
		return errors.New("bootstrap: k8s client is nil")
	}
	if cfg.GiteaInternalURL == "" {
		cfg.GiteaInternalURL = DefaultGiteaInternalURL
	}
	if cfg.GiteaExternalURL == "" {
		cfg.GiteaExternalURL = cfg.GiteaInternalURL
	}
	prev := cfg.Manager.State().Bootstrap
	if cfg.Repo == "" {
		cfg.Repo = nonEmptyOr(prev.Repo, DefaultGiteaRepo)
	}
	var imageSource string
	cfg.BootyImage, imageSource = resolveBootyImage(cfg.BootyImage, prev)
	if cfg.WaitTimeout <= 0 {
		cfg.WaitTimeout = 3 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}

	if err := bootstrapPrechecks(cfg); err != nil {
		if cfg.StartedAt != "" {
			// The API already reported this run as running.
			b := cfg.Manager.State().Bootstrap
			b.Phase = "failed"
			b.LastError = err.Error()
			if perr := cfg.Manager.UpdateBootstrap(b); perr != nil {
				slog.Warn("persisting bootstrap state failed", "error", perr)
			}
		}
		return err
	}
	org, repoName, _ := strings.Cut(cfg.Repo, "/")

	stepNames := []string{
		"cluster-ready",
		"storage",
		"gitea-bootstrap",
		"gitops-seed",
		"argocd-bootstrap",
	}
	startedAt := cfg.StartedAt
	if startedAt == "" {
		startedAt = time.Now().UTC().Format(time.RFC3339)
	}
	bs := BootstrapState{
		Phase:            "running",
		StartedAt:        startedAt,
		Steps:            make([]BootstrapStep, len(stepNames)),
		Repo:             cfg.Repo,
		BootyImage:       cfg.BootyImage,
		BootyImageSource: imageSource,
	}
	for i, name := range stepNames {
		bs.Steps[i] = BootstrapStep{Name: name, Status: "pending"}
	}
	persist := func() {
		if err := cfg.Manager.UpdateBootstrap(bs); err != nil {
			slog.Warn("persisting bootstrap state failed", "error", err)
		}
	}
	runStep := func(idx int, fn func() error) error {
		bs.Steps[idx].Status = "running"
		bs.Steps[idx].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		persist()
		if err := fn(); err != nil {
			bs.Steps[idx].Status = "failed"
			bs.Steps[idx].Message = err.Error()
			bs.Steps[idx].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			bs.Phase = "failed"
			bs.LastError = fmt.Sprintf("%s: %v", bs.Steps[idx].Name, err)
			persist()
			return err
		}
		bs.Steps[idx].Status = "ready"
		bs.Steps[idx].Message = ""
		bs.Steps[idx].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		persist()
		return nil
	}

	// Step 0: cluster-ready
	if err := runStep(0, func() error {
		return pollUntil(ctx, cfg.WaitTimeout, cfg.PollInterval, func() error {
			return cfg.K8s.Readyz(ctx)
		})
	}); err != nil {
		return err
	}

	// Step 1: storage (local-path default StorageClass)
	if err := runStep(1, func() error {
		return cfg.K8s.ApplyYAML(ctx, LocalPathManifest(LocalPathStorageDir), "booty")
	}); err != nil {
		return err
	}

	// Step 2: gitea-bootstrap (admin Secret + lean Gitea Deployment/Service + wait /api/healthz)
	var adminUser, adminPass string
	if err := runStep(2, func() error {
		u, p, err := ensureGiteaAdminSecret(ctx, cfg.K8s)
		if err != nil {
			return err
		}
		adminUser, adminPass = u, p
		// Apply only when absent: once Argo CD owns gitea/gitea.yaml, a
		// bootstrap re-run must not fight it (e.g. revert Postgres to SQLite).
		depPath, err := k8s.ResourcePath("apps/v1", "Deployment", "gitea", "gitea")
		if err != nil {
			return err
		}
		var dep struct{}
		switch err := cfg.K8s.GetResource(ctx, depPath, &dep); {
		case err == nil:
		case k8s.IsNotFound(err):
			if err := cfg.K8s.ApplyYAML(ctx, RenderGiteaManifest(dayZeroGiteaState(cfg.Manager.State())), "booty"); err != nil {
				return err
			}
		default:
			return fmt.Errorf("checking Gitea deployment: %w", err)
		}
		gc := gitea.NewBasic(cfg.GiteaExternalURL, adminUser, adminPass)
		return pollUntil(ctx, cfg.WaitTimeout, cfg.PollInterval, func() error {
			return gc.Healthz(ctx)
		})
	}); err != nil {
		return err
	}

	// Step 3: gitops-seed (org/repo + scoped tokens + K8s Secrets + initial commit)
	var repoURL string
	if err := runStep(3, func() error {
		basic := gitea.NewBasic(cfg.GiteaExternalURL, adminUser, adminPass)
		tok := cfg.Manager.GiteaToken()
		if tok == "" {
			var err error
			tok, err = basic.CreateToken(ctx, adminUser, fmt.Sprintf("booty-%d", time.Now().Unix()), giteaBootyScopes)
			if err != nil {
				return fmt.Errorf("minting booty gitea token: %w", err)
			}
			if err := cfg.Manager.SaveGiteaToken(tok); err != nil {
				return err
			}
		}

		gc := gitea.New(cfg.GiteaExternalURL, tok)
		if err := gc.EnsureOrg(ctx, org, "Booty Homelab GitOps"); err != nil {
			return fmt.Errorf("ensuring org %s: %w", org, err)
		}
		if _, err := gc.EnsureRepo(ctx, org, repoName, "Homelab cluster GitOps repository managed by Booty"); err != nil {
			return fmt.Errorf("ensuring repo %s: %w", cfg.Repo, err)
		}

		repoURL = strings.TrimRight(cfg.GiteaInternalURL, "/") + "/" + cfg.Repo + ".git"

		// Provision K8s Secrets for Argo CD and Renovate (never committed to Git).
		if err := cfg.K8s.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: argocd\n---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: renovate\n"), "booty"); err != nil {
			return err
		}
		// Each consumer gets its own least-privilege token, minted once and
		// kept in its Secret across re-runs.
		argoTok, err := consumerToken(ctx, cfg.K8s, basic, adminUser, tok, "argocd", "gitea-repo-secret", "password", "argocd", giteaArgoCDScopes)
		if err != nil {
			return err
		}
		if err := cfg.K8s.UpsertSecret(ctx, k8s.Secret{
			Namespace: "argocd",
			Name:      "gitea-repo-secret",
			Labels:    map[string]string{"argocd.argoproj.io/secret-type": "repository"},
			Data: map[string][]byte{
				"type":     []byte("git"),
				"url":      []byte(repoURL),
				"username": []byte(adminUser),
				"password": []byte(argoTok),
			},
		}); err != nil {
			return fmt.Errorf("creating argocd repo secret: %w", err)
		}
		renovateTok, err := consumerToken(ctx, cfg.K8s, basic, adminUser, tok, "renovate", "renovate-token", "token", "renovate", giteaRenovateScopes)
		if err != nil {
			return err
		}
		if err := cfg.K8s.UpsertSecret(ctx, k8s.Secret{
			Namespace: "renovate",
			Name:      "renovate-token",
			Data: map[string][]byte{
				"token": []byte(renovateTok),
			},
		}); err != nil {
			return fmt.Errorf("creating renovate token secret: %w", err)
		}
		if cfg.NotifyToken != "" {
			if err := cfg.K8s.UpsertSecret(ctx, k8s.Secret{
				Namespace: "renovate",
				Name:      "booty-notify-token",
				Data:      map[string][]byte{"token": []byte(cfg.NotifyToken)},
			}); err != nil {
				return fmt.Errorf("creating notify token secret: %w", err)
			}
		}

		// The seed reads and saves the GitOps baseline like
		// SyncConfigToGitOps, so it syncs one at a time with it.
		gitopsSyncMu.Lock()
		defer gitopsSyncMu.Unlock()
		files, err := RenderGitOpsRepo(TemplateOptions{
			State:         cfg.Manager.State(),
			GiteaInternal: cfg.GiteaInternalURL,
			Repo:          cfg.Repo,
			BootyURL:      cfg.BootyURL,
			BootyImage:    cfg.BootyImage,
		})
		if err != nil {
			return err
		}
		return syncManagedGitOps(ctx, cfg.Manager, gc, cfg.Repo, "chore(booty): seed homelab GitOps repository", files, nil)
	}); err != nil {
		return err
	}

	// Step 4: argocd-bootstrap (install Argo CD CRDs + controller if absent, then apply root Application CR)
	if err := runStep(4, func() error {
		if err := ensureArgoCDInstalled(ctx, cfg); err != nil {
			return err
		}
		return cfg.K8s.ApplyYAML(ctx, []byte(renderArgoBootstrapApp(repoURL)), "booty")
	}); err != nil {
		return err
	}

	bs.Phase = "ready"
	bs.LastError = ""
	bs.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	persist()
	return nil
}

func ensureGiteaAdminSecret(ctx context.Context, client *k8s.Client) (username, password string, err error) {
	if err := client.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: gitea\n"), "booty"); err != nil {
		return "", "", err
	}
	existing, err := client.GetSecret(ctx, "gitea", "gitea-admin")
	if err != nil && !k8s.IsNotFound(err) {
		// Never regenerate on transient errors: Gitea already holds the old
		// password and would reject the new one.
		return "", "", fmt.Errorf("reading gitea-admin secret: %w", err)
	}
	if err == nil && len(existing.Data["username"]) > 0 && len(existing.Data["password"]) > 0 {
		return string(existing.Data["username"]), string(existing.Data["password"]), nil
	}
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	username = "booty-admin"
	password = hex.EncodeToString(buf)
	if err := client.UpsertSecret(ctx, k8s.Secret{
		Namespace: "gitea",
		Name:      "gitea-admin",
		Data: map[string][]byte{
			"username": []byte(username),
			"password": []byte(password),
		},
	}); err != nil {
		return "", "", err
	}
	return username, password, nil
}

func ensureArgoCDInstalled(ctx context.Context, cfg BootstrapConfig) error {
	hasCRD, err := cfg.K8s.HasCRD(ctx, "applications.argoproj.io")
	if err != nil {
		return fmt.Errorf("checking Argo CD CRD: %w", err)
	}
	if hasCRD && argoControllerPresent(ctx, cfg) == nil {
		return nil
	}
	manifest := cfg.ArgoCDInstallManifest
	if len(manifest) == 0 {
		installURL := strings.TrimSpace(cfg.ArgoCDInstallURL)
		if installURL == "" {
			installURL = strings.TrimSpace(os.Getenv("BOOTY_ARGOCD_INSTALL_URL"))
		}
		if installURL == "" {
			installURL = DefaultArgoCDInstallURL
		}
		client := cfg.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: 60 * time.Second}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, installURL, nil)
		if err != nil {
			return fmt.Errorf("building Argo CD install request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("fetching Argo CD install manifest from %s: %w", installURL, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("fetching Argo CD install manifest from %s: HTTP %d", installURL, resp.StatusCode)
		}
		manifest, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return fmt.Errorf("reading Argo CD install manifest: %w", err)
		}
	}
	if err := cfg.K8s.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: argocd\n"), "booty"); err != nil {
		return fmt.Errorf("ensuring argocd namespace: %w", err)
	}
	// Separate field manager: the install.yaml apply below must not strip
	// the data Booty layers on (see argoCDConfigPatches).
	if err := cfg.K8s.ApplyYAML(ctx, []byte(argoCDConfigPatches(cfg.Manager.State())), "booty-argocd-config"); err != nil {
		return fmt.Errorf("applying Argo CD config: %w", err)
	}
	if err := cfg.K8s.ApplyYAMLInNamespace(ctx, manifest, "argocd", "booty"); err != nil {
		return fmt.Errorf("applying Argo CD install manifest: %w", err)
	}
	return pollUntil(ctx, cfg.WaitTimeout, cfg.PollInterval, func() error {
		ok, err := cfg.K8s.HasCRD(ctx, "applications.argoproj.io")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("waiting for applications.argoproj.io CRD")
		}
		return argoControllerPresent(ctx, cfg)
	})
}

// argoControllerPresent reports whether the Argo CD application controller
// and repo server exist and have ready replicas; a CRD alone (e.g. left by a
// partial install) cannot reconcile the root Application.
func argoControllerPresent(ctx context.Context, cfg BootstrapConfig) error {
	for _, w := range []struct{ kind, name string }{
		{"StatefulSet", "argocd-application-controller"},
		{"Deployment", "argocd-repo-server"},
	} {
		path, err := k8s.ResourcePath("apps/v1", w.kind, "argocd", w.name)
		if err != nil {
			return err
		}
		var obj struct {
			Status struct {
				ReadyReplicas int `json:"readyReplicas"`
			} `json:"status"`
		}
		if err := cfg.K8s.GetResource(ctx, path, &obj); err != nil {
			return fmt.Errorf("waiting for %s: %w", w.name, err)
		}
		if obj.Status.ReadyReplicas < 1 {
			return fmt.Errorf("waiting for %s to become ready", w.name)
		}
	}
	return nil
}

// gitopsSyncMu serializes Booty's GitOps syncs (SyncConfigToGitOps and the
// bootstrap seed).
var gitopsSyncMu sync.Mutex

// SyncConfigToGitOps re-renders the platform GitOps manifests after a config
// change (e.g. toggling monitoring lite<->prometheus or ingress simple<->custom)
// and commits added/updated/removed files to homelab/homelab in Gitea.
func SyncConfigToGitOps(ctx context.Context, cfg BootstrapConfig, commitMsg string) error {
	if cfg.Manager == nil {
		return errors.New("platform manager is nil")
	}
	// PruneAfterAppDeletion syncs in the background, next to the syncs of
	// config requests: one at a time, so each reads the baseline the last
	// one saved.
	gitopsSyncMu.Lock()
	defer gitopsSyncMu.Unlock()
	tok := cfg.Manager.GiteaToken()
	if tok == "" {
		return nil // repo not seeded yet; state persisted locally for bootstrap
	}
	if cfg.GiteaInternalURL == "" {
		cfg.GiteaInternalURL = DefaultGiteaInternalURL
	}
	if cfg.GiteaExternalURL == "" {
		cfg.GiteaExternalURL = cfg.GiteaInternalURL
	}
	st := cfg.Manager.State()
	if cfg.Repo == "" {
		cfg.Repo = nonEmptyOr(st.Bootstrap.Repo, DefaultGiteaRepo)
	}
	cfg.BootyImage, _ = resolveBootyImage(cfg.BootyImage, st.Bootstrap)
	files, err := RenderGitOpsRepo(TemplateOptions{
		State:         st,
		GiteaInternal: cfg.GiteaInternalURL,
		Repo:          cfg.Repo,
		BootyURL:      cfg.BootyURL,
		BootyImage:    cfg.BootyImage,
	})
	if err != nil {
		return err
	}
	var deletes []string
	if st.Monitoring != MonitoringPrometheus {
		deletes = append(deletes,
			"argocd-apps/monitoring.yaml",
			"monitoring/values.yaml",
			"envoy-gateway/routes/grafana.yaml",
			"monitoring/rules/core-cluster.yaml",
			"monitoring/rules/gitops.yaml",
			"monitoring/rules/workloads.yaml",
		)
	}
	if st.Networking.MetalLBPool == "" {
		deletes = append(deletes,
			"argocd-apps/metallb.yaml",
			"metallb/values.yaml",
			"metallb/crs/pool.yaml",
		)
	}
	// Helm-era files replaced by the adopted Day-0 manifests (K7).
	deletes = append(deletes, "argocd/values.yaml", "gitea/values.yaml")
	if st.Monitoring != MonitoringPrometheus {
		deletes = append(deletes, "argocd/servicemonitors.yaml")
	}
	if st.GiteaDB != GiteaDBPostgres {
		deletes = append(deletes,
			"argocd-apps/cloudnative-pg.yaml",
			"cloudnative-pg/values.yaml",
			"gitea/db-cluster.yaml",
		)
	}
	deletes = append(deletes, DisabledAddonDeletePaths(st, ArgoAppGone(ctx, cfg.K8s))...)
	if commitMsg == "" {
		commitMsg = "chore(booty): update platform configuration"
	}
	gc := gitea.New(cfg.GiteaExternalURL, tok)
	return syncManagedGitOps(ctx, cfg.Manager, gc, cfg.Repo, commitMsg, files, deletes)
}

// ArgoAppGone returns an AppGone that asks the cluster for the Argo CD
// Application. Only a 404 counts as gone, so an unreachable cluster keeps
// the files; nil for a nil client.
func ArgoAppGone(ctx context.Context, c *k8s.Client) AppGone {
	return argoAppGone(ctx, c, nil)
}

// argoAppGone is ArgoAppGone that, when lastErr is not nil, also records
// in it the last error that is neither nil nor a 404.
func argoAppGone(ctx context.Context, c *k8s.Client, lastErr *error) AppGone {
	if c == nil {
		return nil
	}
	return func(app string) bool {
		var obj struct{}
		err := c.GetResource(ctx, "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/"+app, &obj)
		if k8s.IsNotFound(err) {
			return true
		}
		if err != nil && lastErr != nil {
			*lastErr = err
		}
		return false
	}
}

// PruneAfterAppDeletion waits, polling every interval for up to timeout,
// until AwaitingAppDeletion is empty, then runs SyncConfigToGitOps once so
// the files the Applications' delete hooks needed are pruned (F22). When
// the last check failed with an API error rather than finding the
// Application, the timeout error says so.
func PruneAfterAppDeletion(ctx context.Context, cfg BootstrapConfig, interval, timeout time.Duration) error {
	if cfg.Manager == nil {
		return errors.New("platform manager is nil")
	}
	var lastErr error
	gone := argoAppGone(ctx, cfg.K8s, &lastErr)
	if gone == nil {
		return errors.New("kubernetes client unavailable")
	}
	if err := pollUntil(ctx, timeout, interval, func() error {
		lastErr = nil
		if apps := AwaitingAppDeletion(cfg.Manager.State(), gone); len(apps) > 0 {
			if lastErr != nil {
				return fmt.Errorf("still waiting for Argo CD to delete %s (the last check failed: %w)", strings.Join(apps, ", "), lastErr)
			}
			return fmt.Errorf("still waiting for Argo CD to delete %s", strings.Join(apps, ", "))
		}
		return nil
	}); err != nil {
		return err
	}
	return SyncConfigToGitOps(ctx, cfg, "chore(booty): prune the files of deleted addons")
}

// syncManagedGitOps commits platform-rendered files three-way against the
// persisted baseline, so Renovate bumps, operator edits and deliberate
// deletions in Git are not reverted by a re-render.
func syncManagedGitOps(ctx context.Context, m *Manager, gc *gitea.Client, repo, msg string, files map[string][]byte, deletes []string) error {
	baseline, err := m.GitOpsBaseline()
	if err != nil {
		return err
	}
	res, err := gc.SyncManagedFiles(ctx, repo, "main", msg, gitea.Author{
		Name:  "booty",
		Email: "booty@homelab.local",
	}, files, deletes, baseline)
	if err != nil {
		return err
	}
	if len(res.Skipped) > 0 {
		slog.Info("GitOps sync left externally modified files untouched", "paths", res.Skipped)
	}
	return m.SaveGitOpsBaseline(res.Baseline)
}

// SyncVeleroCredentials ensures the `velero` namespace exists and writes raw
// Velero cloud credentials directly into Kubernetes Secret
// `velero/cloud-credentials` (key `cloud`). Credentials are never written to
// state.json or committed to Git.
func SyncVeleroCredentials(ctx context.Context, client *k8s.Client, rawCredentials string) error {
	if client == nil {
		return errors.New("kubernetes client unavailable for velero credentials sync")
	}
	if strings.TrimSpace(rawCredentials) == "" {
		return errors.New("velero credentials payload is empty")
	}
	if err := client.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: velero\n"), "booty"); err != nil {
		return fmt.Errorf("ensuring velero namespace: %w", err)
	}
	if err := client.UpsertSecret(ctx, k8s.Secret{
		Namespace: "velero",
		Name:      "cloud-credentials",
		Data: map[string][]byte{
			"cloud": []byte(rawCredentials),
		},
	}); err != nil {
		return fmt.Errorf("upserting velero cloud-credentials secret: %w", err)
	}
	return nil
}

func pollUntil(ctx context.Context, timeout, interval time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s: %w", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// ErrLoadBalancerRequired is returned when bootstrapping without a MetalLB
// pool: Envoy Gateway is a LoadBalancer Service and every platform URL
// assumes it answers on ports 80/443.
var ErrLoadBalancerRequired = errors.New("a MetalLB IP pool is required before bootstrapping the platform (Envoy Gateway needs a LoadBalancer address for ports 80/443); set networking.metallbPool")

// RequireLoadBalancer fails with ErrLoadBalancerRequired when st has no
// MetalLB pool.
func RequireLoadBalancer(st State) error {
	if strings.TrimSpace(st.Networking.MetalLBPool) == "" {
		return ErrLoadBalancerRequired
	}
	return nil
}

// bootstrapPrechecks are the checks RunBootstrap makes before it touches the
// cluster. RequireBootstrapGiteaDB matters only for a direct call: on the API
// path MarkBootstrapRunning has made it and set the phase to running.
func bootstrapPrechecks(cfg BootstrapConfig) error {
	st := cfg.Manager.State()
	if err := RequireLoadBalancer(st); err != nil {
		return err
	}
	if err := RequireBootstrapGiteaDB(st); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	if err := ValidateRepo(cfg.Repo); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	if err := ValidateImageRef(cfg.BootyImage); err != nil {
		return fmt.Errorf("bootstrap: Booty image (--booty-image, else $%s, else the release image): %w", config.BootyImageEnv, err)
	}
	return nil
}

// ErrGiteaPostgresUnsupported is why giteaDB postgres is refused: day 0
// always starts Gitea on SQLite (dayZeroGiteaState), and switching to
// postgres would start Gitea on an empty database (B4).
var ErrGiteaPostgresUnsupported = errors.New("giteaDB postgres is not supported yet: Booty has no SQLite-to-Postgres migration for Gitea, so switching would orphan the day-0 Gitea data")

// BootstrapNotStarted reports whether phase is the phase of a platform that
// has never been bootstrapped.
func BootstrapNotStarted(phase string) bool {
	return phase == "" || phase == "pending"
}

// RequireBootstrapGiteaDB refuses to bootstrap a postgres state that has
// never been bootstrapped: Gitea would start on SQLite and Argo CD would then
// move it to an empty Postgres (D-B4). A state that has bootstrapped already
// may re-run; refusing it would not bring its data back.
func RequireBootstrapGiteaDB(st State) error {
	if st.GiteaDB != GiteaDBPostgres || !BootstrapNotStarted(st.Bootstrap.Phase) {
		return nil
	}
	return fmt.Errorf("%w; run `bootyctl platform config --gitea-db sqlite` before bootstrapping", ErrGiteaPostgresUnsupported)
}

// GiteaDBStartupWarning is the warning Booty logs at startup for a state an
// older Booty left on giteaDB postgres, or "" when there is nothing to say.
func GiteaDBStartupWarning(st State) string {
	if st.GiteaDB != GiteaDBPostgres {
		return ""
	}
	if BootstrapNotStarted(st.Bootstrap.Phase) {
		return "giteaDB is postgres, but Booty has no SQLite-to-Postgres migration for Gitea; bootstrap is refused until you run `bootyctl platform config --gitea-db sqlite`"
	}
	return fmt.Sprintf("giteaDB is postgres (bootstrap phase %q), but Booty has no SQLite-to-Postgres migration for Gitea; check that Gitea still has its repositories and users", st.Bootstrap.Phase)
}

// dayZeroGiteaState is the state Gitea is first started with: the CNPG
// database does not exist before Argo CD deploys it, so Day-0 always starts
// on SQLite.
func dayZeroGiteaState(st State) State {
	st.GiteaDB = GiteaDBSQLite
	return st
}

// Gitea token scopes per consumer. Booty manages the org, repo and PRs;
// Argo CD only clones; Renovate pushes branches and opens PRs (and reads
// its user and org labels, per the Renovate Gitea platform docs).
var (
	giteaBootyScopes    = []string{"write:repository", "write:organization", "write:issue"}
	giteaArgoCDScopes   = []string{"read:repository"}
	giteaRenovateScopes = []string{"write:repository", "write:issue", "read:user", "read:organization"}
)

// consumerToken returns the token already stored under key in
// namespace/secret, or mints a new one named <prefix>-<unix> with scopes.
// A stored value equal to shared (Booty's own token, which older installs
// reused for every consumer) is replaced by a scoped one.
func consumerToken(ctx context.Context, kc *k8s.Client, basic *gitea.Client, user, shared, namespace, secret, key, prefix string, scopes []string) (string, error) {
	sec, err := kc.GetSecret(ctx, namespace, secret)
	if err == nil && len(sec.Data[key]) > 0 && string(sec.Data[key]) != shared {
		return string(sec.Data[key]), nil
	}
	if err != nil && !k8s.IsNotFound(err) {
		return "", fmt.Errorf("reading %s/%s: %w", namespace, secret, err)
	}
	tok, err := basic.CreateToken(ctx, user, fmt.Sprintf("%s-%d", prefix, time.Now().Unix()), scopes)
	if err != nil {
		return "", fmt.Errorf("minting %s gitea token: %w", prefix, err)
	}
	return tok, nil
}
