package renovate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNotifyAndHistorySendToken(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"samples":[]}`))
	}))
	defer srv.Close()
	if err := sendNotification(context.Background(), nil, srv.URL+"/alerts/notify", "tok", NotifyAlert{Name: "x"}); err != nil {
		t.Fatal(err)
	}
	b := &BootyLiteBackend{BaseURL: srv.URL, Token: "tok"}
	_, _ = b.AppHistory(context.Background(), "app", time.Minute)
	if len(got) != 2 || got[0] != "/alerts/notify Bearer tok" || got[1] != "/monitor/apps/app/history Bearer tok" {
		t.Fatalf("%q", got)
	}
}
