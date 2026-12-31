package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/spf13/viper"
)

func (s *Server) setPlatformManager(m *platform.Manager) {
	s.platformManager = m
}

func (s *Server) effectivePlatformState() platform.State {
	if s.platformManager != nil {
		return s.platformManager.State()
	}
	return platform.DefaultState(platform.ModeOff, "")
}

type platformStatusResponse struct {
	State            platform.State                 `json:"state"`
	CanPromote       bool                           `json:"canPromote"`
	CanDowngrade     bool                           `json:"canDowngrade"`
	PromoteWarnings  []string                       `json:"promoteWarnings,omitempty"`
	EnrollmentTokens []platform.EnrollmentTokenInfo `json:"enrollmentTokens,omitempty"`
	K0sCached        bool                           `json:"k0sCached"`
	K0sVersion       string                         `json:"k0sVersion"`
	BootyURL         string                         `json:"bootyURL"`
}

func (s *Server) handlePlatformStatusRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st := s.effectivePlatformState()
	resp := platformStatusResponse{
		State:        stateFor(r, st),
		CanPromote:   st.Mode == platform.ModeSolo,
		CanDowngrade: false,
		K0sCached:    cachedK0sExistsForArch("amd64") || cachedK0sExistsForArch("arm64"),
		K0sVersion:   viper.GetString(config.K0sVersion),
		BootyURL:     bootyBaseURL(r),
	}
	if s.platformManager != nil {
		if st.Mode == platform.ModeSolo {
			resp.PromoteWarnings = s.platformManager.PromoteWarnings(platform.PromoteRequest{})
		}
		if st.Mode == platform.ModeFleet {
			resp.EnrollmentTokens = s.platformManager.ActiveEnrollmentTokens()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// stateFor is st as r's caller may read it: whole for an admin, which every
// caller is with --auth=none, and st.Redacted() for everyone else, so in st
// only an admin reads the Dex connector's config values (A11) and the email
// and password hash of Dex's static user (A12).
func stateFor(r *http.Request, st platform.State) platform.State {
	if id := auth.FromContext(r.Context()); id != nil && id.Role >= auth.RoleAdmin {
		return st
	}
	return st.Redacted()
}

func (s *Server) handlePlatformPromoteRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil {
		writeError(w, http.StatusConflict, platform.ErrPlatformDisabled.Error())
		return
	}
	var req platform.PromoteRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	res, err := s.platformManager.Promote(req)
	if err != nil {
		switch {
		case errors.Is(err, platform.ErrAlreadyFleet),
			errors.Is(err, platform.ErrPlatformDisabled),
			errors.Is(err, platform.ErrConfirmationRequired),
			errors.Is(err, platform.ErrUnreachableEndpoint):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	slog.Info("Platform promoted from solo to fleet", "endpoint", res.State.ControlPlaneEndpoint, "monitoring", res.State.Monitoring)
	client, _ := s.k8sClient()
	if err := platform.SyncConfigToGitOps(r.Context(), platform.BootstrapConfig{
		Manager:          s.platformManager,
		K8s:              client,
		GiteaExternalURL: serverGiteaURL(),
		BootyURL:         persistedBootyURL(),
	}, "chore(booty): promote platform from solo to fleet"); err != nil {
		slog.Warn("GitOps sync after fleet promotion failed", "error", err)
	}
	if s.alertsManager != nil {
		if err := s.alertsManager.SyncAlertmanager(r.Context(), client); err != nil {
			slog.Warn("Alertmanager sync after fleet promotion failed", "error", err)
		}
	}
	res.State = stateFor(r, res.State)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, res)
}

type platformModeRequest struct {
	Mode platform.Mode `json:"mode"`
}

// handlePlatformModeRequest explicitly enforces the one-way ratchet when a
// client tries to change mode directly (e.g. fleet -> solo).
func (s *Server) handlePlatformModeRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req platformModeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	cur := s.effectivePlatformState().Mode
	if err := platform.ValidateTransition(cur, req.Mode); err != nil {
		if errors.Is(err, platform.ErrDowngradeUnsupported) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cur == platform.ModeSolo && req.Mode == platform.ModeFleet {
		writeError(w, http.StatusConflict, "use POST /platform/promote with confirm=true to promote from solo to fleet")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": cur})
}

type platformBootstrapRequest struct {
	Repo       string `json:"repo,omitempty"`
	BootyImage string `json:"bootyImage,omitempty"`
}

func serverGiteaURL() string {
	if u := strings.TrimSpace(os.Getenv("BOOTY_GITEA_URL")); u != "" {
		return u
	}
	return platform.DefaultGiteaHostURL
}

func (s *Server) handlePlatformBootstrapRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil || s.platformManager.Mode() == platform.ModeOff {
		writeError(w, http.StatusConflict, platform.ErrPlatformDisabled.Error())
		return
	}
	var req platformBootstrapRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
	}
	req.Repo = strings.TrimSpace(req.Repo)
	req.BootyImage = strings.TrimSpace(req.BootyImage)
	if req.Repo != "" {
		if err := platform.ValidateRepo(req.Repo); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.BootyImage != "" {
		if err := platform.ValidateImageRef(req.BootyImage); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := platform.RequireLoadBalancer(s.platformManager.State()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := platform.RequireBootstrapGiteaDB(s.platformManager.State()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	client, err := s.k8sClient()
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	cfg := platform.BootstrapConfig{
		Manager:          s.platformManager,
		K8s:              client,
		GiteaExternalURL: serverGiteaURL(),
		GiteaInternalURL: platform.DefaultGiteaInternalURL,
		Repo:             req.Repo,
		BootyURL:         persistedBootyURL(),
		BootyImage:       req.BootyImage,
		NotifyToken:      s.notifyToken,
		ArgoCDInstallURL: strings.TrimSpace(os.Getenv("BOOTY_ARGOCD_INSTALL_URL")),
	}
	// Bootstrap takes minutes; run it on the server context (not the request,
	// which a browser/proxy timeout would cancel mid-step) and single-flight it.
	if !s.bootstrapRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "platform bootstrap already running")
		return
	}
	// Persist the accepted run before answering, so a status read after the
	// 202 never shows "pending" or the previous run's result (B3).
	startedAt, err := s.platformManager.MarkBootstrapRunning()
	if err != nil {
		s.bootstrapRunning.Store(false)
		if errors.Is(err, platform.ErrGiteaPostgresUnsupported) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("recording the bootstrap run: %v", err))
		return
	}
	cfg.StartedAt = startedAt
	// Read the state before the run starts: the 202 shows the running state
	// MarkBootstrapRunning recorded, never one the run already failed.
	st := s.platformManager.State()
	go func() {
		defer s.bootstrapRunning.Store(false)
		if err := platform.RunBootstrap(s.ctx, cfg); err != nil {
			slog.Error("platform bootstrap failed", "error", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, stateFor(r, st))
}

type backupConfigPatch struct {
	Enabled            *bool                    `json:"enabled,omitempty"`
	Provider           *platform.BackupProvider `json:"provider,omitempty"`
	Bucket             *string                  `json:"bucket,omitempty"`
	Region             *string                  `json:"region,omitempty"`
	Endpoint           *string                  `json:"endpoint,omitempty"`
	Prefix             *string                  `json:"prefix,omitempty"`
	DailySchedule      *string                  `json:"dailySchedule,omitempty"`
	WeeklySchedule     *string                  `json:"weeklySchedule,omitempty"`
	DailyTTL           *string                  `json:"dailyTTL,omitempty"`
	WeeklyTTL          *string                  `json:"weeklyTTL,omitempty"`
	IncludedNamespaces *[]string                `json:"includedNamespaces,omitempty"`
	// Write-only credential inputs synced straight to Kubernetes Secret
	// `velero/cloud-credentials` (never written to state.json or Git).
	Credentials *string `json:"credentials,omitempty"`
	AccessKey   *string `json:"accessKey,omitempty"`
	SecretKey   *string `json:"secretKey,omitempty"`
}

type kuredConfigPatch struct {
	Enabled    *bool     `json:"enabled,omitempty"`
	Period     *string   `json:"period,omitempty"`
	TimeZone   *string   `json:"timeZone,omitempty"`
	StartTime  *string   `json:"startTime,omitempty"`
	EndTime    *string   `json:"endTime,omitempty"`
	RebootDays *[]string `json:"rebootDays,omitempty"`
}

type deschedulerConfigPatch struct {
	Enabled             *bool   `json:"enabled,omitempty"`
	Schedule            *string `json:"schedule,omitempty"`
	LowNodePodThreshold *int    `json:"lowNodePodThreshold,omitempty"`
	TargetPodThreshold  *int    `json:"targetPodThreshold,omitempty"`
}

type spegelConfigPatch struct {
	Enabled            *bool     `json:"enabled,omitempty"`
	MirroredRegistries *[]string `json:"mirroredRegistries,omitempty"`
	HostPort           *int      `json:"hostPort,omitempty"`
	NodePort           *int      `json:"nodePort,omitempty"`
}

type dnsConfigPatch struct {
	CoreDNSEnabled     *bool                  `json:"corednsEnabled,omitempty"`
	AdGuardEnabled     *bool                  `json:"adguardEnabled,omitempty"`
	AdGuardReplicas    *int                   `json:"adguardReplicas,omitempty"`
	AdGuardIP          *string                `json:"adguardIP,omitempty"`
	AdGuardSecondaryIP *string                `json:"adguardSecondaryIP,omitempty"`
	Upstreams          *[]string              `json:"upstreams,omitempty"`
	Rewrites           *[]platform.DNSRewrite `json:"rewrites,omitempty"`
}

type storageConfigPatch struct {
	Enabled               *bool                          `json:"enabled,omitempty"`
	ParentDataset         *string                        `json:"parentDataset,omitempty"`
	SnapshotParentDataset *string                        `json:"snapshotParentDataset,omitempty"`
	DefaultClass          *platform.StorageDefaultClass  `json:"defaultClass,omitempty"`
	Zvol                  *bool                          `json:"zvol,omitempty"`
	ReclaimPolicy         *platform.StorageReclaimPolicy `json:"reclaimPolicy,omitempty"`
}

type dexConfigPatch struct {
	Enabled           *bool                  `json:"enabled,omitempty"`
	Issuer            *string                `json:"issuer,omitempty"`
	BootyURL          *string                `json:"bootyURL,omitempty"`
	AdminEmail        *string                `json:"adminEmail,omitempty"`
	AdminPasswordHash *string                `json:"adminPasswordHash,omitempty"`
	Connector         *platform.DexConnector `json:"connector,omitempty"`
	// ClearConnector removes the upstream connector.
	ClearConnector bool `json:"clearConnector,omitempty"`
	// Write-only: stored in Secrets in the dex namespace, never in state/Git.
	ClientSecret    *string `json:"clientSecret,omitempty"`
	ConnectorSecret *string `json:"connectorSecret,omitempty"`
}

// setsIdentity reports whether the patch changes who can log in through
// Dex: the static user, the upstream connector or a client secret. Those
// fields need the admin role (A9); an operator may still switch Dex on and
// off and set its URLs.
func (p *dexConfigPatch) setsIdentity() bool {
	return p != nil && (p.AdminEmail != nil || p.AdminPasswordHash != nil || p.Connector != nil ||
		p.ClearConnector || p.ClientSecret != nil || p.ConnectorSecret != nil)
}

type fleetConfigPatch struct {
	Enabled       *bool   `json:"enabled,omitempty"`
	Domain        *string `json:"domain,omitempty"`
	Issuer        *string `json:"issuer,omitempty"`
	ClientID      *string `json:"clientID,omitempty"`
	IssuerCA      *string `json:"issuerCA,omitempty"`
	DBStorageSize *string `json:"dbStorageSize,omitempty"`
	StorageClass  *string `json:"storageClass,omitempty"`
	Telemetry     *bool   `json:"telemetry,omitempty"`
	// ImageChecks replaces the whole image-check config when set.
	ImageChecks *platform.ImageChecksConfig `json:"imageChecks,omitempty"`
	// Write-only: the flightctl OIDC client secret (stored in Secrets).
	ClientSecret *string `json:"clientSecret,omitempty"`
}

type platformAddonsPatch struct {
	Fleet       *fleetConfigPatch       `json:"fleet,omitempty"`
	Dex         *dexConfigPatch         `json:"dex,omitempty"`
	Backups     *backupConfigPatch      `json:"backups,omitempty"`
	Kured       *kuredConfigPatch       `json:"kured,omitempty"`
	Descheduler *deschedulerConfigPatch `json:"descheduler,omitempty"`
	Spegel      *spegelConfigPatch      `json:"spegel,omitempty"`
	DNS         *dnsConfigPatch         `json:"dns,omitempty"`
	Storage     *storageConfigPatch     `json:"storage,omitempty"`
}

type platformConfigRequest struct {
	Exposure    *platform.ExposureMode      `json:"exposure,omitempty"`
	Domain      *string                     `json:"domain,omitempty"`
	MetalLBPool *string                     `json:"metallbPool,omitempty"`
	TLS         *platform.TLSMode           `json:"tls,omitempty"`
	Monitoring  *platform.MonitoringProfile `json:"monitoring,omitempty"`
	GiteaDB     *platform.GiteaDB           `json:"giteaDB,omitempty"`
	Addons      *platformAddonsPatch        `json:"addons,omitempty"`
}

func resolveBackupCredentialsPayload(b *backupConfigPatch) (string, bool, error) {
	if b == nil {
		return "", false, nil
	}
	if b.Credentials != nil && strings.TrimSpace(*b.Credentials) != "" {
		return *b.Credentials, true, nil
	}
	hasAK := b.AccessKey != nil && strings.TrimSpace(*b.AccessKey) != ""
	hasSK := b.SecretKey != nil && strings.TrimSpace(*b.SecretKey) != ""
	if hasAK || hasSK {
		if !hasAK || !hasSK {
			return "", false, errors.New("both accessKey and secretKey are required for S3 credentials")
		}
		payload := fmt.Sprintf("[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n",
			strings.TrimSpace(*b.AccessKey), strings.TrimSpace(*b.SecretKey))
		return payload, true, nil
	}
	return "", false, nil
}

func (s *Server) handlePlatformConfigRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil || s.platformManager.Mode() == platform.ModeOff {
		writeError(w, http.StatusConflict, platform.ErrPlatformDisabled.Error())
		return
	}
	var req platformConfigRequest
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, 256<<10), &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	// A Dex login whose email is in --authAdmins is an admin login, so only
	// an admin may change Dex's users, connector and secrets (A9).
	if req.Addons != nil && req.Addons.Dex.setsIdentity() {
		if id := auth.FromContext(r.Context()); id != nil && id.Role < auth.RoleAdmin {
			writeError(w, http.StatusForbidden, "only admins may set Dex's adminEmail, adminPasswordHash, connector, clearConnector, clientSecret or connectorSecret")
			return
		}
	}

	syncedCreds := false
	mutate := func(cur *platform.State) error {
		if req.Exposure != nil {
			if *req.Exposure != platform.ExposureSimple && *req.Exposure != platform.ExposureCustom {
				return fmt.Errorf("invalid exposure mode %q", *req.Exposure)
			}
			cur.Networking.Exposure = *req.Exposure
		}
		if req.Domain != nil {
			cur.Networking.Domain = strings.TrimSpace(*req.Domain)
		}
		if req.MetalLBPool != nil {
			cur.Networking.MetalLBPool = strings.TrimSpace(*req.MetalLBPool)
		}
		if req.TLS != nil {
			if *req.TLS != platform.TLSLocalCA && *req.TLS != platform.TLSACME {
				return fmt.Errorf("invalid tls mode %q", *req.TLS)
			}
			cur.Networking.TLS = *req.TLS
		}
		if req.Monitoring != nil {
			if *req.Monitoring != platform.MonitoringLite && *req.Monitoring != platform.MonitoringPrometheus {
				return fmt.Errorf("invalid monitoring profile %q", *req.Monitoring)
			}
			cur.Monitoring = *req.Monitoring
		}
		if req.GiteaDB != nil {
			if *req.GiteaDB != platform.GiteaDBSQLite && *req.GiteaDB != platform.GiteaDBPostgres {
				return fmt.Errorf("invalid giteaDB %q", *req.GiteaDB)
			}
			if *req.GiteaDB == platform.GiteaDBPostgres && cur.GiteaDB != platform.GiteaDBPostgres {
				// Refused in every phase (B4): day 0 starts Gitea on SQLite
				// and nothing migrates it.
				return fmt.Errorf("%w; keep sqlite", platform.ErrGiteaPostgresUnsupported)
			}
			if *req.GiteaDB != cur.GiteaDB && !platform.BootstrapNotStarted(cur.Bootstrap.Phase) {
				// A state an older Booty left on postgres: going back would
				// orphan whatever Gitea now holds. Before bootstrap it may.
				return fmt.Errorf("giteaDB cannot be changed after bootstrap has started (phase %q); migrate Gitea manually", cur.Bootstrap.Phase)
			}
			cur.GiteaDB = *req.GiteaDB
		}
		if req.Addons != nil {
			cur.Addons.Initialized = true
			if b := req.Addons.Backups; b != nil {
				if b.Enabled != nil {
					cur.Addons.Backups.Enabled = *b.Enabled
				}
				if b.Provider != nil {
					if err := platform.ValidateBackupProvider(string(*b.Provider)); err != nil {
						return err
					}
					cur.Addons.Backups.Provider = *b.Provider
				}
				if b.Bucket != nil {
					cur.Addons.Backups.Bucket = strings.TrimSpace(*b.Bucket)
				}
				if b.Region != nil {
					cur.Addons.Backups.Region = strings.TrimSpace(*b.Region)
				}
				if b.Endpoint != nil {
					cur.Addons.Backups.Endpoint = strings.TrimSpace(*b.Endpoint)
				}
				if b.Prefix != nil {
					cur.Addons.Backups.Prefix = strings.TrimSpace(*b.Prefix)
				}
				if b.DailySchedule != nil {
					cur.Addons.Backups.DailySchedule = strings.TrimSpace(*b.DailySchedule)
				}
				if b.WeeklySchedule != nil {
					cur.Addons.Backups.WeeklySchedule = strings.TrimSpace(*b.WeeklySchedule)
				}
				if b.DailyTTL != nil {
					cur.Addons.Backups.DailyTTL = strings.TrimSpace(*b.DailyTTL)
				}
				if b.WeeklyTTL != nil {
					cur.Addons.Backups.WeeklyTTL = strings.TrimSpace(*b.WeeklyTTL)
				}
				if b.IncludedNamespaces != nil {
					cur.Addons.Backups.IncludedNamespaces = append([]string(nil), (*b.IncludedNamespaces)...)
				}
				if syncedCreds {
					cur.Addons.Backups.HasCredentials = true
				}
			}
			if k := req.Addons.Kured; k != nil {
				if k.Enabled != nil {
					cur.Addons.Kured.Enabled = *k.Enabled
				}
				if k.Period != nil {
					cur.Addons.Kured.Period = strings.TrimSpace(*k.Period)
				}
				if k.TimeZone != nil {
					cur.Addons.Kured.TimeZone = strings.TrimSpace(*k.TimeZone)
				}
				if k.StartTime != nil {
					cur.Addons.Kured.StartTime = strings.TrimSpace(*k.StartTime)
				}
				if k.EndTime != nil {
					cur.Addons.Kured.EndTime = strings.TrimSpace(*k.EndTime)
				}
				if k.RebootDays != nil {
					cur.Addons.Kured.RebootDays = append([]string(nil), (*k.RebootDays)...)
				}
			}
			if d := req.Addons.Descheduler; d != nil {
				if d.Enabled != nil {
					cur.Addons.Descheduler.Enabled = *d.Enabled
				}
				if d.Schedule != nil {
					cur.Addons.Descheduler.Schedule = strings.TrimSpace(*d.Schedule)
				}
				if d.LowNodePodThreshold != nil {
					cur.Addons.Descheduler.LowNodePodThreshold = *d.LowNodePodThreshold
				}
				if d.TargetPodThreshold != nil {
					cur.Addons.Descheduler.TargetPodThreshold = *d.TargetPodThreshold
				}
			}
			if dx := req.Addons.Dex; dx != nil {
				d := &cur.Addons.Dex
				if dx.Enabled != nil {
					d.Enabled = *dx.Enabled
				}
				if dx.Issuer != nil {
					d.Issuer = strings.TrimSpace(*dx.Issuer)
				}
				if dx.BootyURL != nil {
					d.BootyURL = strings.TrimSpace(*dx.BootyURL)
				}
				if dx.AdminEmail != nil {
					d.AdminEmail = strings.TrimSpace(*dx.AdminEmail)
				}
				if dx.AdminPasswordHash != nil {
					d.AdminPasswordHash = strings.TrimSpace(*dx.AdminPasswordHash)
				}
				if dx.ClearConnector {
					d.Connector = nil
				}
				if dx.Connector != nil {
					c := *dx.Connector
					d.Connector = &c
				}
			}
			if fp := req.Addons.Fleet; fp != nil {
				f := &cur.Addons.Fleet
				set := func(dst *string, v *string) {
					if v != nil {
						*dst = strings.TrimSpace(*v)
					}
				}
				if fp.Enabled != nil {
					f.Enabled = *fp.Enabled
				}
				set(&f.Domain, fp.Domain)
				set(&f.Issuer, fp.Issuer)
				set(&f.ClientID, fp.ClientID)
				set(&f.IssuerCA, fp.IssuerCA)
				set(&f.DBStorageSize, fp.DBStorageSize)
				set(&f.StorageClass, fp.StorageClass)
				if fp.Telemetry != nil {
					f.Telemetry = *fp.Telemetry
				}
				if fp.ImageChecks != nil {
					f.ImageChecks = *fp.ImageChecks
				}
			}
			if sp := req.Addons.Spegel; sp != nil {
				if sp.Enabled != nil {
					cur.Addons.Spegel.Enabled = *sp.Enabled
				}
				if sp.MirroredRegistries != nil {
					cur.Addons.Spegel.MirroredRegistries = append([]string(nil), (*sp.MirroredRegistries)...)
				}
				if sp.HostPort != nil {
					cur.Addons.Spegel.HostPort = *sp.HostPort
				}
				if sp.NodePort != nil {
					cur.Addons.Spegel.NodePort = *sp.NodePort
				}
			}
			if sc := req.Addons.Storage; sc != nil {
				cs := &cur.Addons.Storage
				if sc.Enabled != nil {
					cs.Enabled = *sc.Enabled
				}
				if sc.ParentDataset != nil {
					cs.ParentDataset = strings.TrimSpace(*sc.ParentDataset)
				}
				if sc.SnapshotParentDataset != nil {
					cs.SnapshotParentDataset = strings.TrimSpace(*sc.SnapshotParentDataset)
				}
				if sc.DefaultClass != nil {
					cs.DefaultClass = *sc.DefaultClass
				}
				if sc.Zvol != nil {
					cs.Zvol = *sc.Zvol
				}
				if sc.ReclaimPolicy != nil {
					cs.ReclaimPolicy = *sc.ReclaimPolicy
					if cs.ReclaimPolicy == "" {
						cs.ReclaimPolicy = platform.StorageReclaimDelete
					}
				}
			}
			if dn := req.Addons.DNS; dn != nil {
				if dn.CoreDNSEnabled != nil {
					cur.Addons.DNS.CoreDNSEnabled = *dn.CoreDNSEnabled
				}
				if dn.AdGuardEnabled != nil {
					cur.Addons.DNS.AdGuardEnabled = *dn.AdGuardEnabled
				}
				if dn.AdGuardReplicas != nil {
					cur.Addons.DNS.AdGuardReplicas = *dn.AdGuardReplicas
				}
				if dn.AdGuardIP != nil {
					cur.Addons.DNS.AdGuardIP = strings.TrimSpace(*dn.AdGuardIP)
				}
				if dn.AdGuardSecondaryIP != nil {
					cur.Addons.DNS.AdGuardSecondaryIP = strings.TrimSpace(*dn.AdGuardSecondaryIP)
				}
				if dn.Upstreams != nil {
					cur.Addons.DNS.Upstreams = append([]string(nil), (*dn.Upstreams)...)
				}
				if dn.Rewrites != nil {
					cur.Addons.DNS.Rewrites = append([]platform.DNSRewrite(nil), (*dn.Rewrites)...)
				}
			}
		}
		return nil
	}
	// Validate the whole request before any side effect (K48): the Velero
	// Secret must not be written for a request that is then rejected.
	before := s.platformManager.State()
	dry := before
	if err := mutate(&dry); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := platform.ValidateConfig(dry); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Only what the request changes is checked, so a state that already has
	// the clash can still change other settings (D-B7).
	if err := platform.ValidateAdGuardIPs(before, dry); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Sync write-only Velero credentials straight to Kubernetes Secret before
	// persisting state so credentials never touch state.json or Git.
	if req.Addons != nil && req.Addons.Backups != nil {
		credsPayload, hasCreds, err := resolveBackupCredentialsPayload(req.Addons.Backups)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if hasCreds {
			client, err := s.k8sClient()
			if err != nil {
				writeError(w, http.StatusConflict, fmt.Sprintf("cannot store Velero credentials without a Kubernetes connection: %v", err))
				return
			}
			if err := platform.SyncVeleroCredentials(r.Context(), client, credsPayload); err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			syncedCreds = true
		}
	}

	// Flight Control needs its database/KV passwords and OIDC client
	// credentials before Argo CD syncs the chart; the bundled Dex's CA is
	// filled in so flightctl can verify the issuer.
	if req.Addons != nil && req.Addons.Fleet != nil && dry.Addons.Fleet.Enabled {
		client, err := s.k8sClient()
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Sprintf("cannot enable Flight Control without a Kubernetes connection: %v", err))
			return
		}
		secret := ""
		if req.Addons.Fleet.ClientSecret != nil {
			secret = *req.Addons.Fleet.ClientSecret
		}
		if err := platform.SyncFleetSecrets(r.Context(), client, platform.FleetSecretsInput{
			ClientID: dry.FleetClientID(), ClientSecret: secret, BundledDex: dry.FleetUsesBundledDex(),
		}); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if dry.FleetUsesBundledDex() && dry.Addons.Fleet.IssuerCA == "" {
			if ca, err := platform.LocalCAPEM(r.Context(), client); err == nil {
				prev := mutate
				mutate = func(st *platform.State) error {
					if err := prev(st); err != nil {
						return err
					}
					if st.Addons.Fleet.IssuerCA == "" {
						st.Addons.Fleet.IssuerCA = ca
					}
					return nil
				}
			} else {
				slog.Warn("Flight Control: local CA unavailable; flightctl may not verify Dex", "error", err)
			}
		}
	}

	if req.Addons != nil && req.Addons.Dex != nil && (req.Addons.Dex.ClientSecret != nil || req.Addons.Dex.ConnectorSecret != nil) {
		dx := req.Addons.Dex
		if dx.ClientSecret == nil || strings.TrimSpace(*dx.ClientSecret) == "" {
			writeError(w, http.StatusBadRequest, "dex clientSecret (the Booty web client's secret, same as --oidcClientSecret) is required when setting Dex secrets")
			return
		}
		client, err := s.k8sClient()
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Sprintf("cannot store Dex secrets without a Kubernetes connection: %v", err))
			return
		}
		conn := ""
		if dx.ConnectorSecret != nil {
			conn = *dx.ConnectorSecret
		}
		if err := platform.SyncDexSecrets(r.Context(), client, strings.TrimSpace(*dx.ClientSecret), conn); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	// Check again under the manager's lock: a concurrent request can have
	// changed the pool or an AdGuard IP since the dry run (D-B7).
	st, err := s.platformManager.UpdateConfig(func(next *platform.State) error {
		cur := *next
		if err := mutate(next); err != nil {
			return err
		}
		return platform.ValidateAdGuardIPs(cur, *next)
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Sync changes to Gitea + AlertmanagerConfig if bootstrapped. The new
	// settings are saved either way; sync failures are reported as warnings
	// so clients do not claim the cluster was updated.
	var warnings []string
	client, _ := s.k8sClient()
	gitops := platform.BootstrapConfig{
		Manager:          s.platformManager,
		K8s:              client,
		GiteaExternalURL: serverGiteaURL(),
		BootyURL:         persistedBootyURL(),
	}
	if err := platform.SyncConfigToGitOps(r.Context(), gitops, "chore(booty): update platform settings"); err != nil {
		slog.Warn("GitOps sync after platform config update failed", "error", err)
		warnings = append(warnings, "committing to the GitOps repo failed: "+err.Error())
	} else {
		s.pruneAfterAppDeletion(gitops)
	}
	if s.alertsManager != nil {
		if err := s.alertsManager.SyncAlertmanager(r.Context(), client); err != nil {
			slog.Warn("Alertmanager sync after platform config update failed", "error", err)
			warnings = append(warnings, "syncing Alertmanager failed: "+err.Error())
		}
	}
	writeJSON(w, http.StatusOK, struct {
		platform.State
		Warnings []string `json:"warnings,omitempty"`
	}{stateFor(r, st), warnings})
}

func (s *Server) handleClusterKubeconfigRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.clusterManager == nil || s.clusterManager.PKI == nil {
		writeError(w, http.StatusConflict, "managed cluster CA is not configured; kubeconfig minting requires --controlPlane=managed")
		return
	}
	endpoint := s.resolveControlPlaneEndpoint()
	if endpoint == "" {
		writeError(w, http.StatusConflict, "control-plane endpoint is not configured yet")
		return
	}
	data, err := s.clusterManager.PKI.AdminKubeconfig(endpoint)
	if err != nil {
		slog.Error("Minting admin kubeconfig failed", "endpoint", endpoint, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to mint admin kubeconfig")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="booty-admin.kubeconfig"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type taintControlPlaneRequest struct {
	Node  string `json:"node"`
	Taint bool   `json:"taint"`
}

func (s *Server) handleClusterTaintControlPlaneRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager != nil && s.platformManager.Mode() == platform.ModeSolo {
		writeError(w, http.StatusConflict, "refusing to taint the control-plane node in solo mode; promote to fleet mode and join workers first")
		return
	}
	var req taintControlPlaneRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	req.Node = strings.TrimSpace(req.Node)
	if req.Node == "" {
		writeError(w, http.StatusBadRequest, "node is required")
		return
	}
	client, err := s.k8sClient()
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := client.SetControlPlaneTaint(ctx, req.Node, req.Taint); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("updating taint on node %s: %v", req.Node, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": req.Node, "tainted": req.Taint})
}

type fleetTokenRequest struct {
	TTL  string `json:"ttl,omitempty"`
	Note string `json:"note,omitempty"`
}

type fleetTokenResponse struct {
	Token       string `json:"token"`
	ExpiresAt   string `json:"expiresAt"`
	JoinCommand string `json:"joinCommand"`
}

func (s *Server) handleFleetTokenRequest(w http.ResponseWriter, r *http.Request) {
	if s.platformManager == nil || s.platformManager.Mode() != platform.ModeFleet {
		writeError(w, http.StatusConflict, platform.ErrNotFleetMode.Error())
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := s.platformManager.RevokeEnrollmentTokens(); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to revoke enrollment tokens")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
		return
	case http.MethodPost:
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req fleetTokenRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
	}
	ttl := platform.DefaultEnrollmentTTL
	if strings.TrimSpace(req.TTL) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(req.TTL))
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid ttl %q", req.TTL))
			return
		}
		ttl = parsed
	}
	tok, exp, err := s.platformManager.MintEnrollmentToken(ttl, req.Note)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	base := bootyBaseURL(r)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, fleetTokenResponse{
		Token:       tok,
		ExpiresAt:   exp.Format(time.RFC3339),
		JoinCommand: fmt.Sprintf("sudo bootyctl join %s --token %s", base, tok),
	})
}

type fleetEnrollRequest struct {
	Token    string `json:"token"`
	MAC      string `json:"mac"`
	Hostname string `json:"hostname"`
	Arch     string `json:"arch,omitempty"`
	OSPretty string `json:"osPretty,omitempty"`
}

type fleetEnrollResponse struct {
	MAC        string `json:"mac"`
	Hostname   string `json:"hostname"`
	JoinToken  string `json:"joinToken"`
	Endpoint   string `json:"endpoint"`
	K0sVersion string `json:"k0sVersion"`
	K0sURL     string `json:"k0sURL"`
	K0sSHA256  string `json:"k0sSHA256,omitempty"`
	BootyURL   string `json:"bootyURL"`
}

func (s *Server) handleFleetEnrollRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil || s.platformManager.Mode() != platform.ModeFleet {
		writeError(w, http.StatusConflict, platform.ErrNotFleetMode.Error())
		return
	}
	var req fleetEnrollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if err := s.platformManager.ValidateEnrollmentToken(req.Token); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	mac, err := hardware.NormalizeMAC(req.MAC)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hostname := strings.TrimSpace(req.Hostname)
	if err := hardware.ValidateHostname(hostname); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.clusterManager == nil {
		writeError(w, http.StatusConflict, "cluster manager is not configured")
		return
	}

	arch := k0s.NormalizeArch(req.Arch)
	if arch != "amd64" && arch != "arm64" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported architecture %q (supported: amd64, arm64)", req.Arch))
		return
	}
	// Never let an enrollment overwrite an existing non-worker host record
	// (e.g. the control plane) by presenting its MAC (K20).
	if existing, ok := hardware.Get(mac); ok && existing != nil && existing.Role != "" && existing.Role != hardware.RoleWorker {
		writeError(w, http.StatusConflict, fmt.Sprintf("host %s is already registered with role %q", mac, existing.Role))
		return
	}
	hostRec := hardware.Host{
		MAC:      mac,
		Hostname: hostname,
		IP:       remoteIP(r),
		OS:       hardware.OSLinux,
		Role:     hardware.RoleWorker,
		Running:  strings.TrimSpace(req.OSPretty),
		Booted:   s.nowFunc().UTC().Format(time.RFC3339),
	}
	saved, err := hardware.Put(hostRec)
	if err != nil && !errors.Is(err, hardware.ErrNoDatabase) {
		slog.Error("Registering enrolled Linux worker failed", "mac", mac, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to persist enrolled worker")
		return
	}
	if saved == nil {
		saved = &hostRec
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	hosts := hardware.Snapshot().Hosts
	joinToken, err := s.clusterManager.K0sWorkerToken(ctx, hosts, saved, true)
	if err != nil || joinToken == "" {
		slog.Error("Minting k0s worker join token failed", "mac", mac, "error", err)
		writeError(w, http.StatusBadGateway, fmt.Sprintf("failed to mint k0s worker join token: %v", err))
		return
	}

	base := bootyBaseURL(r)
	k0sVer := s.clusterManager.Settings.K0sVersion
	if k0sVer == "" {
		k0sVer = config.DefaultK0sVersion
	}
	k0sURL := k0s.DownloadURLForArch(k0sVer, arch)
	if cachedK0sExistsForArch(arch) {
		k0sURL = base + "/fleet/k0s?arch=" + arch
	}

	if err := s.platformManager.ConsumeEnrollmentToken(req.Token); err != nil {
		// Lost a race with a concurrent enrollment using the same token.
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	slog.Info("Enrolled Linux worker into fleet", "mac", mac, "hostname", hostname, "ip", saved.IP, "arch", arch)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, fleetEnrollResponse{
		MAC:        mac,
		Hostname:   hostname,
		JoinToken:  joinToken,
		Endpoint:   s.resolveControlPlaneEndpoint(),
		K0sVersion: k0sVer,
		K0sURL:     k0sURL,
		K0sSHA256:  k0s.PinnedSHA256ForArch(k0sVer, arch),
		BootyURL:   base,
	})
}

func (s *Server) handleFleetK0sRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil || s.platformManager.Mode() != platform.ModeFleet {
		writeError(w, http.StatusConflict, platform.ErrNotFleetMode.Error())
		return
	}
	arch := k0s.NormalizeArch(r.URL.Query().Get("arch"))
	if arch != "amd64" && arch != "arm64" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported architecture %q", arch))
		return
	}
	p, ok := cachedK0sPathForArch(arch)
	if !ok {
		writeError(w, http.StatusNotFound, "cached k0s binary not found on server")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, p)
}

func (s *Server) handleFleetJoinScriptRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil || s.platformManager.Mode() != platform.ModeFleet {
		writeError(w, http.StatusConflict, platform.ErrNotFleetMode.Error())
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(platform.RenderJoinScript(bootyBaseURL(r))))
}

func (s *Server) resolveControlPlaneEndpoint() string {
	if s.platformManager != nil {
		if ep := strings.TrimSpace(s.platformManager.State().ControlPlaneEndpoint); ep != "" {
			return ep
		}
	}
	if s.clusterManager != nil {
		if ep, err := s.clusterManager.Endpoint(hardware.Snapshot().Hosts); err == nil && ep != "" {
			return ep
		}
	}
	return strings.TrimSpace(viper.GetString(config.ServerIP))
}

func (s *Server) kubeconfigClient() (*k8s.Client, error) {
	kcPath := strings.TrimSpace(viper.GetString(config.Kubeconfig))
	if kcPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(kcPath)
	if err != nil {
		return nil, fmt.Errorf("reading --kubeconfig %s: %w", kcPath, err)
	}
	cfg, err := kubeadm.ParseKubeconfig(raw, filepath.Dir(kcPath))
	if err != nil {
		return nil, fmt.Errorf("parsing --kubeconfig %s: %w", kcPath, err)
	}
	return k8s.New(kubeadm.NewClient(cfg)), nil
}

// pruneAfterAppDeletion runs platform.PruneAfterAppDeletion in the
// background when the Argo CD Application of a disabled addon still exists,
// so the files its post-delete hook needs leave Git once Argo CD has
// deleted it (F22). One waiter at a time; it gives up after 20 minutes,
// and the next config sync prunes what is left.
func (s *Server) pruneAfterAppDeletion(cfg platform.BootstrapConfig) {
	if cfg.Manager == nil || cfg.Manager.GiteaToken() == "" {
		return // nothing in Git yet
	}
	gone := platform.ArgoAppGone(s.ctx, cfg.K8s)
	if gone == nil || len(platform.AwaitingAppDeletion(cfg.Manager.State(), gone)) == 0 {
		return
	}
	if !s.pruneWaiting.CompareAndSwap(false, true) {
		return
	}
	wait := s.pruneWait
	if wait == nil {
		wait = func(ctx context.Context, bc platform.BootstrapConfig) error {
			return platform.PruneAfterAppDeletion(ctx, bc, 15*time.Second, 20*time.Minute)
		}
	}
	go func() {
		defer s.pruneWaiting.Store(false)
		// A shutdown cancels s.ctx: that is not a failed prune.
		if err := wait(s.ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("Pruning the GitOps files of deleted addons failed", "error", err)
		}
	}()
}

func (s *Server) k8sClient() (*k8s.Client, error) {
	if s.pilot != nil && s.pilot.Client != nil && s.pilot.Client.Configured() {
		return s.pilot.Client, nil
	}
	if kc, err := s.kubeconfigClient(); kc != nil || err != nil {
		return kc, err
	}
	if s.clusterManager != nil && s.clusterManager.PKI != nil {
		ep := s.resolveControlPlaneEndpoint()
		if ep == "" {
			return nil, errors.New("control-plane endpoint is not configured")
		}
		kc, err := s.clusterManager.PKI.AdminKubeconfig(ep)
		if err != nil {
			return nil, err
		}
		cfg, err := kubeadm.ParseKubeconfig(kc, "")
		if err != nil {
			return nil, err
		}
		return k8s.New(kubeadm.NewClient(cfg)), nil
	}
	return nil, errors.New("no Kubernetes API client configured")
}

func cachedK0sPathForArch(arch string) (string, bool) {
	arch = k0s.NormalizeArch(arch)
	archPath := filepath.Join(config.ClusterPath("bin"), "k0s-"+arch)
	if info, err := os.Stat(archPath); err == nil && !info.IsDir() {
		return archPath, true
	}
	if arch == "amd64" {
		legacy := filepath.Join(config.ClusterPath("bin"), "k0s")
		if info, err := os.Stat(legacy); err == nil && !info.IsDir() {
			return legacy, true
		}
	}
	return "", false
}

func cachedK0sExistsForArch(arch string) bool {
	_, ok := cachedK0sPathForArch(arch)
	return ok
}

func isSafeHostHeader(hostport string) bool {
	if hostport == "" {
		return false
	}
	host := hostport
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		if n, err := strconv.Atoi(p); err != nil || n <= 0 || n > 65535 {
			return false
		}
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	return platform.ValidateDomain(host) == nil
}

// persistedBootyURL returns the Booty URL that is safe to commit into the
// GitOps repo. It never derives from the request Host header (which any client
// controls); when --serverIP is unset it returns "" so the renderer falls back
// to the persisted control-plane endpoint.
func persistedBootyURL() string {
	if hp := strings.TrimSpace(config.ServerHostPort()); hp != "" && !strings.HasPrefix(hp, ":") {
		return "http://" + hp
	}
	return ""
}

func bootyBaseURL(r *http.Request) string {
	if hp := strings.TrimSpace(config.ServerHostPort()); hp != "" && !strings.HasPrefix(hp, ":") {
		return "http://" + hp
	}
	if r != nil && isSafeHostHeader(strings.TrimSpace(r.Host)) {
		return "http://" + strings.TrimSpace(r.Host)
	}
	return "http://127.0.0.1:8080"
}

// decodeStrict decodes one JSON value and rejects unknown fields, so a
// client/server field-name mismatch fails loudly instead of being ignored.
func decodeStrict(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}
