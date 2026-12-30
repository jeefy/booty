package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/platform"
)

func (s *Server) handleAlertsRequest(w http.ResponseWriter, r *http.Request) {
	if s.alertsManager == nil {
		writeError(w, http.StatusServiceUnavailable, "alerts manager is not configured")
		return
	}
	sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/alerts/"), "/")

	switch {
	case sub == "receivers":
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]any{"receivers": s.alertsManager.ListReceivers()})
		case http.MethodPost, http.MethodPut:
			var req alerts.Receiver
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
				return
			}
			req.ID = "" // the collection only creates; IDs are server-chosen
			client, _ := s.k8sClient()
			saved, err := s.alertsManager.UpsertReceiver(r.Context(), client, req)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, saved)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		}

	case strings.HasPrefix(sub, "receivers/"):
		id := strings.TrimPrefix(sub, "receivers/")
		switch r.Method {
		case http.MethodPut:
			var req alerts.Receiver
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
				return
			}
			if _, ok := s.alertsManager.GetReceiver(id); !ok || id == "" {
				writeError(w, http.StatusNotFound, "receiver not found")
				return
			}
			req.ID = id
			client, _ := s.k8sClient()
			saved, err := s.alertsManager.UpsertReceiver(r.Context(), client, req)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, saved)
		case http.MethodDelete:
			client, _ := s.k8sClient()
			if err := s.alertsManager.DeleteReceiver(r.Context(), client, id); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					writeError(w, http.StatusNotFound, "receiver not found")
					return
				}
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		default:
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		}

	case sub == "test":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ReceiverID string `json:"receiverId,omitempty"`
		}
		if r.Body != nil && r.ContentLength != 0 {
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req)
		}
		sent, err := s.alertsManager.SendTest(r.Context(), req.ReceiverID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "receiver not found")
				return
			}
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sent": sent})

	case sub == "active":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		active := []alerts.Alert{}
		if am, ok := s.alertmanager(); ok {
			got, err := am.Alerts(r.Context())
			if err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"alerts": got})
			return
		}
		if s.monitorService != nil {
			active = s.monitorService.ActiveAlerts()
		}
		writeJSON(w, http.StatusOK, map[string]any{"alerts": active})

	case sub == "silences":
		am, amOK := s.alertmanager()
		if s.monitorService == nil && !amOK {
			writeError(w, http.StatusServiceUnavailable, "monitor service unavailable")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if amOK {
				sils, err := am.Silences(r.Context())
				if err != nil {
					writeError(w, http.StatusBadGateway, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"silences": sils})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"silences": s.monitorService.ListSilences()})
		case http.MethodPost:
			var req struct {
				AlertName string `json:"alertName"`
				Matcher   string `json:"matcher,omitempty"`
				Comment   string `json:"comment,omitempty"`
				Duration  string `json:"duration,omitempty"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
				return
			}
			dur := 2 * time.Hour
			if req.Duration != "" {
				parsed, err := time.ParseDuration(req.Duration)
				if err != nil || parsed <= 0 {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid duration %q", req.Duration))
					return
				}
				dur = parsed
			}
			if amOK {
				sil, err := am.CreateSilence(r.Context(), req.AlertName, req.Matcher, req.Comment, dur, time.Now())
				if err != nil {
					writeError(w, http.StatusBadGateway, err.Error())
					return
				}
				writeJSON(w, http.StatusCreated, sil)
				return
			}
			sil := s.monitorService.CreateSilence(req.AlertName, req.Matcher, req.Comment, dur)
			writeJSON(w, http.StatusCreated, sil)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		}

	case strings.HasPrefix(sub, "silences/"):
		if r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimPrefix(sub, "silences/")
		if am, ok := s.alertmanager(); ok {
			if err := am.DeleteSilence(r.Context(), id); err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
			return
		}
		if s.monitorService == nil || !s.monitorService.DeleteSilence(id) {
			writeError(w, http.StatusNotFound, "silence not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})

	case sub == "rules":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rules": s.alertsManager.ListRulePacks()})

	case strings.HasPrefix(sub, "rules/"):
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimPrefix(sub, "rules/")
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		rp, err := s.alertsManager.SetRulePack(id, req.Enabled)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "rule pack not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := s.alertsManager.SyncRulePack(r.Context(), id, req.Enabled); err != nil {
			slog.Warn("Syncing alert rule pack to Gitea failed", "rulePack", id, "enabled", req.Enabled, "error", err)
		}
		writeJSON(w, http.StatusOK, rp)

	case strings.HasPrefix(sub, "webhook/"):
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		rec, ok := s.alertsManager.ReceiverByWebhookSecret(strings.TrimPrefix(sub, "webhook/"))
		if !ok {
			writeError(w, http.StatusNotFound, "receiver not found")
			return
		}
		if !rec.Enabled {
			writeJSON(w, http.StatusAccepted, map[string]any{"sent": 0})
			return
		}
		var payload struct {
			Status      string `json:"status"`
			ExternalURL string `json:"externalURL"`
			Alerts      []struct {
				Status      string            `json:"status"`
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"alerts"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&payload); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid Alertmanager webhook JSON: %v", err))
			return
		}
		sent := 0
		for _, item := range payload.Alerts {
			name := item.Labels["alertname"]
			if name == "" {
				name = "AlertmanagerAlert"
			}
			sev := item.Labels["severity"]
			if sev == "" {
				sev = "warning"
			}
			state := item.Status
			if state == "" {
				state = payload.Status
			}
			summary := item.Annotations["summary"]
			if summary == "" {
				summary = name
			}
			a := alerts.Alert{
				Name:        name,
				Severity:    sev,
				State:       state,
				Summary:     summary,
				Description: item.Annotations["description"],
				Source:      "prometheus",
				Labels:      item.Labels,
				URL:         payload.ExternalURL,
			}
			if err := s.alertsManager.Dispatcher.Send(r.Context(), rec, a); err != nil {
				slog.Warn("Alertmanager bridge dispatch failed", "receiver", rec.ID, "alert", name, "error", err)
				continue
			}
			sent++
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"sent": sent})

	case sub == "notify":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !s.notifyAuthorized(r) {
			writeError(w, http.StatusUnauthorized, "notify token required")
			return
		}
		var req alerts.Alert
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		var sent int
		if s.monitorService != nil {
			sent, _ = s.monitorService.RecordExternalAlert(r.Context(), req)
		} else {
			sent, _ = s.alertsManager.Notify(r.Context(), req)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"sent": sent})

	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) handleMonitorRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.monitorService == nil {
		writeError(w, http.StatusServiceUnavailable, "monitor service unavailable")
		return
	}
	sub := strings.Trim(strings.TrimPrefix(r.URL.Path, "/monitor/"), "/")
	if sub == "apps" {
		writeJSON(w, http.StatusOK, map[string]any{"apps": s.monitorService.ListApps()})
		return
	}
	if strings.HasPrefix(sub, "apps/") && strings.HasSuffix(sub, "/history") {
		if id := auth.FromContext(r.Context()); (id == nil || id.Role < auth.RoleViewer) && !s.notifyAuthorized(r) {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		appName := strings.TrimSuffix(strings.TrimPrefix(sub, "apps/"), "/history")
		win := 20 * time.Minute
		if raw := r.URL.Query().Get("window"); raw != "" {
			if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
				win = parsed
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"app":     appName,
			"samples": s.monitorService.AppHistory(appName, win),
		})
		return
	}
	writeError(w, http.StatusNotFound, "not found")
}

// alertmanager returns the Alertmanager client when monitoring runs in
// prometheus mode; Booty's lite monitor is idle then, so its alerts and
// silences would be empty/ineffective.
func (s *Server) alertmanager() (alertmanagerClient, bool) {
	if s.amDo != nil {
		return alertmanagerClient{do: s.amDo}, true
	}
	if s.effectivePlatformState().Monitoring != platform.MonitoringPrometheus {
		return alertmanagerClient{}, false
	}
	c, err := s.k8sClient()
	if err != nil || c == nil || !c.Configured() {
		return alertmanagerClient{}, false
	}
	return alertmanagerClient{do: c.API().Do}, true
}

// notifyAuthorized checks the shared bearer token that /alerts/notify
// requires and that GET /monitor/apps/<app>/history accepts in place of a
// viewer login (routeRole passes both past the session middleware when the
// token is sent; the pr-gate and deploy-watchdog jobs send it). The scheme
// is case-insensitive, as in auth.Identify.
func (s *Server) notifyAuthorized(r *http.Request) bool {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	tok = strings.TrimSpace(tok)
	return ok && strings.EqualFold(scheme, "Bearer") && s.notifyToken != "" && tok != "" &&
		subtle.ConstantTimeCompare([]byte(tok), []byte(s.notifyToken)) == 1
}
