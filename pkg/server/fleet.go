package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/platform"
)

type fleetStatus struct {
	Enabled  bool   `json:"enabled"`
	APIURL   string `json:"apiURL,omitempty"`
	AgentURL string `json:"agentURL,omitempty"`
	Issuer   string `json:"issuer,omitempty"`
	// Domain is the fleet base domain (telemetry.<Domain> for OTLP).
	Domain      string `json:"domain,omitempty"`
	Telemetry   bool   `json:"telemetry,omitempty"`
	ImageChecks bool   `json:"imageChecks,omitempty"`
	Version     string `json:"version,omitempty"`
	Devices     *int   `json:"devices,omitempty"`
	Error       string `json:"error,omitempty"`
}

// handleFleetStatus reports whether Flight Control is configured and, when
// it is, whether Booty can reach it with its service identity.
func (s *Server) handleFleetStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.platformManager == nil {
		writeJSON(w, http.StatusOK, fleetStatus{})
		return
	}
	st := s.platformManager.State()
	out := fleetStatus{Enabled: st.Addons.Fleet.Enabled}
	if !out.Enabled {
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.APIURL, out.AgentURL, out.Issuer = st.FleetAPIURL(), st.FleetAgentURL(), st.FleetIssuer()
	out.Domain, out.Telemetry, out.ImageChecks = st.FleetDomain(), st.Addons.Fleet.Telemetry, st.Addons.Fleet.ImageChecks.Enabled
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	c, err := s.fleetClient(ctx, st)
	if err == nil {
		out.Version, err = c.Version(ctx)
	}
	if err == nil {
		var n int
		if n, err = c.DeviceCount(ctx); err == nil {
			out.Devices = &n
		}
	}
	if err != nil {
		out.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) fleetClient(ctx context.Context, st platform.State) (*fleet.Client, error) {
	k, err := s.k8sClient()
	if err != nil {
		return nil, err
	}
	cred, err := k.GetSecret(ctx, platform.FleetNamespace, platform.FleetClientSecretName)
	if err != nil {
		return nil, err
	}
	ca, err := k.GetSecret(ctx, platform.FleetNamespace, "flightctl-ca-bundle")
	if err != nil {
		return nil, err
	}
	caPEM := ca.Data["ca-bundle.crt"]
	if len(caPEM) == 0 {
		caPEM = ca.Data["ca.crt"]
	}
	cfg := fleet.Config{
		APIURL: st.FleetAPIURL(), CAPEM: caPEM, Issuer: st.FleetIssuer(),
		IssuerCAPEM: []byte(st.Addons.Fleet.IssuerCA),
		ClientID:    string(cred.Data["clientID"]), ClientSecret: string(cred.Data["clientSecret"]),
	}
	return s.fleetCache.get(cfg)
}

// fleetClientCache keeps one client (and its cached token) per
// configuration, so the SSE stream does not fetch a token every poll.
type fleetClientCache struct {
	mu  sync.Mutex
	key string
	c   *fleet.Client
}

func (f *fleetClientCache) get(cfg fleet.Config) (*fleet.Client, error) {
	h := sha256.New()
	for _, v := range []string{cfg.APIURL, string(cfg.CAPEM), cfg.Issuer, string(cfg.IssuerCAPEM), cfg.ClientID, cfg.ClientSecret} {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(v), v)
	}
	key := hex.EncodeToString(h.Sum(nil))
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.c != nil && f.key == key {
		return f.c, nil
	}
	c, err := fleet.New(cfg)
	if err != nil {
		return nil, err
	}
	f.key, f.c = key, c
	return c, nil
}
