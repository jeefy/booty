// Package alerts implements Booty's multi-provider alert routing and unified
// notification bus. Receivers work identically in both `lite` monitoring mode
// (direct dispatch from Booty) and `prometheus` monitoring mode (rendered as
// AlertmanagerConfig YAML referencing K8s Secret monitoring/booty-alert-secrets,
// keeping all webhook URLs, tokens, and passwords out of Git).
package alerts

import (
	"fmt"
	"regexp"
	"strings"
)

var validReceiverIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

var validSeverities = map[string]bool{
	"critical": true,
	"warning":  true,
	"info":     true,
	"all":      true,
}

func containsHeaderOrControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ReceiverType identifies a supported alert notification channel.
type ReceiverType string

const (
	TypeDiscord  ReceiverType = "discord"
	TypeSlack    ReceiverType = "slack"
	TypeNtfy     ReceiverType = "ntfy"
	TypePushover ReceiverType = "pushover"
	TypeEmail    ReceiverType = "email"
	TypeWebhook  ReceiverType = "webhook"
)

// Receiver describes a user-configured alert destination. Sensitive fields
// (WebhookURL, Token, Password, UserKey) are stored in a 0600 file and synced
// into Kubernetes Secret `monitoring/booty-alert-secrets`, never returned in
// GET responses (Redacted() replaces them with "***") and never committed to Git.
type Receiver struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Type       ReceiverType `json:"type"`
	Enabled    bool         `json:"enabled"`
	Severities []string     `json:"severities,omitempty"` // critical, warning, info (empty = all)

	// Discord / Slack / Generic Webhook
	WebhookURL string `json:"webhookURL,omitempty"`
	Channel    string `json:"channel,omitempty"` // optional Slack channel override

	// ntfy
	ServerURL string `json:"serverURL,omitempty"` // default https://ntfy.sh
	Topic     string `json:"topic,omitempty"`
	Token     string `json:"token,omitempty"`

	// Pushover
	UserKey string `json:"userKey,omitempty"`

	// Email (SMTP)
	SMTPHost     string `json:"smtpHost,omitempty"`
	SMTPPort     int    `json:"smtpPort,omitempty"`
	SMTPUsername string `json:"smtpUsername,omitempty"`
	SMTPPassword string `json:"smtpPassword,omitempty"`
	From         string `json:"from,omitempty"`
	To           string `json:"to,omitempty"`

	// Redacted metadata flags returned to the UI so forms know whether a secret is already saved.
	HasSecret bool `json:"hasSecret,omitempty"`
}

// Redacted returns a copy safe to expose over HTTP GET responses.
func (r Receiver) Redacted() Receiver {
	cp := r
	if cp.WebhookURL != "" || cp.Token != "" || cp.UserKey != "" || cp.SMTPPassword != "" {
		cp.HasSecret = true
	}
	if cp.WebhookURL != "" {
		cp.WebhookURL = ""
	}
	if cp.Token != "" {
		cp.Token = ""
	}
	if cp.UserKey != "" {
		cp.UserKey = ""
	}
	if cp.SMTPPassword != "" {
		cp.SMTPPassword = ""
	}
	return cp
}

// MatchesSeverity returns true if this receiver should fire for severity.
func (r Receiver) MatchesSeverity(severity string) bool {
	if !r.Enabled {
		return false
	}
	if len(r.Severities) == 0 {
		return true
	}
	for _, s := range r.Severities {
		if strings.EqualFold(strings.TrimSpace(s), severity) || strings.EqualFold(s, "all") {
			return true
		}
	}
	return false
}

// Validate checks required fields for a receiver type.
func (r Receiver) Validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("receiver name is required")
	}
	if r.ID != "" && (len(r.ID) > 48 || !validReceiverIDRe.MatchString(r.ID)) {
		return fmt.Errorf("invalid receiver id %q (must match lowercase DNS label [a-z0-9-])", r.ID)
	}
	for _, sev := range r.Severities {
		s := strings.ToLower(strings.TrimSpace(sev))
		if !validSeverities[s] {
			return fmt.Errorf("invalid severity %q (must be critical, warning, info, or all)", sev)
		}
	}
	for _, kv := range [][2]string{
		{"name", r.Name},
		{"webhookURL", r.WebhookURL},
		{"channel", r.Channel},
		{"serverURL", r.ServerURL},
		{"topic", r.Topic},
		{"smtpHost", r.SMTPHost},
		{"smtpUsername", r.SMTPUsername},
		{"from", r.From},
		{"to", r.To},
	} {
		if containsHeaderOrControlChars(kv[1]) {
			return fmt.Errorf("%s must not contain control characters or newlines", kv[0])
		}
	}
	switch r.Type {
	case TypeDiscord, TypeSlack, TypeWebhook:
		if strings.TrimSpace(r.WebhookURL) == "" {
			return fmt.Errorf("%s receiver requires webhookURL", r.Type)
		}
	case TypeNtfy:
		if strings.TrimSpace(r.Topic) == "" {
			return fmt.Errorf("ntfy receiver requires topic")
		}
	case TypePushover:
		if strings.TrimSpace(r.Token) == "" || strings.TrimSpace(r.UserKey) == "" {
			return fmt.Errorf("pushover receiver requires token and userKey")
		}
	case TypeEmail:
		if strings.TrimSpace(r.SMTPHost) == "" || strings.TrimSpace(r.To) == "" || strings.TrimSpace(r.From) == "" {
			return fmt.Errorf("email receiver requires smtpHost, from, and to")
		}
	default:
		return fmt.Errorf("unsupported receiver type %q", r.Type)
	}
	return nil
}

// Alert is a normalized alert event flowing through Booty's notification bus
// (from lite monitor, Alertmanager, pr-gate, deploy-watchdog, or test alerts).
type Alert struct {
	Fingerprint string            `json:"fingerprint,omitempty"`
	Name        string            `json:"name"`
	Severity    string            `json:"severity"` // critical, warning, info
	State       string            `json:"state"`    // firing, resolved
	Summary     string            `json:"summary"`
	Description string            `json:"description,omitempty"`
	Source      string            `json:"source,omitempty"` // lite, prometheus, pr-gate, watchdog, test
	Labels      map[string]string `json:"labels,omitempty"`
	URL         string            `json:"url,omitempty"`
	StartsAt    string            `json:"startsAt,omitempty"`
	Silenced    bool              `json:"silenced,omitempty"`
}

// RulePack represents a toggleable cluster alert rule pack.
type RulePack struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	Path        string `json:"path"`
}

// DefaultRulePacks returns the three de-noised homelab alert rule packs.
func DefaultRulePacks() []RulePack {
	return []RulePack{
		{
			ID:          "core-cluster",
			Name:        "Core Cluster",
			Description: "Node readiness, disk/memory pressure, and control-plane reachability.",
			Enabled:     true,
			Path:        "monitoring/rules/core-cluster.yaml",
		},
		{
			ID:          "gitops",
			Name:        "GitOps & Automation",
			Description: "Argo CD degraded/out-of-sync apps, Renovate PR gate holds, and deploy-watchdog rollbacks.",
			Enabled:     true,
			Path:        "monitoring/rules/gitops.yaml",
		},
		{
			ID:          "workloads",
			Name:        "Workloads & Certificates",
			Description: "CrashLooping pods, unavailable deployments, failed CronJobs, and expiring TLS certificates.",
			Enabled:     true,
			Path:        "monitoring/rules/workloads.yaml",
		},
	}
}
