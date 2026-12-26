package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/monitor"
)

// alertmanagerProxyPath reaches kube-prometheus-stack's Alertmanager through
// the API server service proxy, so host-network Booty needs no extra route.
const alertmanagerProxyPath = "/api/v1/namespaces/monitoring/services/alertmanager-operated:9093/proxy/api/v2"

type amDoer func(ctx context.Context, method, path string, body []byte, contentType ...string) (*http.Response, error)

type alertmanagerClient struct{ do amDoer }

func (c alertmanagerClient) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	resp, err := c.do(ctx, method, alertmanagerProxyPath+path, body, "application/json")
	if err != nil {
		return fmt.Errorf("alertmanager %s %s: %w", method, path, err)
	}
	defer kubeadm.CloseBody(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("alertmanager %s %s: %w", method, path, kubeadm.StatusFromResponse(resp))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

type amAlert struct {
	Fingerprint  string            `json:"fingerprint"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Status       struct {
		State      string   `json:"state"`
		SilencedBy []string `json:"silencedBy"`
	} `json:"status"`
}

func (c alertmanagerClient) Alerts(ctx context.Context) ([]alerts.Alert, error) {
	var raw []amAlert
	if err := c.call(ctx, http.MethodGet, "/alerts?active=true&silenced=true&inhibited=false", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]alerts.Alert, 0, len(raw))
	for _, a := range raw {
		summary := a.Annotations["summary"]
		if summary == "" {
			summary = a.Annotations["message"]
		}
		out = append(out, alerts.Alert{
			Fingerprint: a.Fingerprint,
			Name:        a.Labels["alertname"],
			Severity:    a.Labels["severity"],
			State:       "firing",
			Summary:     summary,
			Description: a.Annotations["description"],
			Source:      "prometheus",
			Labels:      a.Labels,
			URL:         a.GeneratorURL,
			StartsAt:    a.StartsAt,
			Silenced:    a.Status.State == "suppressed" && len(a.Status.SilencedBy) > 0,
		})
	}
	return out, nil
}

type amMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

type amSilence struct {
	ID        string      `json:"id,omitempty"`
	Matchers  []amMatcher `json:"matchers"`
	StartsAt  time.Time   `json:"startsAt"`
	EndsAt    time.Time   `json:"endsAt"`
	CreatedBy string      `json:"createdBy"`
	Comment   string      `json:"comment"`
	Status    *struct {
		State string `json:"state"`
	} `json:"status,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

func toSilence(s amSilence) monitor.Silence {
	out := monitor.Silence{ID: s.ID, Comment: s.Comment, CreatedAt: s.StartsAt, EndsAt: s.EndsAt, AlertName: "*"}
	for _, m := range s.Matchers {
		if m.Name == "alertname" && !m.IsRegex {
			out.AlertName = m.Value
		} else if out.Matcher == "" {
			out.Matcher = m.Name + "=" + m.Value
		}
	}
	return out
}

func (c alertmanagerClient) Silences(ctx context.Context) ([]monitor.Silence, error) {
	var raw []amSilence
	if err := c.call(ctx, http.MethodGet, "/silences", nil, &raw); err != nil {
		return nil, err
	}
	out := []monitor.Silence{}
	for _, s := range raw {
		if s.Status != nil && s.Status.State != "active" {
			continue
		}
		out = append(out, toSilence(s))
	}
	return out, nil
}

// CreateSilence silences alertName ("" or "*" = everything). matcher is an
// optional "label=value" pair.
func (c alertmanagerClient) CreateSilence(ctx context.Context, alertName, matcher, comment string, dur time.Duration, now time.Time) (monitor.Silence, error) {
	var ms []amMatcher
	if alertName == "" || alertName == "*" {
		ms = append(ms, amMatcher{Name: "alertname", Value: ".+", IsRegex: true, IsEqual: true})
	} else {
		ms = append(ms, amMatcher{Name: "alertname", Value: alertName, IsEqual: true})
	}
	if matcher != "" {
		name, value, ok := cutEq(matcher)
		if !ok {
			return monitor.Silence{}, fmt.Errorf("matcher must be label=value, got %q", matcher)
		}
		ms = append(ms, amMatcher{Name: name, Value: value, IsEqual: true})
	}
	if comment == "" {
		comment = "silenced from Booty"
	}
	sil := amSilence{Matchers: ms, StartsAt: now, EndsAt: now.Add(dur), CreatedBy: "booty", Comment: comment}
	var resp struct {
		SilenceID string `json:"silenceID"`
	}
	if err := c.call(ctx, http.MethodPost, "/silences", sil, &resp); err != nil {
		return monitor.Silence{}, err
	}
	sil.ID = resp.SilenceID
	return toSilence(sil), nil
}

func (c alertmanagerClient) DeleteSilence(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/silence/"+url.PathEscape(id), nil, nil)
}

func cutEq(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '=' {
			return s[:i], s[i+1:], i > 0
		}
	}
	return "", "", false
}
