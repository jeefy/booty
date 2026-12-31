package alerts

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/platform"
)

const (
	ReceiversFileName      = "alert-receivers.json"
	RulePacksFileName      = "alert-rules.json"
	AlertSecretNamespace   = "monitoring"
	AlertSecretName        = "booty-alert-secrets"
	AlertmanagerConfigPath = "monitoring/alertmanager-config.yaml"
)

// Manager manages alert receivers, rule pack toggles, secret sync to
// Kubernetes, AlertmanagerConfig rendering (zero secrets in Git), and the
// unified notification bus (`Notify`).
type Manager struct {
	mu         sync.RWMutex
	dir        string
	receivers  map[string]Receiver
	rulePacks  map[string]RulePack
	Dispatcher *Dispatcher
	Platform   *platform.Manager
	GiteaURL   string
	GiteaRepo  string
	BootyURL   string // base URL Alertmanager webhooks call back for ntfy bridging
}

// Open loads or initializes the alert manager under dir (typically --dataDir/platform).
func Open(dir string, pm *platform.Manager) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{
		dir:        dir,
		receivers:  map[string]Receiver{},
		rulePacks:  map[string]RulePack{},
		Dispatcher: &Dispatcher{},
		Platform:   pm,
		GiteaURL:   platform.DefaultGiteaInternalURL,
		GiteaRepo:  platform.DefaultGiteaRepo,
	}
	for _, rp := range DefaultRulePacks() {
		m.rulePacks[rp.ID] = rp
	}
	if raw, err := os.ReadFile(filepath.Join(dir, ReceiversFileName)); err == nil {
		var list []Receiver
		if err := json.Unmarshal(raw, &list); err == nil {
			for _, r := range list {
				if r.ID != "" {
					if r.WebhookSecret == "" {
						r.WebhookSecret = newWebhookSecret()
					}
					m.receivers[r.ID] = r
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, RulePacksFileName)); err == nil {
		var list []RulePack
		if err := json.Unmarshal(raw, &list); err == nil {
			for _, rp := range list {
				if def, ok := m.rulePacks[rp.ID]; ok {
					def.Enabled = rp.Enabled
					m.rulePacks[rp.ID] = def
				}
			}
		}
	}
	return m, nil
}

func (m *Manager) saveReceiversLocked() error {
	list := make([]Receiver, 0, len(m.receivers))
	for _, r := range m.receivers {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, ReceiversFileName), append(raw, '\n'), 0o600)
}

func (m *Manager) saveRulePacksLocked() error {
	list := make([]RulePack, 0, len(m.rulePacks))
	for _, rp := range m.rulePacks {
		list = append(list, rp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, RulePacksFileName), append(raw, '\n'), 0o600)
}

// ListReceivers returns all receivers with secrets redacted.
func (m *Manager) ListReceivers() []Receiver {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Receiver, 0, len(m.receivers))
	for _, r := range m.receivers {
		out = append(out, r.Redacted())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetReceiver returns the unredacted receiver for internal dispatch/testing.
// ReceiverByWebhookSecret returns the receiver whose bridge secret is
// secret (constant-time compare).
func (m *Manager) ReceiverByWebhookSecret(secret string) (Receiver, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.receivers {
		if secret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(r.WebhookSecret)) == 1 {
			return r, true
		}
	}
	return Receiver{}, false
}

func (m *Manager) GetReceiver(id string) (Receiver, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.receivers[id]
	return r, ok
}

// UpsertReceiver creates or updates a receiver. If an update leaves a secret
// field blank, the previously saved secret value is preserved.
func (m *Manager) UpsertReceiver(ctx context.Context, client *k8s.Client, r Receiver) (Receiver, error) {
	m.mu.Lock()
	r.WebhookSecret = ""
	if r.ID == "" {
		r.ID = newReceiverID()
	} else if prev, ok := m.receivers[r.ID]; !ok {
		m.mu.Unlock()
		return Receiver{}, fmt.Errorf("receiver %q: %w", r.ID, os.ErrNotExist)
	} else {
		r.WebhookSecret = prev.WebhookSecret
		if r.WebhookURL == "" {
			r.WebhookURL = prev.WebhookURL
		}
		if r.Token == "" {
			r.Token = prev.Token
		}
		if r.UserKey == "" {
			r.UserKey = prev.UserKey
		}
		if r.SMTPPassword == "" {
			r.SMTPPassword = prev.SMTPPassword
		}
	}
	if r.WebhookSecret == "" {
		r.WebhookSecret = newWebhookSecret()
	}
	if err := r.Validate(); err != nil {
		m.mu.Unlock()
		return Receiver{}, err
	}
	m.receivers[r.ID] = r
	err := m.saveReceiversLocked()
	m.mu.Unlock()
	if err != nil {
		return Receiver{}, err
	}

	if err := m.SyncAlertmanager(ctx, client); err != nil {
		slog.Warn("Alertmanager sync after receiver upsert failed", "id", r.ID, "error", err)
	}
	return r.Redacted(), nil
}

// DeleteReceiver removes a receiver by ID and resyncs AlertmanagerConfig.
func (m *Manager) DeleteReceiver(ctx context.Context, client *k8s.Client, id string) error {
	m.mu.Lock()
	if _, ok := m.receivers[id]; !ok {
		m.mu.Unlock()
		return os.ErrNotExist
	}
	delete(m.receivers, id)
	err := m.saveReceiversLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.SyncAlertmanager(ctx, client); err != nil {
		slog.Warn("Alertmanager sync after receiver delete failed", "id", id, "error", err)
	}
	return nil
}

// ListRulePacks returns all configurable alert rule packs.
func (m *Manager) ListRulePacks() []RulePack {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RulePack, 0, len(m.rulePacks))
	for _, rp := range m.rulePacks {
		out = append(out, rp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SetRulePack enables or disables a rule pack by ID.
func (m *Manager) SetRulePack(id string, enabled bool) (RulePack, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rp, ok := m.rulePacks[id]
	if !ok {
		return RulePack{}, os.ErrNotExist
	}
	rp.Enabled = enabled
	m.rulePacks[id] = rp
	if err := m.saveRulePacksLocked(); err != nil {
		return RulePack{}, err
	}
	return rp, nil
}

// Notify dispatches alert to all enabled receivers matching alert.Severity.
func (m *Manager) Notify(ctx context.Context, alert Alert) (sent int, errs []error) {
	if alert.Severity == "" {
		alert.Severity = "warning"
	}
	if alert.State == "" {
		alert.State = "firing"
	}
	m.mu.RLock()
	targets := make([]Receiver, 0, len(m.receivers))
	for _, r := range m.receivers {
		if r.MatchesSeverity(alert.Severity) {
			targets = append(targets, r)
		}
	}
	m.mu.RUnlock()

	for _, r := range targets {
		if err := m.Dispatcher.Send(ctx, r, alert); err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", r.Name, r.Type, err))
		} else {
			sent++
		}
	}
	return sent, errs
}

// SendTest dispatches a synthetic test alert to either one receiver (by ID)
// or all enabled receivers when id is empty.
func (m *Manager) SendTest(ctx context.Context, id string) (int, error) {
	testAlert := Alert{
		Name:        "BootyTestAlert",
		Severity:    "info",
		State:       "firing",
		Source:      "test",
		Summary:     "Test notification from Booty Homelab",
		Description: fmt.Sprintf("Sent at %s to verify receiver connectivity.", time.Now().UTC().Format(time.RFC3339)),
		Labels:      map[string]string{"source": "booty"},
	}
	if id != "" {
		r, ok := m.GetReceiver(id)
		if !ok {
			return 0, os.ErrNotExist
		}
		if err := m.Dispatcher.Send(ctx, r, testAlert); err != nil {
			return 0, err
		}
		return 1, nil
	}
	m.mu.RLock()
	targets := make([]Receiver, 0, len(m.receivers))
	for _, r := range m.receivers {
		if r.Enabled {
			targets = append(targets, r)
		}
	}
	m.mu.RUnlock()
	var (
		sent int
		errs []error
	)
	for _, r := range targets {
		if err := m.Dispatcher.Send(ctx, r, testAlert); err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", r.Name, r.Type, err))
		} else {
			sent++
		}
	}
	if len(errs) > 0 {
		return sent, errors.Join(errs...)
	}
	return sent, nil
}

// RenderAlertmanagerConfig produces a Kubernetes AlertmanagerConfig manifest
// (for Prometheus mode) plus the map of secret keys to write into Kubernetes
// Secret `monitoring/booty-alert-secrets`. Zero secrets appear in the YAML.
func (m *Manager) RenderAlertmanagerConfig() (yamlManifest []byte, secretData map[string][]byte) {
	m.mu.RLock()
	list := make([]Receiver, 0, len(m.receivers))
	for _, r := range m.receivers {
		if r.Enabled {
			list = append(list, r)
		}
	}
	m.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })

	secretData = map[string][]byte{}
	var b strings.Builder
	b.WriteString(`apiVersion: monitoring.coreos.com/v1alpha1
kind: AlertmanagerConfig
metadata:
  name: booty-receivers
  namespace: monitoring
  labels:
    booty.homelab/managed: "true"
spec:
  route:
    receiver: booty-default
    groupBy:
      - alertname
      - namespace
    groupWait: 30s
    groupInterval: 5m
    repeatInterval: 4h
`)
	// An empty `routes:` decodes to null, which the API server rejects.
	if len(list) > 0 {
		b.WriteString("    routes:\n")
	}
	for _, r := range list {
		recName := "rec-" + r.ID
		fmt.Fprintf(&b, "      - receiver: %s\n        continue: true\n", recName)
		if len(r.Severities) > 0 {
			fmt.Fprintf(&b, "        matchers:\n          - name: severity\n            matchType: =~\n            value: %q\n", strings.Join(r.Severities, "|"))
		}
	}
	b.WriteString("  receivers:\n    - name: booty-default\n")
	for _, r := range list {
		recName := "rec-" + r.ID
		fmt.Fprintf(&b, "    - name: %s\n", recName)
		switch r.Type {
		case TypeDiscord:
			key := r.ID + "-discord-url"
			secretData[key] = []byte(r.WebhookURL)
			fmt.Fprintf(&b, `      discordConfigs:
        - apiURL:
            name: %s
            key: %s
          sendResolved: true
`, AlertSecretName, key)
		case TypeSlack:
			key := r.ID + "-slack-url"
			secretData[key] = []byte(r.WebhookURL)
			fmt.Fprintf(&b, `      slackConfigs:
        - apiURL:
            name: %s
            key: %s
          sendResolved: true
`, AlertSecretName, key)
			if r.Channel != "" {
				fmt.Fprintf(&b, "          channel: %q\n", r.Channel)
			}
		case TypePushover:
			tokKey := r.ID + "-pushover-token"
			userKey := r.ID + "-pushover-user"
			secretData[tokKey] = []byte(r.Token)
			secretData[userKey] = []byte(r.UserKey)
			fmt.Fprintf(&b, `      pushoverConfigs:
        - token:
            name: %s
            key: %s
          userKey:
            name: %s
            key: %s
          sendResolved: true
`, AlertSecretName, tokKey, AlertSecretName, userKey)
		case TypeEmail:
			passKey := r.ID + "-smtp-password"
			secretData[passKey] = []byte(r.SMTPPassword)
			port := r.SMTPPort
			if port <= 0 {
				port = 587
			}
			fmt.Fprintf(&b, `      emailConfigs:
        - to: %q
          from: %q
          smarthost: %q
          authUsername: %q
          authPassword:
            name: %s
            key: %s
          sendResolved: true
`, r.To, r.From, fmt.Sprintf("%s:%d", r.SMTPHost, port), r.SMTPUsername, AlertSecretName, passKey)
		case TypeWebhook:
			key := r.ID + "-webhook-url"
			secretData[key] = []byte(r.WebhookURL)
			fmt.Fprintf(&b, `      webhookConfigs:
        - urlSecret:
            name: %s
            key: %s
          sendResolved: true
`, AlertSecretName, key)
		case TypeNtfy:
			// Route Alertmanager ntfy notifications through Booty's Alertmanager
			// webhook bridge so Booty formats human-readable ntfy titles/bodies
			// and attaches the receiver's Bearer token when configured.
			key := r.ID + "-ntfy-bridge-url"
			bridgeBase := strings.TrimRight(m.effectiveBootyURL(), "/")
			secretData[key] = []byte(bridgeBase + "/alerts/webhook/" + r.WebhookSecret)
			fmt.Fprintf(&b, `      webhookConfigs:
        - urlSecret:
            name: %s
            key: %s
          sendResolved: true
`, AlertSecretName, key)
		}
	}
	return []byte(b.String()), secretData
}

func (m *Manager) effectiveBootyURL() string {
	if u := strings.TrimSpace(m.BootyURL); u != "" {
		return u
	}
	if m.Platform != nil {
		if ep := strings.TrimSpace(m.Platform.State().ControlPlaneEndpoint); ep != "" {
			return fmt.Sprintf("http://%s:8080", ep)
		}
	}
	return "http://127.0.0.1:8080"
}

// SyncAlertmanager writes receiver secrets to Kubernetes Secret
// `monitoring/booty-alert-secrets` (deleting the secret when no receivers are
// enabled) and commits `monitoring/alertmanager-config.yaml` to Gitea when
// Prometheus monitoring mode is active (or prunes it in lite mode).
func (m *Manager) SyncAlertmanager(ctx context.Context, client *k8s.Client) error {
	manifest, secretData := m.RenderAlertmanagerConfig()
	if client != nil {
		if len(secretData) > 0 {
			_ = client.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: monitoring\n"), "booty")
			if err := client.UpsertSecret(ctx, k8s.Secret{
				Namespace: AlertSecretNamespace,
				Name:      AlertSecretName,
				Labels:    map[string]string{"booty.homelab/managed": "true"},
				Data:      secretData,
			}); err != nil {
				return err
			}
		} else {
			if err := client.DeleteSecret(ctx, AlertSecretNamespace, AlertSecretName); err != nil {
				return err
			}
		}
	}
	if m.Platform == nil {
		return nil
	}
	tok := m.Platform.GiteaToken()
	if tok == "" {
		return nil
	}
	gc := gitea.New(nonEmpty(m.GiteaURL, platform.DefaultGiteaInternalURL), tok)
	if m.Platform.State().Monitoring != platform.MonitoringPrometheus {
		_, err := gc.UpsertFiles(ctx, nonEmpty(m.GiteaRepo, platform.DefaultGiteaRepo), "main",
			"chore(alerts): remove AlertmanagerConfig in lite mode",
			gitea.Author{Name: "booty", Email: "booty@homelab.local"},
			nil, []string{AlertmanagerConfigPath})
		return err
	}
	_, err := gc.UpsertFiles(ctx, nonEmpty(m.GiteaRepo, platform.DefaultGiteaRepo), "main",
		"chore(alerts): update AlertmanagerConfig receivers",
		gitea.Author{Name: "booty", Email: "booty@homelab.local"},
		map[string][]byte{AlertmanagerConfigPath: manifest}, nil)
	return err
}

// SyncRulePack commits or deletes a PrometheusRule manifest in Gitea when
// Prometheus monitoring mode is active.
func (m *Manager) SyncRulePack(ctx context.Context, id string, enabled bool) error {
	if m.Platform == nil || m.Platform.State().Monitoring != platform.MonitoringPrometheus {
		return nil
	}
	tok := m.Platform.GiteaToken()
	if tok == "" {
		return nil
	}
	path, content, ok := platform.RenderRulePackManifest(id)
	if !ok {
		return nil
	}
	gc := gitea.New(nonEmpty(m.GiteaURL, platform.DefaultGiteaInternalURL), tok)
	if enabled {
		_, err := gc.UpsertFiles(ctx, nonEmpty(m.GiteaRepo, platform.DefaultGiteaRepo), "main",
			fmt.Sprintf("chore(alerts): enable %s rule pack", id),
			gitea.Author{Name: "booty", Email: "booty@homelab.local"},
			map[string][]byte{path: content}, nil)
		return err
	}
	_, err := gc.UpsertFiles(ctx, nonEmpty(m.GiteaRepo, platform.DefaultGiteaRepo), "main",
		fmt.Sprintf("chore(alerts): disable %s rule pack", id),
		gitea.Author{Name: "booty", Email: "booty@homelab.local"},
		nil, []string{path})
	return err
}

func newReceiverID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newWebhookSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
