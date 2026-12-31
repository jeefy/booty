package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAlertmanagerClient(t *testing.T) {
	var posted map[string]any
	var deleted string
	c := alertmanagerClient{do: func(_ context.Context, method, path string, body []byte, _ ...string) (*http.Response, error) {
		resp := func(s string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s))}, nil
		}
		switch {
		case method == "GET" && strings.Contains(path, "/alerts"):
			return resp(`[{"fingerprint":"f1","labels":{"alertname":"NodeDown","severity":"critical"},"annotations":{"summary":"node gone"},"status":{"state":"suppressed","silencedBy":["s1"]}}]`)
		case method == "POST":
			_ = json.Unmarshal(body, &posted)
			return resp(`{"silenceID":"s9"}`)
		case method == "DELETE":
			deleted = path
			return resp(``)
		}
		return resp(`[{"id":"s1","matchers":[{"name":"alertname","value":"NodeDown","isEqual":true}],"status":{"state":"active"}},{"id":"s2","matchers":[],"status":{"state":"expired"}}]`)
	}}
	ctx := context.Background()
	as, err := c.Alerts(ctx)
	if err != nil || len(as) != 1 || as[0].Name != "NodeDown" || !as[0].Silenced || as[0].Source != "prometheus" {
		t.Fatalf("alerts = %+v, %v", as, err)
	}
	sils, err := c.Silences(ctx)
	if err != nil || len(sils) != 1 || sils[0].AlertName != "NodeDown" {
		t.Fatalf("silences = %+v, %v", sils, err)
	}
	sil, err := c.CreateSilence(ctx, "NodeDown", "node=n1", "", time.Hour, time.Now())
	if err != nil || sil.ID != "s9" || len(posted["matchers"].([]any)) != 2 {
		t.Fatalf("create = %+v, %v, %v", sil, err, posted)
	}
	if _, err := c.CreateSilence(ctx, "", "bad", "", time.Hour, time.Now()); err == nil {
		t.Fatal("bad matcher accepted")
	}
	if err := c.DeleteSilence(ctx, "s1"); err != nil || !strings.HasSuffix(deleted, "/silence/s1") {
		t.Fatalf("delete %q %v", deleted, err)
	}
}
