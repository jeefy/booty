package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
	"rsc.io/qr"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/fleet"
)

// /api/fleet/... proxies Flight Control with Booty's service identity.
// Roles come from routeRole (GET = viewer, everything else = operator);
// the audit log records the logged-in user and the target set here.

// fleetAPI returns the flightctl client (cached per configuration).
func (s *Server) fleetAPI(ctx context.Context) (*fleet.Client, error) {
	if s.fleetOverride != nil {
		return s.fleetOverride, nil
	}
	if s.platformManager == nil {
		return nil, errors.New("the platform is not configured")
	}
	st := s.platformManager.State()
	if !st.Addons.Fleet.Enabled {
		return nil, errors.New("the fleet addon is disabled (bootyctl platform fleet --enable)")
	}
	return s.fleetClient(ctx, st)
}

func fleetError(w http.ResponseWriter, err error) {
	var ae *fleet.APIError
	switch {
	case errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500:
		writeError(w, ae.Status, "flightctl: "+ae.Message)
	case errors.As(err, &ae):
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeError(w, http.StatusServiceUnavailable, err.Error())
	}
}

func (s *Server) handleFleetAPI(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/fleet"), "/")
	parts := strings.Split(rest, "/")
	if rest == "status" {
		s.handleFleetStatus(w, r)
		return
	}
	if rest == "telemetryconfig" && r.Method == http.MethodGet {
		s.handleTelemetryConfig(w, r)
		return
	}
	if rest == "imagechecks" {
		s.handleImageChecks(w, r)
		return
	}
	if len(parts) == 3 && parts[0] == "devices" && parts[2] == "health" && r.Method == http.MethodGet {
		s.handleDeviceHealth(w, r, parts[1])
		return
	}
	if len(parts) == 3 && parts[0] == "devices" && parts[2] == "console" {
		s.handleFleetConsole(w, r, parts[1])
		return
	}
	h := fleetRouteFor(r.Method, parts)
	if h == nil {
		writeError(w, http.StatusNotFound, "unknown fleet endpoint")
		return
	}
	auth.SetAuditTarget(r, "fleet/"+rest)
	c, err := s.fleetAPI(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	h(s, c, w, r)
}

type fleetHandler func(*Server, *fleet.Client, http.ResponseWriter, *http.Request)

func fleetRouteFor(method string, parts []string) fleetHandler {
	get, post, put := method == http.MethodGet, method == http.MethodPost, method == http.MethodPut
	n := len(parts)
	switch {
	case n == 1 && parts[0] == "enrollmentrequests" && get:
		return fleetListERs
	case n == 2 && parts[0] == "enrollmentrequests" && get:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			e, err := c.GetEnrollmentRequest(r.Context(), parts[1])
			fleetReply(w, e, err)
		}
	case n == 3 && parts[0] == "enrollmentrequests" && post && (parts[2] == "approve" || parts[2] == "deny"):
		approve := parts[2] == "approve"
		return func(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetDecide(s, c, w, r, parts[1], approve)
		}
	case n == 1 && parts[0] == "enrollment-bundles" && post:
		return fleetCreateBundle
	case n == 1 && parts[0] == "devices" && get:
		return fleetListDevices
	case n == 2 && parts[0] == "devices" && get:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			d, err := c.GetDevice(r.Context(), parts[1])
			fleetReply(w, d, err)
		}
	case n == 3 && parts[0] == "devices" && parts[2] == "labels" && put:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetSetLabels(c, w, r, parts[1])
		}
	case n == 3 && parts[0] == "devices" && fleetDeviceRoute(method, parts[1], parts[2]) != nil:
		return fleetDeviceRoute(method, parts[1], parts[2])
	case n >= 1 && (parts[0] == "fleets" || parts[0] == "gitsources"):
		return fleetsRoute(method, parts)
	case n == 1 && parts[0] == "events" && get:
		return fleetListEvents
	case n == 1 && parts[0] == "stream" && get:
		return fleetStream
	}
	return nil
}

// decodeOptional decodes a JSON body that may be empty.
func decodeOptional(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.ContentLength == 0 {
		return nil
	}
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func fleetReply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func fleetListERs(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	switch strings.ToLower(state) {
	case "", "pending", "approved", "denied":
	default:
		writeError(w, http.StatusBadRequest, "state must be pending, approved or denied")
		return
	}
	items, err := c.ListEnrollmentRequests(r.Context(), state)
	fleetReply(w, map[string]any{"items": fleetERViews(items)}, err)
}

// fleetERView adds the derived state to an enrollment request.
type fleetERView struct {
	fleet.EnrollmentRequest
	State string `json:"state"`
}

func fleetERViews(items []fleet.EnrollmentRequest) []fleetERView {
	out := make([]fleetERView, 0, len(items))
	for _, e := range items {
		out = append(out, fleetERView{e, e.State()})
	}
	return out
}

// FleetLabelKeys are the labels the approval form offers.
var FleetLabelKeys = []string{"fleet", "variant", "gpu", "ring", "site"}

var (
	labelNameRe  = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	labelValueRe = regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`)
	dnsPrefixRe  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// validLabels checks Kubernetes label syntax (flightctl uses the same).
func validLabels(l map[string]string) error {
	if len(l) > 64 {
		return errors.New("too many labels")
	}
	for k, v := range l {
		name := k
		if pre, n, ok := strings.Cut(k, "/"); ok {
			if len(pre) > 253 || !dnsPrefixRe.MatchString(pre) {
				return fmt.Errorf("invalid label prefix in %q", k)
			}
			name = n
		}
		if !labelNameRe.MatchString(name) {
			return fmt.Errorf("invalid label key %q", k)
		}
		if !labelValueRe.MatchString(v) {
			return fmt.Errorf("invalid value %q for label %q", v, k)
		}
	}
	return nil
}

type fleetDecision struct {
	// Labels for the device (merged with the agent's own unless Replace).
	Labels map[string]string `json:"labels,omitempty"`
	// Fleet adds the fleet's selector labels (and fleet=<name>).
	Fleet   string `json:"fleet,omitempty"`
	Replace bool   `json:"replaceLabels,omitempty"`
}

func fleetDecide(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request, name string, approve bool) {
	var d fleetDecision
	if err := decodeOptional(w, r, &d); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	ctx := r.Context()
	e, err := c.GetEnrollmentRequest(ctx, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	if st := e.State(); st != "Pending" {
		writeError(w, http.StatusConflict, fmt.Sprintf("enrollment request %s is already %s", name, strings.ToLower(st)))
		return
	}
	if !approve {
		// Flight Control ignores an approval with approved: false (F15).
		e, err := c.DenyEnrollmentRequest(ctx, name, "denied by "+auth.Actor(r)+" via Booty", s.now())
		if err != nil {
			fleetError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, fleetERView{*e, e.State()})
		return
	}
	labels := map[string]string{}
	for k, v := range d.Labels {
		if v != "" {
			labels[k] = v
		}
	}
	if d.Fleet != "" {
		f, err := c.GetFleet(ctx, d.Fleet)
		if err != nil {
			fleetError(w, err)
			return
		}
		if f.Spec.Selector != nil {
			for k, v := range f.Spec.Selector.MatchLabels {
				if cur, ok := labels[k]; ok && cur != v {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("label %s=%s conflicts with fleet %s's selector (%s=%s)", k, cur, d.Fleet, k, v))
					return
				}
				labels[k] = v
			}
		}
		if _, ok := labels["fleet"]; !ok {
			labels["fleet"] = d.Fleet
		}
	}
	if err := validLabels(labels); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := c.ApproveEnrollmentRequest(ctx, name, fleet.Approval{Approved: true, Labels: labels, ReplaceLabels: d.Replace})
	fleetReply(w, st, err)
}

func fleetSetLabels(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	var body struct {
		Labels map[string]string `json:"labels"`
	}
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if err := validLabels(body.Labels); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	d, err := c.SetDeviceLabels(r.Context(), name, body.Labels)
	fleetReply(w, d, err)
}

func fleetListDevices(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dq := fleet.DeviceQuery{LabelSelector: q.Get("labelSelector")}
	var fs []string
	for param, field := range map[string]string{"status": "status.summary.status", "updated": "status.updated.status"} {
		v := q.Get(param)
		if v == "" {
			continue
		}
		if strings.ContainsAny(v, ",=!<> ") {
			writeError(w, http.StatusBadRequest, "invalid "+param)
			return
		}
		fs = append(fs, field+"="+v)
	}
	sort.Strings(fs)
	dq.FieldSelector = strings.Join(fs, ",")
	if f := q.Get("fleet"); f != "" {
		if err := fleet.ValidName(f); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		dq.FieldSelector = strings.Trim(dq.FieldSelector+",metadata.owner=Fleet/"+f, ",")
	}
	items, err := c.ListDevices(r.Context(), dq)
	fleetReply(w, map[string]any{"items": items}, err)
}

func fleetListEvents(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	eq := fleet.EventQuery{Reason: q.Get("reason"), Kind: q.Get("kind"), Name: q.Get("name")}
	if d := q.Get("device"); d != "" {
		eq.Kind, eq.Name = "Device", d
	}
	if f := q.Get("fleet"); f != "" {
		eq.Kind, eq.Name = "Fleet", f
	}
	if v := q.Get("since"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			eq.Since = s.now().Add(-d)
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			eq.Since = t
		} else {
			writeError(w, http.StatusBadRequest, "since must be a duration (1h) or RFC 3339 time")
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		eq.Limit = n
	}
	items, err := c.ListEvents(r.Context(), eq)
	if errors.Is(err, fleet.ErrInvalidQuery) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	fleetReply(w, map[string]any{"items": items}, err)
}

func (s *Server) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// --- enrollment bundles -------------------------------------------------

// fleetBundleTTL is how long the one-time bundle download stays valid.
const fleetBundleTTL = 15 * time.Minute

type bundleStore struct {
	mu sync.Mutex
	m  map[string]bundleEntry
}

type bundleEntry struct {
	yaml string
	exp  time.Time
}

func (b *bundleStore) put(yaml string, now time.Time) (string, error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return "", err
	}
	id := hex.EncodeToString(tok)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]bundleEntry{}
	}
	for k, e := range b.m {
		if now.After(e.exp) {
			delete(b.m, k)
		}
	}
	b.m[id] = bundleEntry{yaml, now.Add(fleetBundleTTL)}
	return id, nil
}

// take returns and forgets a bundle.
func (b *bundleStore) take(id string, now time.Time) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.m[id]
	delete(b.m, id)
	if !ok || now.After(e.exp) {
		return "", false
	}
	return e.yaml, true
}

type fleetBundleRequest struct {
	// TTL of the enrollment certificate ("24h", "7d"; default 7d).
	TTL    string            `json:"ttl,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

type fleetBundleResponse struct {
	fleet.Bundle
	Ignition     string `json:"ignition"`
	ShellCommand string `json:"shellCommand"`
	// InstallCommand fetches the bundle once from Booty (QR content).
	InstallCommand string    `json:"installCommand"`
	InstallExpires time.Time `json:"installExpiresAt"`
	// QRPNG is a base64 PNG of InstallCommand.
	QRPNG string `json:"qrPNG"`
}

func parseTTL(v string) (time.Duration, error) {
	if v == "" {
		return 0, nil
	}
	if d, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, fmt.Errorf("invalid ttl %q", v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid ttl %q", v)
	}
	return d, nil
}

func fleetCreateBundle(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	var req fleetBundleRequest
	if err := decodeOptional(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	ttl, err := parseTTL(req.TTL)
	if err == nil && ttl != 0 && (ttl < fleet.MinEnrollmentTTL || ttl > fleet.MaxEnrollmentTTL) {
		err = fmt.Errorf("ttl must be between 1h and 365d")
	}
	if err == nil {
		err = validLabels(req.Labels)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	b, err := c.CreateEnrollmentBundle(ctx, fleet.BundleOptions{TTL: ttl, Labels: req.Labels})
	if err != nil {
		fleetError(w, err)
		return
	}
	ign, err := b.IgnitionSnippet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	id, err := s.bundles.put(b.ConfigYAML, s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	install := fmt.Sprintf("curl -fsSL %s/fleet/bundle/%s | sudo sh", bundleBaseURL(r), id)
	out := fleetBundleResponse{Bundle: *b, Ignition: ign, ShellCommand: b.ShellCommand(),
		InstallCommand: install, InstallExpires: s.now().Add(fleetBundleTTL)}
	if code, err := qr.Encode(install, qr.M); err == nil {
		out.QRPNG = base64.StdEncoding.EncodeToString(code.PNG())
	}
	writeJSON(w, http.StatusCreated, out)
}

// handleFleetBundleDownload serves GET /fleet/bundle/<id> once: a shell
// script that installs the agent config and starts flightctl-agent. The
// id is 128 random bits and expires after fleetBundleTTL.
func (s *Server) handleFleetBundleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/fleet/bundle/")
	y, ok := s.bundles.take(id, s.now())
	if !ok {
		writeError(w, http.StatusNotFound, "unknown or expired enrollment bundle")
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintf(w, `#!/bin/sh
# Flight Control enrollment bundle from Booty (single use).
set -eu
if ! command -v flightctl-agent >/dev/null 2>&1 && [ ! -x /usr/bin/flightctl-agent ]; then
  echo "flightctl-agent is not installed; see Booty's docs/fleet.md" >&2
  exit 1
fi
install -d -m 0755 /etc/flightctl
umask 077
cat > /etc/flightctl/config.yaml <<'BOOTY_FLIGHTCTL_EOF'
%sBOOTY_FLIGHTCTL_EOF
chmod 0600 /etc/flightctl/config.yaml
systemctl enable --now flightctl-agent
systemctl restart flightctl-agent
echo "flightctl-agent enrolling; approve it in Booty (Fleet > Enrollment)."
`, y)
}

// --- SSE ----------------------------------------------------------------

// fleetStreamInterval is how often the SSE stream polls flightctl.
var fleetStreamInterval = 5 * time.Second

// fleetDeviceState is the per-device summary the stream sends.
type fleetDeviceState struct {
	Name     string            `json:"name"`
	Labels   map[string]string `json:"labels,omitempty"`
	Summary  string            `json:"summary"`
	Updated  string            `json:"updated"`
	Apps     string            `json:"applications"`
	LastSeen *time.Time        `json:"lastSeen,omitempty"`
	Owner    string            `json:"owner,omitempty"`
}

func deviceStates(ds []fleet.Device) []fleetDeviceState {
	out := make([]fleetDeviceState, 0, len(ds))
	for _, d := range ds {
		st := fleetDeviceState{Name: d.Metadata.Name, Labels: d.Metadata.Labels, Owner: d.Metadata.Owner}
		if d.Status != nil {
			st.Summary, st.Updated, st.Apps, st.LastSeen = d.Status.Summary.Status, d.Status.Updated.Status, d.Status.ApplicationsSummary.Status, d.Status.LastSeen
		}
		out = append(out, st)
	}
	return out
}

// fleetStream sends "enrollments" (pending requests) and "devices"
// (device summaries) whenever they change, "error" when flightctl is
// unreachable, and "ready" after the first round.
func fleetStream(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	withSlot(w, &s.streams, maxStreams, "live-update streams", func() { runFleetStream(c, w, r) })
}

func runFleetStream(c *fleet.Client, w http.ResponseWriter, r *http.Request) {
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
	send := func(event string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	var lastERs []fleetERView
	var lastDevs []fleetDeviceState
	first := true
	t := time.NewTicker(fleetStreamInterval)
	defer t.Stop()
	for {
		ers, err := c.ListEnrollmentRequests(r.Context(), "Pending")
		var devs []fleet.Device
		if err == nil {
			devs, err = c.ListDevices(r.Context(), fleet.DeviceQuery{})
		}
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			if !send("error", map[string]string{"error": err.Error()}) {
				return
			}
		} else {
			ev, ds := fleetERViews(ers), deviceStates(devs)
			if first || !reflect.DeepEqual(ev, lastERs) {
				if !send("enrollments", map[string]any{"items": ev}) {
					return
				}
				lastERs = ev
			}
			if first || !reflect.DeepEqual(ds, lastDevs) {
				if !send("devices", map[string]any{"items": ds}) {
					return
				}
				lastDevs = ds
			}
			if first && !send("ready", map[string]any{}) {
				return
			}
			first = false
		}
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
		}
	}
}

// bundleBaseURL is the base of the one-shot `curl | sudo sh` install URL.
// The script carries the enrollment private key and runs as root, so the
// public (TLS-terminated) URL is preferred when --authPublicURL is set;
// otherwise it falls back to Booty's plain-HTTP address.
func bundleBaseURL(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(viper.GetString(config.AuthPublicURL)), "/"); strings.HasPrefix(pub, "https://") {
		return pub
	}
	return bootyBaseURL(r)
}
