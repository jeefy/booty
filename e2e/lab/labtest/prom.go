package labtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
)

// promProxy is Prometheus as kube-prometheus-stack deploys it, reached through
// the API server's service proxy (pkg/server/fleet_health.go prometheusProxyPath).
const promProxy = "/api/v1/namespaces/monitoring/services/monitoring-kube-prometheus-prometheus:9090/proxy"

// PromSample is one element of an instant vector.
type PromSample struct {
	Metric map[string]string `json:"metric"`
	Value  float64           `json:"value"`
}

// PromAlert is one active alert from /api/v1/alerts.
type PromAlert struct {
	Name   string
	State  string
	Labels map[string]string
}

// PromQuery runs an instant query on node1 through `k0s kubectl get --raw`.
func (l *Lab) PromQuery(ctx context.Context, query string) ([]PromSample, error) {
	out, err := l.Node1.Kubectl(ctx, "get", "--raw", promProxy+"/api/v1/query?"+url.Values{"query": {query}}.Encode())
	if err != nil {
		return nil, err
	}
	return parsePromVector([]byte(out))
}

// PromAlerts lists pending and firing alerts.
func (l *Lab) PromAlerts(ctx context.Context) ([]PromAlert, error) {
	out, err := l.Node1.Kubectl(ctx, "get", "--raw", promProxy+"/api/v1/alerts")
	if err != nil {
		return nil, err
	}
	return parsePromAlerts([]byte(out))
}

type promEnvelope struct {
	Status    string          `json:"status"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
	Data      json.RawMessage `json:"data"`
}

func decodePromData(body []byte, data any) error {
	var env promEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("prometheus response: %w", err)
	}
	if env.Status != "success" {
		return fmt.Errorf("prometheus: %s: %s", env.ErrorType, env.Error)
	}
	if err := json.Unmarshal(env.Data, data); err != nil {
		return fmt.Errorf("prometheus data: %w", err)
	}
	return nil
}

func parsePromVector(body []byte) ([]PromSample, error) {
	var data struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []json.RawMessage `json:"value"`
		} `json:"result"`
	}
	if err := decodePromData(body, &data); err != nil {
		return nil, err
	}
	if data.ResultType != "vector" {
		return nil, fmt.Errorf("prometheus: result type %q, want vector", data.ResultType)
	}
	out := make([]PromSample, 0, len(data.Result))
	for _, r := range data.Result {
		if len(r.Value) != 2 {
			return nil, fmt.Errorf("prometheus: sample %v: value has %d fields, want 2", r.Metric, len(r.Value))
		}
		var s string
		if err := json.Unmarshal(r.Value[1], &s); err != nil {
			return nil, fmt.Errorf("prometheus: sample %v: %w", r.Metric, err)
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("prometheus: sample %v: %w", r.Metric, err)
		}
		out = append(out, PromSample{Metric: r.Metric, Value: v})
	}
	return out, nil
}

func parsePromAlerts(body []byte) ([]PromAlert, error) {
	var data struct {
		Alerts []struct {
			Labels map[string]string `json:"labels"`
			State  string            `json:"state"`
		} `json:"alerts"`
	}
	if err := decodePromData(body, &data); err != nil {
		return nil, err
	}
	out := make([]PromAlert, 0, len(data.Alerts))
	for _, a := range data.Alerts {
		out = append(out, PromAlert{Name: a.Labels["alertname"], State: a.State, Labels: a.Labels})
	}
	return out, nil
}
