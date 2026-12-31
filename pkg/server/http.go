package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
	"github.com/jeefy/booty/pkg/zfs/service"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/catalog"
	"github.com/jeefy/booty/pkg/cluster"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/monitor"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/power"
	"github.com/jeefy/booty/pkg/tftp"
	"github.com/spf13/viper"
)

type errorResponse struct {
	Error string `json:"error"`
}

// writeJSON encodes v and writes it with writeJSONBody.
func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		slog.Error("Encoding JSON response failed", "error", err)
		status = http.StatusInternalServerError
		data = []byte(`{"error":"internal error encoding response"}`)
	}
	writeJSONBody(w, nil, status, data)
}

// writeJSONBody is the one JSON response writer: it sets Content-Type and
// Content-Length, writes status and, unless r is a HEAD request, body
// (already encoded JSON). Extra headers (Cache-Control, warnings) are set
// on w before the call.
func writeJSONBody(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r != nil && r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(body); err != nil {
		slog.Debug("Writing response failed", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(body)); err != nil {
		slog.Debug("Writing response failed", "error", err)
	}
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	return host
}

// Options selects where the Web UI is served from (the embedded build when
// it contains index.html, otherwise WebDir on disk) and which embedded iPXE
// binaries /boot/ exposes.
type Options struct {
	// Context is the app lifetime: it bounds background work a handler
	// starts that outlives its request (the Flatcar check after a pin
	// change) and the loop that keeps the renovate/booty-notify-token Secret
	// current (reconcileNotifyToken). nil means context.Background() for the
	// Flatcar check and starts no Secret loop.
	Context   context.Context
	WebFS     fs.FS
	WebDir    string
	BootFiles fs.FS
	// Minter provides kubeadm join tokens for --kubeadmJoin=auto; nil means
	// build one from the in-cluster environment on first use.
	Minter *kubeadm.Minter
	// Cluster holds the cluster settings, CA and tokens for GET /cluster;
	// nil means the flags are described without any CA.
	Cluster *cluster.Manager
	// Autopilot answers GET /autopilot; nil reads as mode off.
	Autopilot *autopilot.Autopilot
	// Power answers GET /power and the power actions; nil serves the
	// recorded states read-only and refuses actions.
	Power *power.Tracker
	// Platform manages the off/solo/fleet mode state machine and fleet
	// enrollment tokens; nil reads as platform mode off.
	Platform *platform.Manager
	// Catalog manages curated presets, Artifact Hub search, custom Helm repos,
	// and GitOps-backed installed apps.
	Catalog *catalog.Manager
	// Alerts manages alert receivers, rule packs, AlertmanagerConfig sync, and
	// the unified notification bus.
	Alerts *alerts.Manager
	// Monitor runs the lightweight built-in cluster health evaluator and 60m
	// Argo CD application health ring buffer in lite monitoring mode.
	Monitor *monitor.Monitor
	// Auth authenticates API requests; nil is --auth=none.
	Auth *auth.Authenticator
	// NotifyToken is the bearer token /alerts/notify requires and
	// /monitor/apps/<app>/history accepts (the pr-gate and deploy-watchdog
	// jobs read it from the renovate/booty-notify-token Secret). "" refuses
	// every notify. With a Context and a Platform that is not off, NewHandler
	// also keeps a non-empty token in the Secret (reconcileNotifyToken).
	NotifyToken string
}

func uiFileSystem(o Options) http.FileSystem {
	if o.WebFS != nil {
		if f, err := o.WebFS.Open("index.html"); err == nil {
			config.CloseQuietly(f, "embedded index.html")
			slog.Info("Serving embedded Web UI")
			return http.FS(o.WebFS)
		}
	}
	slog.Info("Serving Web UI from disk", "dir", o.WebDir)
	return http.Dir(o.WebDir)
}

// Server holds the per-handler dependencies that used to be package
// globals. NewHandler returns one as its http.Handler.
type Server struct {
	// ctx is Options.Context, for work that outlives a request.
	ctx context.Context
	// bootstrapRunning single-flights POST /platform/bootstrap.
	bootstrapRunning atomic.Bool
	// pruneWaiting single-flights the background PruneAfterAppDeletion.
	pruneWaiting atomic.Bool
	// pruneWait overrides how that waiter waits and prunes (tests only).
	pruneWait func(context.Context, platform.BootstrapConfig) error
	// amDo overrides the Alertmanager transport (tests only).
	amDo amDoer
	// promDo overrides the Prometheus transport (tests only).
	promDo          promDoer
	pilot           *autopilot.Autopilot
	powerTracker    *power.Tracker
	clusterManager  *cluster.Manager
	platformManager *platform.Manager
	catalogManager  *catalog.Manager
	alertsManager   *alerts.Manager
	monitorService  *monitor.Monitor
	joinMinter      *kubeadm.Minter
	// zfsSvc overrides the ZFS service (tests only).
	zfsSvc *service.Service
	// fleetOverride replaces the flightctl client (tests only).
	fleetOverride *fleet.Client
	// consoleIdle/consoleMax override the console timeouts (tests).
	consoleIdle, consoleMax time.Duration
	fleetCache              fleetClientCache
	// imageChecks runs Trivy/Cosign checks for fleet rollouts (lazy).
	imageChecks     *imagecheck.Service
	imageChecksOnce sync.Once
	// imageCheckPolicy overrides the platform's policy (tests only).
	imageCheckPolicyOverride *imagecheck.Policy
	bundles                  bundleStore
	auth                     *auth.Authenticator
	notifyToken              string
	nowFunc                  func() time.Time
	handler                  http.Handler
	// consoles and streams cap concurrent console WebSockets and SSE
	// streams so a reconnect loop cannot exhaust file descriptors.
	consoles, streams slots
}

// Caps on long-lived connections (per Booty process).
const (
	maxConsoleSessions = 16
	maxStreams         = 64
)

// slots is a non-blocking counting semaphore.
type slots struct{ n atomic.Int32 }

func (l *slots) acquire(limit int32) bool {
	if l.n.Add(1) > limit {
		l.n.Add(-1)
		return false
	}
	return true
}

func (l *slots) release() { l.n.Add(-1) }

// withSlot runs fn holding one of limit slots, or answers 429.
func withSlot(w http.ResponseWriter, l *slots, limit int32, what string, fn func()) {
	if !l.acquire(limit) {
		w.Header().Set("Retry-After", "10")
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("too many concurrent %s (max %d)", what, limit))
		return
	}
	defer l.release()
	fn()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// serverCreated observes every Server NewHandler builds; it is a test
// seam (tests reach the live server's dependencies through it).
var serverCreated = func(*Server) {}

func NewHandler(o Options) http.Handler {
	s := &Server{ctx: o.Context, nowFunc: time.Now}
	if s.ctx == nil {
		s.ctx = context.Background()
	}
	serverCreated(s)
	s.setJoinMinter(o.Minter)
	s.setClusterManager(o.Cluster)
	s.setPlatformManager(o.Platform)
	s.catalogManager = o.Catalog
	s.alertsManager = o.Alerts
	s.monitorService = o.Monitor
	s.setAutopilot(o.Autopilot)
	s.setPowerTracker(o.Power)
	s.auth = o.Auth
	s.notifyToken = o.NotifyToken
	// The notify token Secret is platform state: with the platform off (or no
	// platform manager) Booty must not write that Secret to the cluster (S2).
	if o.Context != nil && s.notifyToken != "" && o.Platform != nil && o.Platform.Mode() != platform.ModeOff {
		go s.reconcileNotifyToken(5 * time.Minute)
	}
	if s.auth == nil {
		s.auth, _ = auth.New(auth.Config{Mode: auth.ModeNone}, nil)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/login", s.auth.HandleLogin)
	mux.HandleFunc("/auth/callback", s.auth.HandleCallback)
	mux.HandleFunc("/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/auth/me", s.handleAuthMe)
	mux.HandleFunc("/auth/config", s.handleAuthConfig)
	mux.HandleFunc("/auth/settings", s.handleAuthSettings)
	mux.HandleFunc("/auth/audit", s.handleAuthAudit)
	mux.HandleFunc("/", handleRoot)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/ignition.json", s.handleIgnitionRequest)
	mux.HandleFunc("/ignition/user.json", s.handleIgnitionUserRequest)
	mux.HandleFunc("/ignition/builtin.json", s.handleIgnitionBuiltinRequest)
	mux.HandleFunc("/update-check", s.handleUpdateCheckRequest)
	mux.HandleFunc("/booty.ipxe", s.handleIPXERequest)
	mux.HandleFunc("/version.txt", handleVersionRequest)
	mux.HandleFunc("/version.json", handleVersionRequest)
	mux.HandleFunc("/hosts", handleHostsRequest)
	mux.HandleFunc("/booted", s.handleBootedRequest)
	mux.HandleFunc("/health", s.handleHealthRequest)
	mux.HandleFunc("/register", handleRegistrationRequest)
	mux.HandleFunc("/unregister", handleUnregistrationRequest)
	mux.HandleFunc("/booty.json", handleDataRequest)
	mux.HandleFunc("/info", s.handleInfoRequest)
	mux.HandleFunc("/flatcar/pin", s.handleFlatcarPinRequest)
	mux.HandleFunc("/config", handleConfigRequest)
	mux.HandleFunc("/config/template", handleConfigTemplateRequest)
	mux.HandleFunc("/config/template/validate", handleConfigTemplateValidateRequest)
	mux.HandleFunc("/cluster", s.handleClusterRequest)
	mux.HandleFunc("/cluster/ready", handleClusterReadyRequest)
	mux.HandleFunc("/cluster/kubeconfig", s.handleClusterKubeconfigRequest)
	mux.HandleFunc("/cluster/taint-control-plane", s.handleClusterTaintControlPlaneRequest)
	mux.HandleFunc("/platform/status", s.handlePlatformStatusRequest)
	mux.HandleFunc("/platform/promote", s.handlePlatformPromoteRequest)
	mux.HandleFunc("/platform/mode", s.handlePlatformModeRequest)
	mux.HandleFunc("/platform/bootstrap", s.handlePlatformBootstrapRequest)
	mux.HandleFunc("/platform/config", s.handlePlatformConfigRequest)
	mux.HandleFunc("/apps", s.handleAppsRequest)
	mux.HandleFunc("/apps/", s.handleAppsSubrouteRequest)
	mux.HandleFunc("/alerts/", s.handleAlertsRequest)
	mux.HandleFunc("/monitor/", s.handleMonitorRequest)
	mux.HandleFunc("/fleet/token", s.handleFleetTokenRequest)
	mux.HandleFunc("/fleet/enroll", s.handleFleetEnrollRequest)
	mux.HandleFunc("/fleet/k0s", s.handleFleetK0sRequest)
	mux.HandleFunc("/fleet/join.sh", s.handleFleetJoinScriptRequest)
	mux.HandleFunc("/autopilot", s.handleAutopilotRequest)
	mux.HandleFunc("/autopilot/", s.handleAutopilotRequest)
	mux.HandleFunc("/power", s.handlePowerRequest)
	mux.HandleFunc("/power/", s.handlePowerRequest)
	mux.HandleFunc("/storage", handleStorageRequest)
	mux.HandleFunc("/api/fleet/status", s.handleFleetStatus)
	mux.HandleFunc("/api/fleet/", s.handleFleetAPI)
	mux.HandleFunc("/fleet/bundle/", s.handleFleetBundleDownload)
	mux.HandleFunc("/api/zfs", s.handleZFS)
	mux.HandleFunc("/api/zfs/", s.handleZFS)
	mux.Handle("/data/", http.StripPrefix("/data/", newDataHandler(viper.GetString(config.DataDir))))
	mux.Handle("/ui/", http.StripPrefix("/ui/", http.FileServer(uiFileSystem(o))))

	// /boot/ and /bluefin/ are routed before the mux: UEFI HTTP Boot
	// firmware and shim never follow redirects, and http.ServeMux answers
	// unclean paths such as /boot/sb//ipxe.efi with a 301. Both handlers
	// clean the path themselves.
	boot := bootHandler{files: o.BootFiles, secureBootDir: config.SecureBootPath()}
	s.handler = logRequest(s.auth.Middleware(s.routeRole, auditTarget, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, bootPathPrefix) {
			boot.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, bluefinPathPrefix) {
			s.handleBluefinRequest(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})))
	return s
}

// Start binds the listener synchronously and serves in the background so
// callers know the port is open when Start returns. Serve failures other
// than a clean shutdown are reported on errCh.
func Start(o Options, errCh chan<- error) (*http.Server, error) {
	addr := fmt.Sprintf(":%d", viper.GetInt(config.HttpPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("http listen on %s: %w", addr, err)
	}

	s := &http.Server{
		Addr:              addr,
		Handler:           NewHandler(o),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       900 * time.Second,
		WriteTimeout:      900 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		if err := s.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("http server: %w", err)
		}
	}()
	slog.Info("HTTP server started", "addr", addr)
	return s, nil
}

func logRequest(handler http.Handler) http.Handler {
	quiet := []string{"/healthz", "/ui/", "/data/", "/boot/", "/update-check"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		level := slog.LevelInfo
		for _, prefix := range quiet {
			if strings.HasPrefix(r.URL.Path, prefix) {
				level = slog.LevelDebug
				break
			}
		}
		slog.Log(r.Context(), level, "HTTP request", "remote", r.RemoteAddr, "method", r.Method, "path", r.URL.Path)
		handler.ServeHTTP(w, r)
	})
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// dataHandler serves DataDir read-only over /data/: no directory listings,
// and every path config.DeniedDataPath denies (hardware map, pin, temp
// files, and the registry/, cluster/, platform/, auth/, bin/, libexec/ and
// local-path/ trees, in any letter case and through symlinks) is hidden.
type dataHandler struct {
	root  *os.Root
	files http.Handler
}

func newDataHandler(dir string) http.Handler {
	root, err := os.OpenRoot(dir)
	if err != nil {
		slog.Error("Cannot open data directory; /data/ disabled", "dir", dir, "error", err)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusNotFound, "not found")
		})
	}
	return &dataHandler{root: root, files: http.FileServerFS(root.FS())}
}

// deniedDataPath is config.DeniedDataPath in the data dir as it is now, for
// callers that open no root of their own: the template editor and the
// ignitionFile check of /register.
func deniedDataPath(p string) bool {
	root, err := os.OpenRoot(viper.GetString(config.DataDir))
	if err != nil {
		// Only the name can be checked here. A template read checks
		// again with the root it opens.
		return config.DeniedDataPath(nil, p)
	}
	defer config.CloseQuietly(root, "data root")
	return config.DeniedDataPath(root, p)
}

func (h *dataHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if config.DeniedDataPath(h.root, rel) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	info, err := h.root.Stat(rel)
	if err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	h.files.ServeHTTP(w, r)
}

// bootHandler serves the boot loaders firmware and iPXE fetch over HTTP:
// the embedded iPXE binaries at /boot/<name>, the Secure Boot bundle
// (data/secureboot/current/) at /boot/sb/<name> and /boot/secureboot/<path>,
// and the Flatcar CA at /boot/secureboot/flatcar-ca.{der,pem}. It is raw on
// purpose: repeated slashes are collapsed without a redirect, HEAD is
// answered with the same headers as GET, Content-Length is always set,
// .efi files are application/efi (UEFI firmware needs that or the suffix)
// and nothing is listed.
type bootHandler struct {
	files         fs.FS
	secureBootDir string
}

const (
	bootPathPrefix       = "/boot/"
	bootSBPrefix         = "sb/"
	bootSecureBootPrefix = "secureboot/"
	efiContentType       = "application/efi"
)

type bootFile struct {
	io.ReadCloser
	size int64
}

func (h bootHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	clean := path.Clean(r.URL.Path)
	if !strings.HasPrefix(clean, bootPathPrefix) || strings.HasSuffix(r.URL.Path, "/") || slices.Contains(strings.Split(r.URL.Path, "/"), "..") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	rel := strings.TrimPrefix(clean, bootPathPrefix)
	f, ok := h.open(rel)
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	defer config.CloseQuietly(f, rel)

	contentType := "application/octet-stream"
	if strings.EqualFold(path.Ext(rel), ".efi") {
		contentType = efiContentType
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(f.size, 10))
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, f); err != nil {
		slog.Debug("Writing boot file failed", "name", rel, "error", err)
	}
}

// open resolves a cleaned path below /boot/ to a file. Embedded names are
// exact matches; everything under sb/ and secureboot/ is looked up inside
// data/secureboot/ through os.Root so no request can leave that tree.
func (h bootHandler) open(rel string) (*bootFile, bool) {
	switch {
	case rel == bootSBPrefix+"autoexec.ipxe":
		script := tftp.SecureBootAutoexec(config.ServerHostPort())
		return &bootFile{ReadCloser: io.NopCloser(strings.NewReader(script)), size: int64(len(script))}, true
	case strings.HasPrefix(rel, bootSBPrefix):
		return h.openSecureBoot(path.Join(config.SecureBootCurrentLink, strings.TrimPrefix(rel, bootSBPrefix)))
	case strings.HasPrefix(rel, bootSecureBootPrefix):
		sub := strings.TrimPrefix(rel, bootSecureBootPrefix)
		if f, ok := h.openSecureBoot(path.Join(config.SecureBootCurrentLink, sub)); ok {
			return f, true
		}
		if sub == config.SecureBootFlatcarCADER || sub == config.SecureBootFlatcarCAPEM {
			return h.openSecureBoot(sub)
		}
		return nil, false
	case h.files != nil && config.IsBootFile(rel):
		data, err := fs.ReadFile(h.files, rel)
		if err != nil {
			slog.Error("Embedded boot file unreadable", "name", rel, "error", err)
			return nil, false
		}
		return &bootFile{ReadCloser: io.NopCloser(bytes.NewReader(data)), size: int64(len(data))}, true
	}
	return nil, false
}

func (h bootHandler) openSecureBoot(rel string) (*bootFile, bool) {
	if h.secureBootDir == "" {
		return nil, false
	}
	if _, err := config.CleanRelPath(rel); err != nil {
		return nil, false
	}
	root, err := os.OpenRoot(h.secureBootDir)
	if err != nil {
		return nil, false
	}
	defer config.CloseQuietly(root, h.secureBootDir)
	f, err := root.Open(rel)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		config.CloseQuietly(f, rel)
		return nil, false
	}
	return &bootFile{ReadCloser: f, size: info.Size()}, true
}

func hostFromQuery(r *http.Request) (string, error) {
	raw := r.URL.Query().Get("mac")
	if raw == "" {
		return "", nil
	}
	return hardware.NormalizeMAC(raw)
}
