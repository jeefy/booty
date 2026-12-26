package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

// Dispatcher sends normalized Alert events to any Receiver type.
type Dispatcher struct {
	HTTPClient *http.Client
	SendMail   func(addr string, a smtp.Auth, from string, to []string, msg []byte) error
}

func (d *Dispatcher) client() *http.Client {
	if d != nil && d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: 12 * time.Second}
}

// Send delivers alert to receiver r.
func (d *Dispatcher) Send(ctx context.Context, r Receiver, alert Alert) error {
	switch r.Type {
	case TypeDiscord:
		return d.sendDiscord(ctx, r, alert)
	case TypeSlack:
		return d.sendSlack(ctx, r, alert)
	case TypeNtfy:
		return d.sendNtfy(ctx, r, alert)
	case TypePushover:
		return d.sendPushover(ctx, r, alert)
	case TypeEmail:
		return d.sendEmail(r, alert)
	case TypeWebhook:
		return d.sendWebhook(ctx, r, alert)
	default:
		return fmt.Errorf("unsupported receiver type %q", r.Type)
	}
}

func severityColor(sev, state string) int {
	if strings.EqualFold(state, "resolved") {
		return 0x22c55e // green
	}
	switch strings.ToLower(sev) {
	case "critical":
		return 0xef4444 // red
	case "warning":
		return 0xf59e0b // amber
	default:
		return 0x3b82f6 // blue
	}
}

func (d *Dispatcher) sendDiscord(ctx context.Context, r Receiver, alert Alert) error {
	statusLabel := strings.ToUpper(nonEmpty(alert.State, "firing"))
	sevLabel := strings.ToUpper(nonEmpty(alert.Severity, "warning"))
	title := fmt.Sprintf("[%s:%s] %s", statusLabel, sevLabel, alert.Name)
	desc := alert.Summary
	if alert.Description != "" && alert.Description != alert.Summary {
		desc += "\n\n" + alert.Description
	}
	embed := map[string]any{
		"title":       title,
		"description": desc,
		"color":       severityColor(alert.Severity, alert.State),
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}
	if alert.URL != "" {
		embed["url"] = alert.URL
	}
	if len(alert.Labels) > 0 {
		fields := make([]map[string]any, 0, len(alert.Labels))
		for k, v := range alert.Labels {
			fields = append(fields, map[string]any{"name": k, "value": v, "inline": true})
		}
		embed["fields"] = fields
	}
	payload := map[string]any{
		"username": "Booty Homelab",
		"embeds":   []any{embed},
	}
	return d.postJSON(ctx, r.WebhookURL, nil, payload)
}

func (d *Dispatcher) sendSlack(ctx context.Context, r Receiver, alert Alert) error {
	text := fmt.Sprintf("*[%s/%s] %s*\n%s",
		strings.ToUpper(nonEmpty(alert.State, "firing")),
		strings.ToUpper(nonEmpty(alert.Severity, "warning")),
		alert.Name,
		alert.Summary,
	)
	if alert.Description != "" && alert.Description != alert.Summary {
		text += "\n" + alert.Description
	}
	payload := map[string]any{"text": text}
	if r.Channel != "" {
		payload["channel"] = r.Channel
	}
	return d.postJSON(ctx, r.WebhookURL, nil, payload)
}

func (d *Dispatcher) sendNtfy(ctx context.Context, r Receiver, alert Alert) error {
	base := strings.TrimRight(nonEmpty(r.ServerURL, "https://ntfy.sh"), "/")
	target := base + "/" + url.PathEscape(strings.TrimPrefix(r.Topic, "/"))
	body := alert.Summary
	if alert.Description != "" && alert.Description != alert.Summary {
		body += "\n" + alert.Description
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Title", fmt.Sprintf("[%s] %s", strings.ToUpper(nonEmpty(alert.Severity, "info")), alert.Name))
	switch strings.ToLower(alert.Severity) {
	case "critical":
		req.Header.Set("Priority", "urgent")
	case "warning":
		req.Header.Set("Priority", "high")
	default:
		req.Header.Set("Priority", "default")
	}
	if r.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	if alert.URL != "" {
		req.Header.Set("Click", alert.URL)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("ntfy returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (d *Dispatcher) sendPushover(ctx context.Context, r Receiver, alert Alert) error {
	form := url.Values{
		"token":   {r.Token},
		"user":    {r.UserKey},
		"title":   {fmt.Sprintf("[%s] %s", strings.ToUpper(nonEmpty(alert.Severity, "warning")), alert.Name)},
		"message": {nonEmpty(alert.Summary, alert.Description)},
	}
	if strings.EqualFold(alert.Severity, "critical") {
		form.Set("priority", "1")
	}
	if alert.URL != "" {
		form.Set("url", alert.URL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.pushover.net/1/messages.json", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("pushover returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func sanitizeHeaderValue(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(s))
}

func parseEmailRecipients(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		addr := sanitizeHeaderValue(p)
		if addr == "" {
			continue
		}
		out = append(out, addr)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("email receiver requires at least one recipient")
	}
	return out, nil
}

func (d *Dispatcher) sendEmail(r Receiver, alert Alert) error {
	if containsHeaderOrControlChars(r.From) || containsHeaderOrControlChars(r.To) || containsHeaderOrControlChars(r.SMTPHost) {
		return fmt.Errorf("email configuration contains invalid header characters")
	}
	recipients, err := parseEmailRecipients(r.To)
	if err != nil {
		return err
	}
	port := r.SMTPPort
	if port <= 0 {
		port = 587
	}
	addr := fmt.Sprintf("%s:%d", r.SMTPHost, port)
	var auth smtp.Auth
	if r.SMTPUsername != "" {
		auth = smtp.PlainAuth("", r.SMTPUsername, r.SMTPPassword, r.SMTPHost)
	}
	from := sanitizeHeaderValue(r.From)
	toHeader := strings.Join(recipients, ", ")
	subject := sanitizeHeaderValue(fmt.Sprintf("[Booty %s] %s", strings.ToUpper(nonEmpty(alert.Severity, "warning")), alert.Name))
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\n\n%s\n",
		from, toHeader, subject, alert.Summary, alert.Description)
	sendFn := smtp.SendMail
	if d != nil && d.SendMail != nil {
		sendFn = d.SendMail
	}
	return sendFn(addr, auth, from, recipients, []byte(msg))
}

func (d *Dispatcher) sendWebhook(ctx context.Context, r Receiver, alert Alert) error {
	return d.postJSON(ctx, r.WebhookURL, nil, alert)
}

func (d *Dispatcher) postJSON(ctx context.Context, target string, headers map[string]string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
