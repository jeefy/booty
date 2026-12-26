package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/catalog"
	"github.com/jeefy/booty/pkg/monitor"
	"github.com/jeefy/booty/pkg/platform"
)

func TestAppsAndAlertsHTTPAPI(t *testing.T) {
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	cm, err := catalog.Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	am, err := alerts.Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	mon := monitor.New(pm, am, nil)

	h := NewHandler(Options{
		NotifyToken: "nt",
		Platform:    pm,
		Catalog:     cm,
		Alerts:      am,
		Monitor:     mon,
	})

	// 1. List curated catalog.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/apps/catalog", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /apps/catalog = %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Install curated preset (homepage).
	body := bytes.NewBufferString(`{"presetId":"homepage","expose":true}`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/apps", body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /apps = %d: %s", rec.Code, rec.Body.String())
	}

	// 3. List installed apps.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/apps", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"homepage"`)) {
		t.Fatalf("GET /apps = %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Add & list custom Helm repo.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/apps/repos", bytes.NewBufferString(`{"name":"bitnami","url":"oci://registry-1.docker.io/bitnamicharts"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /apps/repos = %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Add Discord receiver, verify redacted on GET, send notify alert, create silence.
	hookHit := false
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hookHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hookSrv.Close()

	recBody, _ := json.Marshal(alerts.Receiver{
		Name:       "Discord Alerts",
		Type:       alerts.TypeDiscord,
		Enabled:    true,
		WebhookURL: hookSrv.URL + "/secret-webhook",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alerts/receivers", bytes.NewReader(recBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /alerts/receivers = %d: %s", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("secret-webhook")) {
		t.Fatalf("webhook secret leaked in POST response: %s", rec.Body.String())
	}

	for _, hdr := range []string{"", "Bearer wrong"} {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/alerts/notify", bytes.NewBufferString(`{"name":"TestEvent","severity":"warning","summary":"hello"}`))
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || hookHit {
			t.Fatalf("notify with %q = %d, hookHit=%v", hdr, rec.Code, hookHit)
		}
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/alerts/notify", bytes.NewBufferString(`{"name":"TestEvent","severity":"warning","summary":"hello"}`))
	req.Header.Set("Authorization", "Bearer nt")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || !hookHit {
		t.Fatalf("POST /alerts/notify = %d, hookHit=%v", rec.Code, hookHit)
	}

	// 6. Toggle monitoring profile via POST /platform/config.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(`{"monitoring":"prometheus"}`)))
	if rec.Code != http.StatusOK || pm.State().Monitoring != platform.MonitoringPrometheus {
		t.Fatalf("POST /platform/config = %d, monitoring=%s", rec.Code, pm.State().Monitoring)
	}

	// Unknown fields are rejected, not silently dropped.
	for _, body := range []string{`{"monitring":"lite"}`, `{"addons":{"kured":{"enable":true}}}`} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(body)))
		if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("unknown field")) {
			t.Fatalf("POST /platform/config %s = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	if pm.State().Monitoring != platform.MonitoringPrometheus {
		t.Fatal("rejected request changed state")
	}

	// giteaDB: nothing migrates Gitea's SQLite data, so postgres is refused
	// before bootstrap too (B4), and a state an older Booty left on postgres
	// is fixed once bootstrap has started.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(`{"giteaDB":"postgres"}`)))
	if rec.Code != http.StatusBadRequest || pm.State().GiteaDB != platform.GiteaDBSQLite {
		t.Fatalf("giteaDB postgres before bootstrap = %d: %s", rec.Code, rec.Body.String())
	}
	legacy := pm.State()
	legacy.GiteaDB = platform.GiteaDBPostgres
	legacy.Bootstrap.Phase = "ready"
	if err := pm.Save(legacy); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(`{"giteaDB":"sqlite"}`)))
	if rec.Code == http.StatusOK || pm.State().GiteaDB != platform.GiteaDBPostgres {
		t.Fatalf("giteaDB after bootstrap = %d: %s", rec.Code, rec.Body.String())
	}
	legacy.GiteaDB = platform.GiteaDBSQLite
	legacy.Bootstrap.Phase = "pending"
	if err := pm.Save(legacy); err != nil {
		t.Fatal(err)
	}

	// Storage addon: invalid dataset names are rejected, valid ones saved.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(`{"addons":{"storage":{"enabled":true,"parentDataset":"tank/a@b"}}}`)))
	if rec.Code != http.StatusBadRequest || pm.State().Addons.Storage.Enabled {
		t.Fatalf("bad storage config = %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", bytes.NewBufferString(`{"addons":{"storage":{"enabled":true,"parentDataset":" tank/k8s ","zvol":true,"defaultClass":"zvol","reclaimPolicy":""}}}`)))
	if sc := pm.State().Addons.Storage; rec.Code != http.StatusOK || !sc.Enabled || sc.ParentDataset != "tank/k8s" || !sc.Zvol || sc.DefaultClass != platform.StorageDefaultZvol || sc.ReclaimPolicy != platform.StorageReclaimDelete {
		t.Fatalf("storage config = %d %+v: %s", rec.Code, sc, rec.Body.String())
	}
}
