package bootstrap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/monitor"
)

func TestAPIDo(t *testing.T) {
	active, silences := fixture(t, "alerts-active.json"), fixture(t, "silences.json")
	// The fixtures match Booty's response types field for field
	// (pkg/server/alerts.go:107-198).
	var a struct {
		Alerts []alerts.Alert `json:"alerts"`
	}
	strict(t, active, &a)
	var s struct {
		Silences []monitor.Silence `json:"silences"`
	}
	strict(t, silences, &s)

	var gotBody, gotType, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.Method + " " + r.URL.Path {
		case "GET /alerts/active":
			_, _ = w.Write(active)
		case "POST /alerts/silences":
			b, _ := io.ReadAll(r.Body)
			gotBody, gotType = string(b), r.Header.Get("Content-Type")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(s.Silences[0])
		default:
			http.Error(w, `{"error":"nope"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	api := API{Base: srv.URL, Client: srv.Client(), Header: http.Header{"Authorization": {"token t0k"}}}
	ctx := context.Background()

	var got struct {
		Alerts []alerts.Alert `json:"alerts"`
	}
	if err := api.Do(ctx, http.MethodGet, "/alerts/active", nil, http.StatusOK, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Alerts) != 2 || got.Alerts[0].Name != "Watchdog" || !got.Alerts[0].Silenced {
		t.Errorf("alerts = %+v", got.Alerts)
	}
	if gotAuth != "token t0k" {
		t.Errorf("Authorization = %q", gotAuth)
	}

	var sil monitor.Silence
	in := map[string]string{"alertName": "Watchdog", "duration": "10m"}
	if err := api.Do(ctx, http.MethodPost, "/alerts/silences", in, http.StatusCreated, &sil); err != nil {
		t.Fatal(err)
	}
	if sil.ID != s.Silences[0].ID || gotType != "application/json" || gotBody != `{"alertName":"Watchdog","duration":"10m"}` {
		t.Errorf("silence %q, body %q, content type %q", sil.ID, gotBody, gotType)
	}

	err := api.Do(ctx, http.MethodDelete, "/alerts/silences/x", nil, http.StatusOK, nil)
	if err == nil || !strings.Contains(err.Error(), "DELETE "+srv.URL+"/alerts/silences/x: 404 Not Found, want 200") || !strings.Contains(err.Error(), "nope") {
		t.Errorf("404 = %v", err)
	}
	var n int
	if err := api.Do(ctx, http.MethodGet, "/alerts/active", nil, http.StatusOK, &n); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("wrong shape = %v", err)
	}
}
