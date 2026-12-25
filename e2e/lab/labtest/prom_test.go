package labtest

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePromVector(t *testing.T) {
	got, err := parsePromVector([]byte(`{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"__name__":"booty_zfs_pool_health","pool":"tank"},"value":[1766300000.123,"1"]},
		{"metric":{"instance":"ws1"},"value":[1766300000.123,"NaN"]}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Metric["pool"] != "tank" || got[0].Value != 1 || !math.IsNaN(got[1].Value) {
		t.Fatalf("samples = %+v", got)
	}
	for body, want := range map[string]string{
		`{"status":"error","errorType":"bad_data","error":"parse error at char 3"}`:    "bad_data: parse error",
		`{"status":"success","data":{"resultType":"matrix","result":[]}}`:              `result type "matrix"`,
		`{"status":"success","data":{"resultType":"vector","result":[{"value":[1]}]}}`: "value",
		`not json`: "prometheus response",
	} {
		if _, err := parsePromVector([]byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parsePromVector(%s) = %v, want %q", body, err, want)
		}
	}
}

func TestParsePromAlerts(t *testing.T) {
	got, err := parsePromAlerts([]byte(`{"status":"success","data":{"alerts":[
		{"labels":{"alertname":"WorkstationHot","instance":"ws1","severity":"warning"},"annotations":{},"state":"firing","activeAt":"2026-12-21T10:00:00Z","value":"9.5e+01"},
		{"labels":{"alertname":"Watchdog"},"state":"firing"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "WorkstationHot" || got[0].State != "firing" || got[0].Labels["instance"] != "ws1" {
		t.Fatalf("alerts = %+v", got)
	}
	if _, err := parsePromAlerts([]byte(`{"status":"error","error":"down"}`)); err == nil {
		t.Fatal("want an error for status=error")
	}
}

func TestPromQueryGoesThroughTheServiceProxy(t *testing.T) {
	l := newTestLab(t, "")
	stdout := filepath.Join(t.TempDir(), "resp.json")
	if err := os.WriteFile(stdout, []byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"3"]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	log := useFakeTools(t, l, stdout)
	got, err := l.PromQuery(context.Background(), `up{job="node-exporter"}`)
	if err != nil || len(got) != 1 || got[0].Value != 3 {
		t.Fatalf("PromQuery = %+v, %v", got, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "/var/lib/booty/bin/k0s kubectl get --raw " +
		"'/api/v1/namespaces/monitoring/services/monitoring-kube-prometheus-prometheus:9090/proxy/api/v1/query?query=up%7Bjob%3D%22node-exporter%22%7D'\n"
	if string(data) != want {
		t.Fatalf("remote command = %q, want %q", data, want)
	}
}
