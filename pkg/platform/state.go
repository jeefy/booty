// Package platform manages Booty's homelab platform lifecycle: the
// off/solo/fleet mode state machine, the one-way solo->fleet promotion
// ratchet, fleet enrollment tokens, OS-agnostic Linux host systemd/k0s
// unit rendering, and day-0 storage manifests.
package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/config"
)

// Mode describes whether Booty is running as a classic PXE-only server
// ("off"), a single-node homelab ("solo"), or a multi-node fleet ("fleet").
type Mode string

const (
	ModeOff   Mode = "off"
	ModeSolo  Mode = "solo"
	ModeFleet Mode = "fleet"
)

// ExposureMode controls how platform and user services are exposed.
type ExposureMode string

const (
	ExposureSimple ExposureMode = "simple"
	ExposureCustom ExposureMode = "custom"
)

// MonitoringProfile controls whether Booty uses its built-in lightweight
// monitor ("lite") or kube-prometheus-stack ("prometheus").
type MonitoringProfile string

const (
	MonitoringLite       MonitoringProfile = "lite"
	MonitoringPrometheus MonitoringProfile = "prometheus"
)

// GiteaDB selects the database backing Gitea.
type GiteaDB string

const (
	GiteaDBSQLite   GiteaDB = "sqlite"
	GiteaDBPostgres GiteaDB = "postgres"
)

// TLSMode selects certificate issuance for exposed services.
type TLSMode string

const (
	TLSLocalCA TLSMode = "local-ca"
	TLSACME    TLSMode = "acme"
)

// Sentinel errors returned by mode transitions and enrollment guards.
var (
	ErrDowngradeUnsupported = errors.New("fleet mode cannot be downgraded to solo mode")
	// ErrFleetRequiresPromotion is returned when fleet mode is requested on a
	// data dir that was never promoted (fleet needs an endpoint and tokens).
	ErrFleetRequiresPromotion = errors.New("fleet mode requires promoting an existing solo platform (bootyctl fleet promote)")
	ErrAlreadyFleet           = errors.New("cluster is already in fleet mode")
	ErrPlatformDisabled       = errors.New("platform mode is off; initialize solo or fleet mode first")
	ErrNotFleetMode           = errors.New("cluster is in solo mode; promote to fleet mode first")
	ErrConfirmationRequired   = errors.New("promoting from solo to fleet is irreversible and requires explicit confirmation")
	ErrUnreachableEndpoint    = errors.New("control-plane endpoint must be a reachable non-loopback IP or hostname before promoting to fleet mode")
)

const (
	StateFileName      = "state.json"
	EnrollmentFileName = "enrollment.json"
)

// NetworkingConfig captures the cluster's exposure and ingress configuration.
type NetworkingConfig struct {
	Exposure    ExposureMode `json:"exposure"`
	Domain      string       `json:"domain,omitempty"`
	MetalLBPool string       `json:"metallbPool,omitempty"`
	TLS         TLSMode      `json:"tls"`
	// SimpleDomain is the nip.io base domain recorded once the platform is
	// bootstrapped without a custom domain. BaseDomain keeps using it, so
	// endpoint and pool changes do not rename the hosts (D-B8).
	SimpleDomain string `json:"simpleDomain,omitempty"`
}

// BootstrapStep tracks one stage of Day-0 platform bootstrap.
type BootstrapStep struct {
	Name      string `json:"name"`
	Status    string `json:"status"` // pending, running, ready, failed
	Message   string `json:"message,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// BootstrapState tracks overall Day-0 bootstrap progress.
type BootstrapState struct {
	Phase       string          `json:"phase"` // pending, running, ready, failed
	StartedAt   string          `json:"startedAt,omitempty"`
	CompletedAt string          `json:"completedAt,omitempty"`
	LastError   string          `json:"lastError,omitempty"`
	Steps       []BootstrapStep `json:"steps,omitempty"`
	// Repo and BootyImage record the bootstrap inputs so later config syncs
	// render the same repo/image instead of compile-time defaults.
	// BootyImageSource is BootyImageGiven or BootyImageDefault; a default
	// image is derived again on every bootstrap and sync.
	Repo             string `json:"repo,omitempty"`
	BootyImage       string `json:"bootyImage,omitempty"`
	BootyImageSource string `json:"bootyImageSource,omitempty"`
}

// BackupProvider selects the Velero object-storage backend.
type BackupProvider string

const (
	BackupProviderS3    BackupProvider = "s3"
	BackupProviderGCP   BackupProvider = "gcp"
	BackupProviderAzure BackupProvider = "azure"
)

// BackupConfig configures out-of-the-box Velero cluster + volume backups.
// Provider credentials are NEVER persisted here or committed to Git; they are
// written directly into Kubernetes Secret `velero/cloud-credentials`.
type BackupConfig struct {
	Enabled            bool           `json:"enabled"`
	Provider           BackupProvider `json:"provider,omitempty"`           // s3, gcp, azure
	Bucket             string         `json:"bucket,omitempty"`             // bucket/container name
	Region             string         `json:"region,omitempty"`             // S3 region (default us-east-1)
	Endpoint           string         `json:"endpoint,omitempty"`           // optional S3-compatible URL (MinIO/R2/B2)
	Prefix             string         `json:"prefix,omitempty"`             // optional bucket prefix
	DailySchedule      string         `json:"dailySchedule,omitempty"`      // default "0 2 * * *"
	WeeklySchedule     string         `json:"weeklySchedule,omitempty"`     // default "0 3 * * 0"
	DailyTTL           string         `json:"dailyTTL,omitempty"`           // default "168h0m0s" (7d)
	WeeklyTTL          string         `json:"weeklyTTL,omitempty"`          // default "336h0m0s" (14d)
	IncludedNamespaces []string       `json:"includedNamespaces,omitempty"` // daily-critical namespaces
	HasCredentials     bool           `json:"hasCredentials,omitempty"`
}

// KuredConfig configures the Kubernetes Reboot Daemon.
type KuredConfig struct {
	Enabled    bool     `json:"enabled"`
	Period     string   `json:"period,omitempty"`     // default "15m"
	TimeZone   string   `json:"timeZone,omitempty"`   // default "UTC"
	StartTime  string   `json:"startTime,omitempty"`  // default "08:00"
	EndTime    string   `json:"endTime,omitempty"`    // default "17:00"
	RebootDays []string `json:"rebootDays,omitempty"` // default mon..sun
}

// DeschedulerConfig configures automated pod rebalancing across cluster nodes.
type DeschedulerConfig struct {
	Enabled             bool   `json:"enabled"`
	Schedule            string `json:"schedule,omitempty"`            // default "*/10 * * * *"
	LowNodePodThreshold int    `json:"lowNodePodThreshold,omitempty"` // default 40
	TargetPodThreshold  int    `json:"targetPodThreshold,omitempty"`  // default 65
}

// SpegelConfig configures peer-to-peer OCI container image caching across nodes.
type SpegelConfig struct {
	Enabled            bool     `json:"enabled"`
	MirroredRegistries []string `json:"mirroredRegistries,omitempty"`
	HostPort           int      `json:"hostPort,omitempty"` // default 30020
	NodePort           int      `json:"nodePort,omitempty"` // default 30021
}

// DNSRewrite maps a LAN domain (exact or wildcard) to an IP address.
type DNSRewrite struct {
	Domain string `json:"domain"`
	Answer string `json:"answer"`
}

// DNSConfig configures split-horizon CoreDNS and AdGuard Home out of the box.
type DNSConfig struct {
	CoreDNSEnabled     bool         `json:"corednsEnabled"`
	AdGuardEnabled     bool         `json:"adguardEnabled"`
	AdGuardReplicas    int          `json:"adguardReplicas,omitempty"`    // 1 in solo, 2 in fleet
	AdGuardIP          string       `json:"adguardIP,omitempty"`          // optional static MetalLB IP
	AdGuardSecondaryIP string       `json:"adguardSecondaryIP,omitempty"` // optional HA MetalLB IP
	Upstreams          []string     `json:"upstreams,omitempty"`          // fallback resolvers
	Rewrites           []DNSRewrite `json:"rewrites,omitempty"`           // extra custom DNS rewrites
}

// StorageReclaimPolicy is a StorageClass reclaimPolicy.
type StorageReclaimPolicy string

const (
	StorageReclaimDelete StorageReclaimPolicy = "Delete"
	StorageReclaimRetain StorageReclaimPolicy = "Retain"
)

// StorageDefaultClass selects which democratic-csi StorageClass, if any, is
// annotated as the cluster default.
type StorageDefaultClass string

const (
	StorageDefaultNone    StorageDefaultClass = ""
	StorageDefaultDataset StorageDefaultClass = "dataset"
	StorageDefaultZvol    StorageDefaultClass = "zvol"
)

// StorageConfig configures the democratic-csi ZFS local storage addon
// (zfs-local-dataset, optionally zfs-local-zvol) on booty.dev/zfs=true nodes.
type StorageConfig struct {
	Enabled bool `json:"enabled"`
	// ParentDataset holds provisioned volumes: filesystems under
	// <parent>/datasets, zvols under <parent>/zvols (e.g. tank/k8s).
	ParentDataset string `json:"parentDataset,omitempty"`
	// SnapshotParentDataset holds detached snapshots/clones; default
	// <parentDataset>-snapshots. Must not overlap ParentDataset.
	SnapshotParentDataset string               `json:"snapshotParentDataset,omitempty"`
	DefaultClass          StorageDefaultClass  `json:"defaultClass,omitempty"`
	Zvol                  bool                 `json:"zvol"`
	ReclaimPolicy         StorageReclaimPolicy `json:"reclaimPolicy,omitempty"` // default Delete
}

// EffectiveSnapshotParent returns the snapshot parent dataset, derived from
// ParentDataset when unset.
func (c StorageConfig) EffectiveSnapshotParent() string {
	if v := strings.TrimSpace(c.SnapshotParentDataset); v != "" {
		return v
	}
	if p := strings.TrimSpace(c.ParentDataset); p != "" {
		return p + "-snapshots"
	}
	return ""
}

// AddonsConfig bundles Booty's built-in homelab infrastructure addons.
type AddonsConfig struct {
	Initialized bool              `json:"initialized,omitempty"`
	Backups     BackupConfig      `json:"backups"`
	Kured       KuredConfig       `json:"kured"`
	Descheduler DeschedulerConfig `json:"descheduler"`
	Spegel      SpegelConfig      `json:"spegel"`
	DNS         DNSConfig         `json:"dns"`
	Storage     StorageConfig     `json:"storage"`
	Dex         DexConfig         `json:"dex"`
	Fleet       FleetConfig       `json:"fleet"`
}

// DefaultAddonsConfig returns Booty's opinionated out-of-the-box addon defaults:
// Kured, Descheduler, Spegel, CoreDNS, and AdGuard enabled; Velero backups ready
// to enable as soon as the operator configures a bucket + credentials.
func DefaultAddonsConfig(mode Mode) AddonsConfig {
	adguardReplicas := 1
	if mode == ModeFleet {
		adguardReplicas = 2
	}
	return AddonsConfig{
		Initialized: true,
		Backups: BackupConfig{
			Enabled:        false,
			Provider:       BackupProviderS3,
			Region:         "us-east-1",
			DailySchedule:  "0 2 * * *",
			WeeklySchedule: "0 3 * * 0",
			DailyTTL:       "168h0m0s",
			WeeklyTTL:      "336h0m0s",
			IncludedNamespaces: []string{
				"argocd", "gitea", "monitoring", "velero", "adguard", "default",
			},
		},
		Kured: KuredConfig{
			Enabled:    true,
			Period:     "15m",
			TimeZone:   "UTC",
			StartTime:  "08:00",
			EndTime:    "17:00",
			RebootDays: []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		},
		Descheduler: DeschedulerConfig{
			Enabled:             true,
			Schedule:            "*/10 * * * *",
			LowNodePodThreshold: 40,
			TargetPodThreshold:  65,
		},
		Spegel: SpegelConfig{
			Enabled: true,
			MirroredRegistries: []string{
				"https://docker.io",
				"https://ghcr.io",
				"https://quay.io",
				"https://registry.k8s.io",
			},
			HostPort: DefaultSpegelHostPort,
			NodePort: DefaultSpegelNodePort,
		},
		DNS: DNSConfig{
			CoreDNSEnabled:  true,
			AdGuardEnabled:  true,
			AdGuardReplicas: adguardReplicas,
			Upstreams:       []string{"1.1.1.1", "9.9.9.9"},
		},
		Storage: StorageConfig{ReclaimPolicy: StorageReclaimDelete},
	}
}

// State is the persisted platform configuration and lifecycle state.
type State struct {
	Mode                 Mode              `json:"mode"`
	ClusterName          string            `json:"clusterName"`
	ControlPlaneEndpoint string            `json:"controlPlaneEndpoint,omitempty"`
	Networking           NetworkingConfig  `json:"networking"`
	Monitoring           MonitoringProfile `json:"monitoring"`
	GiteaDB              GiteaDB           `json:"giteaDB"`
	Addons               AddonsConfig      `json:"addons"`
	Bootstrap            BootstrapState    `json:"bootstrap"`
	PromotedAt           string            `json:"promotedAt,omitempty"`
	// ClusterDistribution is the Kubernetes distribution Booty provisions
	// ("k0s" or "kubeadm", from --clusterDistribution). Empty means k0s,
	// which is what `bootyctl up` installs.
	ClusterDistribution string `json:"clusterDistribution,omitempty"`
}

// PromoteRequest carries the operator's confirmation and optional upgrades
// when promoting a solo node to fleet mode.
type PromoteRequest struct {
	Confirm     bool              `json:"confirm"`
	Endpoint    string            `json:"endpoint,omitempty"`
	MetalLBPool string            `json:"metallbPool,omitempty"`
	Domain      string            `json:"domain,omitempty"`
	Monitoring  MonitoringProfile `json:"monitoring,omitempty"`
}

// PromoteResult is returned by Promote after transitioning solo -> fleet.
type PromoteResult struct {
	State           State    `json:"state"`
	Warnings        []string `json:"warnings"`
	EnrollmentToken string   `json:"enrollmentToken,omitempty"`
	TokenExpiresAt  string   `json:"tokenExpiresAt,omitempty"`
}

// ValidateMode checks that m is a recognized platform mode.
func ValidateMode(m string) error {
	switch Mode(m) {
	case ModeOff, ModeSolo, ModeFleet:
		return nil
	}
	return fmt.Errorf("invalid platform mode %q: must be %q, %q or %q", m, ModeOff, ModeSolo, ModeFleet)
}

// ValidateMonitoring checks that p is a recognized monitoring profile.
func ValidateMonitoring(p string) error {
	switch MonitoringProfile(p) {
	case MonitoringLite, MonitoringPrometheus:
		return nil
	}
	return fmt.Errorf("invalid monitoring profile %q: must be %q or %q", p, MonitoringLite, MonitoringPrometheus)
}

// ValidateExposure checks that e is a recognized exposure mode.
func ValidateExposure(e string) error {
	switch ExposureMode(e) {
	case ExposureSimple, ExposureCustom:
		return nil
	}
	return fmt.Errorf("invalid exposure mode %q: must be %q or %q", e, ExposureSimple, ExposureCustom)
}

// ValidateGiteaDB checks that db is a recognized Gitea DB backend.
func ValidateGiteaDB(db string) error {
	switch GiteaDB(db) {
	case GiteaDBSQLite, GiteaDBPostgres:
		return nil
	}
	return fmt.Errorf("invalid gitea database %q: must be %q or %q", db, GiteaDBSQLite, GiteaDBPostgres)
}

// ValidateBackupProvider checks that p is a recognized Velero provider.
func ValidateBackupProvider(p string) error {
	switch BackupProvider(p) {
	case BackupProviderS3, BackupProviderGCP, BackupProviderAzure:
		return nil
	}
	return fmt.Errorf("invalid backup provider %q: must be %q, %q or %q", p, BackupProviderS3, BackupProviderGCP, BackupProviderAzure)
}

var (
	validDomainRe   = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)
	validWildcardRe = regexp.MustCompile(`^(\*\.)?[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)
	validK8sNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	validRebootDay  = map[string]bool{
		"sun": true, "mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true,
	}
)

func rejectControlChars(field, val string) error {
	for _, r := range val {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s must not contain control characters or newlines", field)
		}
	}
	return nil
}

// ValidateMetalLBPool validates a MetalLB address pool (IP, CIDR, or startIP-endIP).
func ValidateMetalLBPool(pool string) error {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return nil
	}
	if err := rejectControlChars("metallbPool", pool); err != nil {
		return err
	}
	if a, b, ok := strings.Cut(pool, "-"); ok {
		start, err1 := netip.ParseAddr(strings.TrimSpace(a))
		end, err2 := netip.ParseAddr(strings.TrimSpace(b))
		if err1 != nil || err2 != nil || start.Is4() != end.Is4() || end.Less(start) {
			return fmt.Errorf("invalid metallbPool range %q", pool)
		}
		return nil
	}
	if _, err := netip.ParsePrefix(pool); err == nil {
		return nil
	}
	if _, err := netip.ParseAddr(pool); err == nil {
		return nil
	}
	return fmt.Errorf("invalid metallbPool %q (expected IP, CIDR, or startIP-endIP)", pool)
}

// ValidateDomain validates a DNS domain name without control characters or whitespace.
func ValidateDomain(domain string) error {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return nil
	}
	if len(domain) > 253 || !validDomainRe.MatchString(domain) {
		return fmt.Errorf("invalid domain %q", domain)
	}
	return nil
}

// ValidateState validates networking and addon fields before persisting.
func ValidateState(st State) error {
	if err := ValidateDomain(st.Networking.Domain); err != nil {
		return err
	}
	if err := ValidateDomain(st.Networking.SimpleDomain); err != nil {
		return fmt.Errorf("networking.simpleDomain: %w", err)
	}
	if err := ValidateMetalLBPool(st.Networking.MetalLBPool); err != nil {
		return err
	}
	if st.Addons.Fleet.Enabled && st.Addons.Fleet.Telemetry && st.Monitoring != MonitoringPrometheus {
		return errors.New("fleet.telemetry needs monitoring: prometheus (the collector exports to Prometheus)")
	}
	return ValidateAddons(st.Addons)
}

// ValidateAddons checks that enabled platform addons have valid settings.
func ValidateAddons(a AddonsConfig) error {
	for _, kv := range [][2]string{
		{"backups.bucket", a.Backups.Bucket},
		{"backups.region", a.Backups.Region},
		{"backups.endpoint", a.Backups.Endpoint},
		{"backups.prefix", a.Backups.Prefix},
		{"backups.dailySchedule", a.Backups.DailySchedule},
		{"backups.weeklySchedule", a.Backups.WeeklySchedule},
		{"backups.dailyTTL", a.Backups.DailyTTL},
		{"backups.weeklyTTL", a.Backups.WeeklyTTL},
		{"kured.period", a.Kured.Period},
		{"kured.timeZone", a.Kured.TimeZone},
		{"kured.startTime", a.Kured.StartTime},
		{"kured.endTime", a.Kured.EndTime},
		{"descheduler.schedule", a.Descheduler.Schedule},
	} {
		if err := rejectControlChars(kv[0], kv[1]); err != nil {
			return err
		}
	}
	if a.Backups.Enabled {
		if err := ValidateBackupProvider(string(a.Backups.Provider)); err != nil {
			return err
		}
		if strings.TrimSpace(a.Backups.Bucket) == "" {
			return errors.New("backups require a bucket name when enabled")
		}
	}
	for _, ns := range a.Backups.IncludedNamespaces {
		if !validK8sNameRe.MatchString(strings.TrimSpace(ns)) {
			return fmt.Errorf("invalid backup namespace %q", ns)
		}
	}
	for _, day := range a.Kured.RebootDays {
		if !validRebootDay[strings.ToLower(strings.TrimSpace(day))] {
			return fmt.Errorf("invalid kured rebootDay %q", day)
		}
	}
	if a.Descheduler.LowNodePodThreshold < 0 || a.Descheduler.TargetPodThreshold < 0 ||
		(a.Descheduler.LowNodePodThreshold > 0 && a.Descheduler.TargetPodThreshold > 0 && a.Descheduler.LowNodePodThreshold >= a.Descheduler.TargetPodThreshold) {
		return errors.New("descheduler lowNodePodThreshold must be less than targetPodThreshold")
	}
	if err := validateAddonValues(a); err != nil {
		return err
	}
	if err := validateStorage(a.Storage); err != nil {
		return err
	}
	if err := validateDex(a.Dex); err != nil {
		return err
	}
	if err := validateFleet(a); err != nil {
		return err
	}
	for _, reg := range a.Spegel.MirroredRegistries {
		r := strings.TrimSpace(reg)
		if r == "" {
			continue
		}
		if err := rejectControlChars("spegel.mirroredRegistries", r); err != nil {
			return err
		}
		if strings.ContainsAny(r, " \t") || (!strings.HasPrefix(r, "https://") && !strings.HasPrefix(r, "http://")) {
			return fmt.Errorf("invalid spegel registry URL %q", r)
		}
	}
	if a.DNS.AdGuardReplicas < 0 || a.DNS.AdGuardReplicas > 5 {
		return fmt.Errorf("adguard replicas %d must be between 1 and 5 (0 = default)", a.DNS.AdGuardReplicas)
	}
	if ip := strings.TrimSpace(a.DNS.AdGuardIP); ip != "" {
		if _, err := netip.ParseAddr(ip); err != nil {
			return fmt.Errorf("invalid dns.adguardIP %q: must be an IP address", ip)
		}
	}
	if ip := strings.TrimSpace(a.DNS.AdGuardSecondaryIP); ip != "" {
		if _, err := netip.ParseAddr(ip); err != nil {
			return fmt.Errorf("invalid dns.adguardSecondaryIP %q: must be an IP address", ip)
		}
	}
	for _, u := range a.DNS.Upstreams {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !isValidDNSForwardTarget(u) {
			return fmt.Errorf("invalid dns.upstreams entry %q: must be an IP or ip:port", u)
		}
	}
	for _, rw := range a.DNS.Rewrites {
		d := strings.TrimSpace(rw.Domain)
		ans := strings.TrimSpace(rw.Answer)
		if d == "" && ans == "" {
			continue
		}
		if !validWildcardRe.MatchString(d) {
			return fmt.Errorf("invalid dns rewrite domain %q", d)
		}
		if _, err := netip.ParseAddr(ans); err != nil {
			if !validDomainRe.MatchString(ans) {
				return fmt.Errorf("invalid dns rewrite answer %q", ans)
			}
		}
	}
	return nil
}

// DefaultState returns a fresh State for mode with opinionated defaults.
func DefaultState(mode Mode, endpoint string) State {
	if mode == "" {
		mode = ModeOff
	}
	return State{
		Mode:                 mode,
		ClusterName:          "homelab",
		ControlPlaneEndpoint: strings.TrimSpace(endpoint),
		Networking: NetworkingConfig{
			Exposure: ExposureSimple,
			TLS:      TLSLocalCA,
		},
		Monitoring: MonitoringLite,
		GiteaDB:    GiteaDBSQLite,
		Addons:     DefaultAddonsConfig(mode),
		Bootstrap: BootstrapState{
			Phase: "pending",
		},
	}
}

// Manager owns the persisted platform state and enrollment tokens under dir.
type Manager struct {
	mu      sync.RWMutex
	dir     string
	state   State
	tokens  []enrollmentRecord
	nowFunc func() time.Time
}

// Open loads platform state from dir, initializing it with defaults when absent.
// Persisted state is authoritative: a promoted (fleet) platform stays fleet
// even when the process is started with --platform=solo, since promotion is
// recorded in state.json rather than in the service env file. defaultMode only
// seeds fresh state and enables an "off" state; a fresh fleet state is refused
// with ErrFleetRequiresPromotion.
func Open(dir string, defaultMode Mode, defaultEndpoint string) (*Manager, error) {
	if err := ValidateMode(string(defaultMode)); err != nil {
		return nil, err
	}
	m := &Manager{
		dir:     dir,
		state:   DefaultState(defaultMode, defaultEndpoint),
		nowFunc: time.Now,
	}
	statePath := filepath.Join(dir, StateFileName)
	data, err := os.ReadFile(statePath)
	if err == nil {
		var loaded State
		if err := json.Unmarshal(data, &loaded); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", statePath, err)
		}
		if loaded.Mode == ModeOff && defaultMode == ModeFleet {
			return nil, ErrFleetRequiresPromotion
		}
		if loaded.Mode == ModeOff && defaultMode != ModeOff {
			loaded.Mode = defaultMode
		}
		if loaded.ControlPlaneEndpoint == "" && defaultEndpoint != "" {
			loaded.ControlPlaneEndpoint = strings.TrimSpace(defaultEndpoint)
		}
		applyStateDefaults(&loaded)
		freezeLegacySimpleDomain(&loaded)
		m.state = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %w", statePath, err)
	} else if defaultMode == ModeFleet {
		return nil, ErrFleetRequiresPromotion
	} else if defaultMode != ModeOff {
		if err := m.saveStateLocked(); err != nil {
			return nil, err
		}
	}
	if err := m.loadTokensLocked(); err != nil {
		return nil, err
	}
	return m, nil
}

func applyStateDefaults(st *State) {
	if st.ClusterName == "" {
		st.ClusterName = "homelab"
	}
	if st.Networking.Exposure == "" {
		st.Networking.Exposure = ExposureSimple
	}
	if st.Networking.TLS == "" {
		st.Networking.TLS = TLSLocalCA
	}
	if st.Monitoring == "" {
		st.Monitoring = MonitoringLite
	}
	if st.GiteaDB == "" {
		st.GiteaDB = GiteaDBSQLite
	}
	if st.Bootstrap.Phase == "" {
		st.Bootstrap.Phase = "pending"
	}
	def := DefaultAddonsConfig(st.Mode)
	if !st.Addons.Initialized {
		st.Addons = def
		return
	}
	if st.Addons.Backups.Provider == "" {
		st.Addons.Backups.Provider = def.Backups.Provider
	}
	if st.Addons.Backups.Region == "" {
		st.Addons.Backups.Region = def.Backups.Region
	}
	if st.Addons.Backups.DailySchedule == "" {
		st.Addons.Backups.DailySchedule = def.Backups.DailySchedule
	}
	if st.Addons.Backups.WeeklySchedule == "" {
		st.Addons.Backups.WeeklySchedule = def.Backups.WeeklySchedule
	}
	if st.Addons.Backups.DailyTTL == "" {
		st.Addons.Backups.DailyTTL = def.Backups.DailyTTL
	}
	if st.Addons.Backups.WeeklyTTL == "" {
		st.Addons.Backups.WeeklyTTL = def.Backups.WeeklyTTL
	}
	if len(st.Addons.Backups.IncludedNamespaces) == 0 {
		st.Addons.Backups.IncludedNamespaces = def.Backups.IncludedNamespaces
	}
	if st.Addons.Kured.Period == "" {
		st.Addons.Kured.Period = def.Kured.Period
	}
	if st.Addons.Kured.TimeZone == "" {
		st.Addons.Kured.TimeZone = def.Kured.TimeZone
	}
	if st.Addons.Kured.StartTime == "" {
		st.Addons.Kured.StartTime = def.Kured.StartTime
	}
	if st.Addons.Kured.EndTime == "" {
		st.Addons.Kured.EndTime = def.Kured.EndTime
	}
	if len(st.Addons.Kured.RebootDays) == 0 {
		st.Addons.Kured.RebootDays = def.Kured.RebootDays
	}
	if st.Addons.Descheduler.Schedule == "" {
		st.Addons.Descheduler.Schedule = def.Descheduler.Schedule
	}
	if st.Addons.Descheduler.LowNodePodThreshold <= 0 {
		st.Addons.Descheduler.LowNodePodThreshold = def.Descheduler.LowNodePodThreshold
	}
	if st.Addons.Descheduler.TargetPodThreshold <= 0 {
		st.Addons.Descheduler.TargetPodThreshold = def.Descheduler.TargetPodThreshold
	}
	if len(st.Addons.Spegel.MirroredRegistries) == 0 {
		st.Addons.Spegel.MirroredRegistries = def.Spegel.MirroredRegistries
	}
	if st.Addons.Spegel.HostPort <= 0 {
		st.Addons.Spegel.HostPort = def.Spegel.HostPort
	}
	if st.Addons.Spegel.NodePort <= 0 {
		st.Addons.Spegel.NodePort = def.Spegel.NodePort
	}
	if st.Addons.Storage.ReclaimPolicy == "" {
		st.Addons.Storage.ReclaimPolicy = def.Storage.ReclaimPolicy
	}
	if st.Addons.DNS.AdGuardReplicas <= 0 {
		st.Addons.DNS.AdGuardReplicas = def.DNS.AdGuardReplicas
	}
	if len(st.Addons.DNS.Upstreams) == 0 {
		st.Addons.DNS.Upstreams = def.DNS.Upstreams
	}
}

// Dir returns the platform state directory.
func (m *Manager) Dir() string { return m.dir }

// State returns a snapshot of the current platform state.
func (m *Manager) State() State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.state
	if len(m.state.Bootstrap.Steps) > 0 {
		cp.Bootstrap.Steps = append([]BootstrapStep(nil), m.state.Bootstrap.Steps...)
	}
	if len(m.state.Addons.Backups.IncludedNamespaces) > 0 {
		cp.Addons.Backups.IncludedNamespaces = append([]string(nil), m.state.Addons.Backups.IncludedNamespaces...)
	}
	if len(m.state.Addons.Kured.RebootDays) > 0 {
		cp.Addons.Kured.RebootDays = append([]string(nil), m.state.Addons.Kured.RebootDays...)
	}
	if len(m.state.Addons.Spegel.MirroredRegistries) > 0 {
		cp.Addons.Spegel.MirroredRegistries = append([]string(nil), m.state.Addons.Spegel.MirroredRegistries...)
	}
	if c := m.state.Addons.Dex.Connector; c != nil {
		cc := *c
		cc.Config = c.Config.clone()
		cp.Addons.Dex.Connector = &cc
	}
	if len(m.state.Addons.DNS.Upstreams) > 0 {
		cp.Addons.DNS.Upstreams = append([]string(nil), m.state.Addons.DNS.Upstreams...)
	}
	if len(m.state.Addons.DNS.Rewrites) > 0 {
		cp.Addons.DNS.Rewrites = append([]DNSRewrite(nil), m.state.Addons.DNS.Rewrites...)
	}
	return cp
}

// SetClusterDistribution records the cluster distribution Booty runs with
// (in memory; it is persisted with the next save). Renderers use it for
// distribution-specific paths such as the kubelet root dir.
func (m *Manager) SetClusterDistribution(d string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.ClusterDistribution = d
}

// KubeletDir is the kubelet root dir on the cluster's nodes:
// /var/lib/k0s/kubelet under k0s, /var/lib/kubelet under kubeadm.
func (st State) KubeletDir() string {
	if !st.onK0s() {
		return KubeadmKubeletDir
	}
	return K0sKubeletDir
}

// onK0s reports whether the cluster runs k0s: any distribution but kubeadm,
// including empty, which is what `bootyctl up` installs. Every k0s-specific
// render (kubelet dir, containerd paths, control-plane monitoring) uses it,
// so they agree on an empty distribution.
func (st State) onK0s() bool {
	return st.ClusterDistribution != DistributionKubeadm
}

// Mode returns the current platform mode.
func (m *Manager) Mode() Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state.Mode
}

// UpdateConfig atomically mutates non-mode configuration fields under lock and
// persists state.json. Any attempt to downgrade mode is rejected.
func (m *Manager) UpdateConfig(fn func(*State) error) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.state
	next := m.state
	if err := fn(&next); err != nil {
		return State{}, err
	}
	if err := ValidateTransition(m.state.Mode, next.Mode); err != nil {
		return State{}, err
	}
	applyStateDefaults(&next)
	if err := ValidateState(next); err != nil {
		return State{}, err
	}
	m.state = next
	if err := m.saveStateLocked(); err != nil {
		m.state = prev
		return State{}, err
	}
	return m.state, nil
}

// Save replaces non-mode configuration fields while enforcing the one-way
// mode ratchet.
func (m *Manager) Save(next State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.state
	if err := ValidateTransition(m.state.Mode, next.Mode); err != nil {
		return err
	}
	applyStateDefaults(&next)
	if err := ValidateState(next); err != nil {
		return err
	}
	m.state = next
	if err := m.saveStateLocked(); err != nil {
		m.state = prev
		return err
	}
	return nil
}

// ValidateTransition enforces that fleet mode can never move back to solo or off.
func ValidateTransition(from, to Mode) error {
	if err := ValidateMode(string(to)); err != nil {
		return err
	}
	if from == ModeFleet && to != ModeFleet {
		return ErrDowngradeUnsupported
	}
	return nil
}

// PromoteWarnings builds the operator-facing warning list shown before
// confirming a solo -> fleet promotion.
func (m *Manager) PromoteWarnings(req PromoteRequest) []string {
	m.mu.RLock()
	st := m.state
	m.mu.RUnlock()

	ep := strings.TrimSpace(req.Endpoint)
	if ep == "" {
		ep = st.ControlPlaneEndpoint
	}
	warnings := []string{
		"One-way transition: promoting from solo mode to fleet mode cannot be reversed back to solo mode.",
		fmt.Sprintf("Reachable endpoint required: joining nodes will connect to %s:6443; ensure this address is a static IP, DHCP reservation, or VIP/DNS name.", nonEmptyOr(ep, "<unset>")),
		"Storage node affinity: existing volumes created on local-path are pinned to this node's disk; install a shared StorageClass (NFS, democratic-csi, or Longhorn) for workloads that must move between nodes.",
	}
	if st.Monitoring == MonitoringLite && req.Monitoring != MonitoringPrometheus {
		warnings = append(warnings, "Monitoring remains on 'lite' (built-in Booty monitor). You can switch to 'prometheus' (kube-prometheus-stack) now or later.")
	}
	if st.Networking.MetalLBPool == "" && strings.TrimSpace(req.MetalLBPool) == "" {
		warnings = append(warnings, "No MetalLB IP pool is configured: platform bootstrap requires one so Envoy Gateway can serve ports 80/443.")
	}
	fleet := st
	fleet.Mode = ModeFleet
	if SpegelDeployed(fleet) {
		// Promote applies the request's profile over the state's, so name
		// the crash-loop alert of the profile in effect afterwards.
		mon := st.Monitoring
		if req.Monitoring != "" {
			mon = req.Monitoring
		}
		alert := "PodCrashLoopBackOff"
		if mon == MonitoringPrometheus {
			alert = "PodCrashLooping"
		}
		warnings = append(warnings, fmt.Sprintf("Spegel deploys with fleet mode: it needs a peer on another node, so until the first node joins, its Argo CD Application stays Progressing and its pod restarts, which raises crash-loop alerts (%s). A fleet that is back at one node behaves the same.", alert))
	}
	return warnings
}

// Promote performs the one-way solo -> fleet transition. It validates
// confirmation and endpoint reachability, applies optional fleet upgrades,
// persists state.json, and mints an initial 24h enrollment token.
func (m *Manager) Promote(req PromoteRequest) (PromoteResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch m.state.Mode {
	case ModeOff:
		return PromoteResult{}, ErrPlatformDisabled
	case ModeFleet:
		return PromoteResult{}, ErrAlreadyFleet
	}
	if !req.Confirm {
		return PromoteResult{}, ErrConfirmationRequired
	}

	ep := strings.TrimSpace(req.Endpoint)
	if ep == "" {
		ep = m.state.ControlPlaneEndpoint
	}
	if err := validateFleetEndpoint(ep); err != nil {
		return PromoteResult{}, err
	}
	if req.Monitoring != "" {
		if err := ValidateMonitoring(string(req.Monitoring)); err != nil {
			return PromoteResult{}, err
		}
	}

	prev := m.state
	next := m.state
	next.ControlPlaneEndpoint = ep
	if pool := strings.TrimSpace(req.MetalLBPool); pool != "" {
		next.Networking.MetalLBPool = pool
	}
	if dom := strings.TrimSpace(req.Domain); dom != "" {
		next.Networking.Domain = dom
		next.Networking.Exposure = ExposureCustom
	}
	if req.Monitoring != "" {
		next.Monitoring = req.Monitoring
	}
	if err := ValidateState(next); err != nil {
		return PromoteResult{}, err
	}
	if err := ValidateAdGuardIPs(m.state, next); err != nil {
		return PromoteResult{}, err
	}
	now := m.nowFunc().UTC()
	next.Mode = ModeFleet
	next.PromotedAt = now.Format(time.RFC3339)

	m.state = next
	if err := m.saveStateLocked(); err != nil {
		m.state = prev
		return PromoteResult{}, err
	}
	rawTok, exp, err := m.mintEnrollmentTokenLocked(DefaultEnrollmentTTL, "initial fleet promotion")
	if err != nil {
		return PromoteResult{}, fmt.Errorf("minting initial enrollment token: %w", err)
	}

	cp := m.state
	return PromoteResult{
		State:           cp,
		Warnings:        m.promoteWarningsLocked(ep),
		EnrollmentToken: rawTok,
		TokenExpiresAt:  exp.Format(time.RFC3339),
	}, nil
}

func (m *Manager) promoteWarningsLocked(ep string) []string {
	return []string{
		"Cluster promoted to fleet mode (irreversible).",
		fmt.Sprintf("Workers will connect to %s:6443.", ep),
		"Existing local-path PVCs remain bound to the control-plane node.",
	}
}

// UpdateBootstrap persists an updated bootstrap state snapshot.
func (m *Manager) UpdateBootstrap(b BootstrapState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Steps = append([]BootstrapStep(nil), b.Steps...)
	m.state.Bootstrap = b
	return m.saveStateLocked()
}

func (m *Manager) saveStateLocked() error {
	m.freezeSimpleDomainLocked()
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("creating platform dir %s: %w", m.dir, err)
	}
	data, err := json.MarshalIndent(m.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding platform state: %w", err)
	}
	data = append(data, '\n')
	return config.WriteFileAtomic(filepath.Join(m.dir, StateFileName), data, 0o600)
}

func validateFleetEndpoint(endpoint string) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return ErrUnreachableEndpoint
	}
	host, _, err := config.ParseHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnreachableEndpoint, err)
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("%w: %q is loopback", ErrUnreachableEndpoint, host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return fmt.Errorf("%w: %q is not reachable from other hosts", ErrUnreachableEndpoint, host)
		}
	}
	return nil
}

func nonEmptyOr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// ValidateConfig applies defaults to a copy of st and validates it, letting
// callers reject a config change before performing side effects.
func ValidateConfig(st State) error {
	applyStateDefaults(&st)
	return ValidateState(st)
}

var (
	clockRe     = regexp.MustCompile(`^([01]?[0-9]|2[0-3]):[0-5][0-9]$`)
	cronFieldRe = regexp.MustCompile(`^[0-9A-Za-z*/,?-]+$`)
	cronMacros  = map[string]bool{"@yearly": true, "@annually": true, "@monthly": true, "@weekly": true, "@daily": true, "@midnight": true, "@hourly": true}
)

// ValidateCron accepts a five-field cron expression or a standard @macro.
// allowEvery additionally accepts Velero's "@every <duration>".
func ValidateCron(field, expr string, allowEvery bool) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil
	}
	if cronMacros[expr] {
		return nil
	}
	if d, ok := strings.CutPrefix(expr, "@every "); ok && allowEvery {
		if v, err := time.ParseDuration(strings.TrimSpace(d)); err != nil || v <= 0 {
			return fmt.Errorf("invalid %s %q: @every needs a positive duration", field, expr)
		}
		return nil
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return fmt.Errorf("invalid %s %q: want 5 cron fields (minute hour day month weekday), got %d", field, expr, len(fields))
	}
	for _, f := range fields {
		if !cronFieldRe.MatchString(f) {
			return fmt.Errorf("invalid %s %q: bad cron field %q", field, expr, f)
		}
	}
	return nil
}

func validatePositiveDuration(field, v string) error {
	if v = strings.TrimSpace(v); v == "" {
		return nil
	}
	if d, err := time.ParseDuration(v); err != nil || d <= 0 {
		return fmt.Errorf("invalid %s %q: want a positive duration like 15m or 168h", field, v)
	}
	return nil
}

// validateAddonValues checks addon settings for meaning (not just safe
// characters), so mistakes fail here rather than as Argo CD sync errors.
func validateStorage(c StorageConfig) error {
	switch c.ReclaimPolicy {
	case "", StorageReclaimDelete, StorageReclaimRetain:
	default:
		return fmt.Errorf("invalid storage.reclaimPolicy %q: want Delete or Retain", c.ReclaimPolicy)
	}
	switch c.DefaultClass {
	case StorageDefaultNone, StorageDefaultDataset:
	case StorageDefaultZvol:
		if !c.Zvol {
			return errors.New("storage.defaultClass zvol requires storage.zvol")
		}
	default:
		return fmt.Errorf("invalid storage.defaultClass %q: want dataset, zvol or empty", c.DefaultClass)
	}
	parent := c.ParentDataset
	if parent == "" {
		if c.Enabled {
			return errors.New("storage requires storage.parentDataset when enabled")
		}
		if c.SnapshotParentDataset != "" {
			return errors.New("storage.snapshotParentDataset requires storage.parentDataset")
		}
		return nil
	}
	if err := ValidateZFSDatasetName("storage.parentDataset", parent); err != nil {
		return err
	}
	if !strings.Contains(parent, "/") {
		return fmt.Errorf("invalid storage.parentDataset %q: use a child dataset (pool/name), not a pool root", parent)
	}
	snap := c.EffectiveSnapshotParent()
	if err := ValidateZFSDatasetName("storage.snapshotParentDataset", snap); err != nil {
		return err
	}
	if snap == parent || strings.HasPrefix(snap, parent+"/") || strings.HasPrefix(parent, snap+"/") {
		return fmt.Errorf("storage.snapshotParentDataset %q must not equal or nest with parentDataset %q", snap, parent)
	}
	return nil
}

func validateAddonValues(a AddonsConfig) error {
	for _, c := range []struct {
		field, expr string
		every       bool
	}{
		{"backups.dailySchedule", a.Backups.DailySchedule, true},
		{"backups.weeklySchedule", a.Backups.WeeklySchedule, true},
		{"descheduler.schedule", a.Descheduler.Schedule, false},
	} {
		if err := ValidateCron(c.field, c.expr, c.every); err != nil {
			return err
		}
	}
	for _, d := range [][2]string{
		{"backups.dailyTTL", a.Backups.DailyTTL},
		{"backups.weeklyTTL", a.Backups.WeeklyTTL},
		{"kured.period", a.Kured.Period},
	} {
		if err := validatePositiveDuration(d[0], d[1]); err != nil {
			return err
		}
	}
	for _, t := range [][2]string{{"kured.startTime", a.Kured.StartTime}, {"kured.endTime", a.Kured.EndTime}} {
		if v := strings.TrimSpace(t[1]); v != "" && !clockRe.MatchString(v) {
			return fmt.Errorf("invalid %s %q: want HH:MM (24h)", t[0], v)
		}
	}
	if tz := strings.TrimSpace(a.Kured.TimeZone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("invalid kured.timeZone %q: not an IANA time zone", tz)
		}
	}
	if p := a.Spegel.HostPort; p < 0 || p > 65535 {
		return fmt.Errorf("invalid spegel.hostPort %d: must be 1-65535 (0 = default)", p)
	}
	if p := a.Spegel.NodePort; p != 0 && (p < 30000 || p > 32767) {
		return fmt.Errorf("invalid spegel.nodePort %d: must be in the NodePort range 30000-32767 (0 = default)", p)
	}
	if a.Descheduler.LowNodePodThreshold > 100 || a.Descheduler.TargetPodThreshold > 100 {
		return errors.New("descheduler pod thresholds are percentages (0-100)")
	}
	return nil
}
