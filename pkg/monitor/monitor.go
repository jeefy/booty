// Package monitor implements Booty's built-in lightweight ("lite") cluster
// health monitor for solo and low-RAM homelabs. It polls Kubernetes resources
// every 30 seconds, maintains a 60-minute Argo CD application health ring
// buffer (feeding `booty deploy-watchdog` without Prometheus), applies
// root-cause inhibition when nodes go NotReady, supports alert silences, and
// dispatches state transitions through pkg/alerts.
package monitor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/renovate"
)

const (
	DefaultPollInterval = 30 * time.Second
	historyWindow       = 65 * time.Minute
)

// Silence suppresses alerts matching AlertName (or "*" for all) until EndsAt.
type Silence struct {
	ID        string    `json:"id"`
	AlertName string    `json:"alertName"`
	Matcher   string    `json:"matcher,omitempty"` // optional substring match on labels/summary
	Comment   string    `json:"comment,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	EndsAt    time.Time `json:"endsAt"`
}

// Monitor evaluates cluster health on a timer when monitoring == lite.
type Monitor struct {
	mu           sync.RWMutex
	Platform     *platform.Manager
	Alerts       *alerts.Manager
	K8sProvider  func() *k8s.Client
	PollInterval time.Duration
	Now          func() time.Time

	activeAlerts map[string]alerts.Alert // fingerprint -> alert
	// notified holds fingerprints whose firing notification was delivered;
	// others are retried every evaluation (failed sends, or alerts first
	// seen while silenced once the silence ends).
	notified   map[string]bool
	silences   map[string]Silence
	appLatest  map[string]renovate.AppHealthSnapshot
	appHistory map[string][]renovate.AppHealthSample
}

// New creates a lightweight Monitor backed by pm and am.
func New(pm *platform.Manager, am *alerts.Manager, k8sProvider func() *k8s.Client) *Monitor {
	return &Monitor{
		Platform:     pm,
		Alerts:       am,
		K8sProvider:  k8sProvider,
		PollInterval: DefaultPollInterval,
		Now:          time.Now,
		activeAlerts: map[string]alerts.Alert{},
		notified:     map[string]bool{},
		silences:     map[string]Silence{},
		appLatest:    map[string]renovate.AppHealthSnapshot{},
		appHistory:   map[string][]renovate.AppHealthSample{},
	}
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// Run starts the background polling loop until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	interval := m.PollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.EvaluateOnce(ctx)
		}
	}
}

// EvaluateOnce polls the Kubernetes API, updates the Argo CD app health ring
// buffer, evaluates lite alert rules with node-down root-cause inhibition, and
// notifies newly firing or resolved alerts.
func (m *Monitor) EvaluateOnce(ctx context.Context) {
	if m.Platform != nil {
		st := m.Platform.State()
		if st.Mode == platform.ModeOff {
			return
		}
		// In Prometheus mode, kube-prometheus-stack owns cluster alerting; avoid duplicate alerts.
		if st.Monitoring == platform.MonitoringPrometheus {
			return
		}
	}
	if m.K8sProvider == nil {
		return
	}
	client := m.K8sProvider()
	if client == nil {
		return
	}

	now := m.now()
	evalCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Check which rule packs are enabled.
	packEnabled := map[string]bool{"core-cluster": true, "gitops": true, "workloads": true}
	if m.Alerts != nil {
		for _, rp := range m.Alerts.ListRulePacks() {
			packEnabled[rp.ID] = rp.Enabled
		}
	}

	candidate := map[string]alerts.Alert{}
	add := func(a alerts.Alert) {
		if a.Fingerprint == "" {
			a.Fingerprint = a.Name + ":" + a.Labels["namespace"] + ":" + a.Labels["name"]
		}
		a.State = "firing"
		a.Source = "lite"
		a.StartsAt = now.Format(time.RFC3339)
		candidate[a.Fingerprint] = a
	}

	// 1. Nodes (root-cause check).
	nodeDown := false
	nodesOK := !packEnabled["core-cluster"]
	if packEnabled["core-cluster"] {
		var nodes struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Status struct {
					Conditions []struct {
						Type    string `json:"type"`
						Status  string `json:"status"`
						Message string `json:"message"`
					} `json:"conditions"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := client.ListResources(evalCtx, "/api/v1/nodes", &nodes); err == nil {
			nodesOK = true
			for _, n := range nodes.Items {
				ready := false
				for _, c := range n.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
						ready = true
					}
					if (c.Type == "DiskPressure" || c.Type == "MemoryPressure") && c.Status == "True" {
						add(alerts.Alert{
							Fingerprint: "NodePressure:" + n.Metadata.Name + ":" + c.Type,
							Name:        "Node" + c.Type,
							Severity:    "warning",
							Summary:     fmt.Sprintf("Node %s reports %s", n.Metadata.Name, c.Type),
							Description: c.Message,
							Labels:      map[string]string{"node": n.Metadata.Name, "condition": c.Type},
						})
					}
				}
				if !ready {
					nodeDown = true
					add(alerts.Alert{
						Fingerprint: "NodeNotReady:" + n.Metadata.Name,
						Name:        "NodeNotReady",
						Severity:    "critical",
						Summary:     fmt.Sprintf("Node %s is NotReady", n.Metadata.Name),
						Description: "Downstream pod and deployment alerts are suppressed while a node is down.",
						Labels:      map[string]string{"node": n.Metadata.Name},
					})
				}
			}
		}
	}

	// 2. Argo CD Applications (always recorded into 60m ring buffer for deploy-watchdog).
	appsOK := false
	var argoApps struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Sync struct {
					Status string `json:"status"`
				} `json:"sync"`
				Health struct {
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"health"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := client.ListResources(evalCtx, "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications", &argoApps); err == nil {
		appsOK = true
		m.mu.Lock()
		cutoff := now.Add(-historyWindow)
		nextLatest := make(map[string]renovate.AppHealthSnapshot, len(argoApps.Items))
		for _, a := range argoApps.Items {
			name := a.Metadata.Name
			snap := renovate.AppHealthSnapshot{
				Name:   name,
				Health: a.Status.Health.Status,
				Sync:   a.Status.Sync.Status,
			}
			nextLatest[name] = snap
			hist := append(m.appHistory[name], renovate.AppHealthSample{
				Timestamp: now,
				Status:    a.Status.Health.Status,
			})
			// Trim samples older than 65m.
			trim := 0
			for trim < len(hist) && hist[trim].Timestamp.Before(cutoff) {
				trim++
			}
			m.appHistory[name] = hist[trim:]
		}
		m.appLatest = nextLatest
		m.mu.Unlock()

		if packEnabled["gitops"] && !nodeDown {
			for _, a := range argoApps.Items {
				if strings.EqualFold(a.Status.Health.Status, "Degraded") {
					add(alerts.Alert{
						Fingerprint: "ArgoAppDegraded:" + a.Metadata.Name,
						Name:        "ArgoAppDegraded",
						Severity:    "warning",
						Summary:     fmt.Sprintf("Argo CD application %s is Degraded", a.Metadata.Name),
						Description: a.Status.Health.Message,
						Labels:      map[string]string{"app": a.Metadata.Name},
					})
				}
			}
		}
	}

	// 3. Workloads (suppressed when a node is NotReady via root-cause inhibition).
	podsOK := !packEnabled["workloads"] || nodeDown
	certsOK := !packEnabled["workloads"] || nodeDown
	if packEnabled["workloads"] && !nodeDown {
		var pods struct {
			Items []struct {
				Metadata struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"metadata"`
				Status struct {
					ContainerStatuses []struct {
						Name         string `json:"name"`
						RestartCount int    `json:"restartCount"`
						State        struct {
							Waiting *struct {
								Reason  string `json:"reason"`
								Message string `json:"message"`
							} `json:"waiting"`
						} `json:"state"`
					} `json:"containerStatuses"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := client.ListResources(evalCtx, "/api/v1/pods", &pods); err == nil {
			podsOK = true
			for _, p := range pods.Items {
				for _, cs := range p.Status.ContainerStatuses {
					if cs.State.Waiting != nil && (cs.State.Waiting.Reason == "CrashLoopBackOff" || cs.State.Waiting.Reason == "ImagePullBackOff") {
						add(alerts.Alert{
							Fingerprint: "PodWaiting:" + p.Metadata.Namespace + "/" + p.Metadata.Name + ":" + cs.Name,
							Name:        "Pod" + cs.State.Waiting.Reason,
							Severity:    "warning",
							Summary:     fmt.Sprintf("Pod %s/%s (%s) is in %s", p.Metadata.Namespace, p.Metadata.Name, cs.Name, cs.State.Waiting.Reason),
							Description: cs.State.Waiting.Message,
							Labels:      map[string]string{"namespace": p.Metadata.Namespace, "pod": p.Metadata.Name},
						})
					}
				}
			}
		}

		var certs struct {
			Items []struct {
				Metadata struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"metadata"`
				Status struct {
					NotAfter string `json:"notAfter"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := client.ListResources(evalCtx, "/apis/cert-manager.io/v1/certificates", &certs); err == nil {
			certsOK = true
			for _, c := range certs.Items {
				if exp, err := time.Parse(time.RFC3339, c.Status.NotAfter); err == nil {
					if exp.Sub(now) < 14*24*time.Hour {
						add(alerts.Alert{
							Fingerprint: "CertExpiring:" + c.Metadata.Namespace + "/" + c.Metadata.Name,
							Name:        "CertificateExpiringSoon",
							Severity:    "warning",
							Summary:     fmt.Sprintf("TLS certificate %s/%s expires in %.0f days", c.Metadata.Namespace, c.Metadata.Name, exp.Sub(now).Hours()/24),
							Labels:      map[string]string{"namespace": c.Metadata.Namespace, "name": c.Metadata.Name},
						})
					}
				}
			}
		}
	}

	collectorSucceeded := func(fp string) bool {
		switch {
		case strings.HasPrefix(fp, "NodePressure:"), strings.HasPrefix(fp, "NodeNotReady:"):
			return nodesOK
		case strings.HasPrefix(fp, "ArgoAppDegraded:"):
			return appsOK || !packEnabled["gitops"] || nodeDown
		case strings.HasPrefix(fp, "PodWaiting:"):
			return podsOK
		case strings.HasPrefix(fp, "CertExpiring:"):
			return certsOK
		default:
			return true
		}
	}

	// Reconcile transitions against previous active alerts and notify.
	var toNotify []alerts.Alert
	m.mu.Lock()
	m.pruneExpiredSilencesLocked(now)

	for fp, a := range candidate {
		a.Silenced = m.isSilencedLocked(a)
		prev, existed := m.activeAlerts[fp]
		if existed {
			a.StartsAt = prev.StartsAt
		}
		m.activeAlerts[fp] = a
		if !a.Silenced && !m.notified[fp] {
			toNotify = append(toNotify, a)
		}
	}
	for fp, prev := range m.activeAlerts {
		// Preserve externally pushed alerts (e.g. pr-gate, deploy-watchdog) until
		// explicitly resolved by their sender, and preserve poll alerts whose
		// Kubernetes API list call failed transiently.
		if prev.Source != "lite" {
			continue
		}
		if !collectorSucceeded(fp) {
			continue
		}
		if _, stillFiring := candidate[fp]; !stillFiring {
			delete(m.activeAlerts, fp)
			wasNotified := m.notified[fp]
			delete(m.notified, fp)
			if wasNotified {
				resolved := prev
				resolved.State = "resolved"
				toNotify = append(toNotify, resolved)
			}
		}
	}
	m.mu.Unlock()

	if m.Alerts != nil {
		for _, a := range toNotify {
			// Own timeout per send: the shared eval context may already be
			// spent by slow Kubernetes list calls.
			nctx, ncancel := context.WithTimeout(ctx, 10*time.Second)
			_, errs := m.Alerts.Notify(nctx, a)
			ncancel()
			if len(errs) > 0 {
				slog.Warn("alert notification failed; will retry", "alert", a.Name, "errors", errs)
				continue
			}
			if a.State != "resolved" {
				m.mu.Lock()
				if _, still := m.activeAlerts[a.Fingerprint]; still {
					m.notified[a.Fingerprint] = true
				}
				m.mu.Unlock()
			}
		}
	}
}

// ActiveAlerts returns currently firing alerts (marking silenced ones).
func (m *Monitor) ActiveAlerts() []alerts.Alert {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredSilencesLocked(m.now())
	out := make([]alerts.Alert, 0, len(m.activeAlerts))
	for _, a := range m.activeAlerts {
		a.Silenced = m.isSilencedLocked(a)
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RecordExternalAlert adds or resolves a push-notified alert (e.g. from pr-gate
// or deploy-watchdog) and forwards it to configured receivers if not silenced.
func (m *Monitor) RecordExternalAlert(ctx context.Context, a alerts.Alert) (int, []error) {
	now := m.now()
	if a.Fingerprint == "" {
		a.Fingerprint = "ext:" + a.Name + ":" + a.Summary
	}
	if a.StartsAt == "" {
		a.StartsAt = now.Format(time.RFC3339)
	}
	if a.State == "" {
		a.State = "firing"
	}
	if a.Source == "" || a.Source == "lite" {
		a.Source = "external"
	}

	m.mu.Lock()
	m.pruneExpiredSilencesLocked(now)
	silenced := m.isSilencedLocked(a)
	a.Silenced = silenced
	if strings.EqualFold(a.State, "resolved") {
		delete(m.activeAlerts, a.Fingerprint)
	} else {
		m.activeAlerts[a.Fingerprint] = a
	}
	m.mu.Unlock()

	if silenced || m.Alerts == nil {
		return 0, nil
	}
	return m.Alerts.Notify(ctx, a)
}

// CreateSilence adds a time-bounded silence for alertName (or "*").
func (m *Monitor) CreateSilence(alertName, matcher, comment string, duration time.Duration) Silence {
	if duration <= 0 {
		duration = 2 * time.Hour
	}
	if alertName == "" {
		alertName = "*"
	}
	now := m.now()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	s := Silence{
		ID:        hex.EncodeToString(b),
		AlertName: alertName,
		Matcher:   matcher,
		Comment:   comment,
		CreatedAt: now,
		EndsAt:    now.Add(duration),
	}
	m.mu.Lock()
	m.silences[s.ID] = s
	m.mu.Unlock()
	return s
}

// ListSilences returns all active non-expired silences.
func (m *Monitor) ListSilences() []Silence {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredSilencesLocked(m.now())
	out := make([]Silence, 0, len(m.silences))
	for _, s := range m.silences {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EndsAt.Before(out[j].EndsAt) })
	return out
}

// DeleteSilence removes a silence by ID.
func (m *Monitor) DeleteSilence(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.silences[id]; !ok {
		return false
	}
	delete(m.silences, id)
	return true
}

// ListApps returns latest observed Argo CD application snapshots.
func (m *Monitor) ListApps() []renovate.AppHealthSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]renovate.AppHealthSnapshot, 0, len(m.appLatest))
	for _, a := range m.appLatest {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// AppHistory returns historical health samples for app within window.
func (m *Monitor) AppHistory(app string, window time.Duration) []renovate.AppHealthSample {
	if window <= 0 {
		window = 20 * time.Minute
	}
	cutoff := m.now().Add(-window)
	m.mu.RLock()
	defer m.mu.RUnlock()
	hist := m.appHistory[app]
	out := make([]renovate.AppHealthSample, 0, len(hist))
	for _, s := range hist {
		if !s.Timestamp.Before(cutoff) {
			out = append(out, s)
		}
	}
	return out
}

func (m *Monitor) pruneExpiredSilencesLocked(now time.Time) {
	for id, s := range m.silences {
		if !s.EndsAt.After(now) {
			delete(m.silences, id)
		}
	}
}

func (m *Monitor) isSilencedLocked(a alerts.Alert) bool {
	for _, s := range m.silences {
		if s.AlertName != "*" && !strings.EqualFold(s.AlertName, a.Name) {
			continue
		}
		if s.Matcher == "" {
			return true
		}
		lower := strings.ToLower(s.Matcher)
		if strings.Contains(strings.ToLower(a.Summary), lower) {
			return true
		}
		for k, v := range a.Labels {
			if strings.Contains(strings.ToLower(k+"="+v), lower) {
				return true
			}
		}
	}
	return false
}
