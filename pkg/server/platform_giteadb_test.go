package server

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

var migrateRE = regexp.MustCompile(`(?i)migrat`)

// newGiteaDBTestServer opens a fresh solo platform state in a temp dir and
// returns its manager and a handler serving it.
func newGiteaDBTestServer(t *testing.T) (*platform.Manager, http.Handler) {
	t.Helper()
	pm, err := platform.Open(t.TempDir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	return pm, NewHandler(Options{Platform: pm})
}

// TestPlatformConfigRejectsGiteaPostgresBeforeBootstrap: day 0 always starts
// Gitea on SQLite and nothing migrates it, so postgres is refused before
// bootstrap too (B4).
func TestPlatformConfigRejectsGiteaPostgresBeforeBootstrap(t *testing.T) {
	pm, h := newGiteaDBTestServer(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(`{"giteaDB":"postgres"}`)))
	if rec.Code != http.StatusBadRequest || !migrateRE.Match(rec.Body.Bytes()) {
		t.Fatalf("giteaDB postgres before bootstrap = %d: %s", rec.Code, rec.Body.String())
	}
	reopened, err := platform.Open(pm.Dir(), platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if db := reopened.State().GiteaDB; db != platform.GiteaDBSQLite {
		t.Fatalf("stored giteaDB = %q, want sqlite", db)
	}
}

// TestPlatformGiteaDBSQLiteEscapeBeforeBootstrap: a state an older Booty
// left on postgres can still go back to sqlite while bootstrap is pending.
func TestPlatformGiteaDBSQLiteEscapeBeforeBootstrap(t *testing.T) {
	pm, h := newGiteaDBTestServer(t)
	st := pm.State()
	st.GiteaDB = platform.GiteaDBPostgres
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/config", strings.NewReader(`{"giteaDB":"sqlite"}`)))
	if rec.Code != http.StatusOK || pm.State().GiteaDB != platform.GiteaDBSQLite {
		t.Fatalf("giteaDB sqlite while pending = %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPlatformBootstrapRefusesPendingPostgresState: bootstrap would start
// Gitea on SQLite and then let Argo CD move it to an empty Postgres, so a
// postgres state that has never bootstrapped is refused (D-B4).
func TestPlatformBootstrapRefusesPendingPostgresState(t *testing.T) {
	pm, h := newGiteaDBTestServer(t)
	st := pm.State()
	st.GiteaDB = platform.GiteaDBPostgres
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	if err := pm.Save(st); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/platform/bootstrap", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusConflict || !migrateRE.MatchString(body) || !strings.Contains(body, "--gitea-db sqlite") {
		t.Fatalf("bootstrap of a pending postgres state = %d: %s", rec.Code, body)
	}
	if ph := pm.State().Bootstrap.Phase; ph != "pending" {
		t.Fatalf("phase = %q after a refused bootstrap, want pending", ph)
	}
}
