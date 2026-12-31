package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/fleet"
)

func TestFleetCRUDAndRollback(t *testing.T) {
	s, fk := fleetTestServer(t)
	body := `{"fleet":{"metadata":{"name":"bluefin"},"spec":{"selector":{"matchLabels":{"fleet":"bluefin"}},"template":{"spec":{"os":{"image":"img:1"}}}}}}`
	if w := fleetDo(s, "POST", "/api/fleet/fleets", body); w.Code != 201 || !strings.Contains(w.Body.String(), `"mode":"applied"`) {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/fleets", `{"fleet":{"metadata":{"name":"Bad"},"spec":{"template":{"spec":{}}}}}`); w.Code != 400 {
		t.Fatalf("invalid %d", w.Code)
	}
	upd := strings.Replace(body, "img:1", "img:2", 1)
	if w := fleetDo(s, "PUT", "/api/fleet/fleets/bluefin", upd); w.Code != 200 {
		t.Fatalf("replace %d %s", w.Code, w.Body)
	}
	w := fleetDo(s, "GET", "/api/fleet/fleets/bluefin/templateversions", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"v2"`) || !strings.Contains(w.Body.String(), `"v1"`) {
		t.Fatalf("tvs %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bluefin/rollback", `{"confirm":"nope","templateVersion":"v1"}`); w.Code != 412 {
		t.Fatalf("confirm %d", w.Code)
	}
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bluefin/rollback", `{"confirm":"bluefin","templateVersion":"v1"}`); w.Code != 200 {
		t.Fatalf("rollback %d %s", w.Code, w.Body)
	}
	if got := fk.Fleets["bluefin"].Spec.Template.OSImage(); got != "img:1" {
		t.Fatalf("image %s", got)
	}
	if w := fleetDo(s, "GET", "/api/fleet/fleets/bluefin", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"rollout"`) {
		t.Fatalf("get %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bluefin/pause", `{}`); w.Code != 501 {
		t.Fatalf("pause %d", w.Code)
	}
	if w := fleetDo(s, "POST", "/api/fleet/fleets/bluefin/resume", `{"confirm":"bluefin"}`); w.Code != 409 {
		t.Fatalf("resume %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "DELETE", "/api/fleet/fleets/bluefin?confirm=bluefin", ""); w.Code != 200 || fk.Fleets["bluefin"] != nil {
		t.Fatalf("delete %d", w.Code)
	}
}

func TestFleetGitOpsPatch(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddResourceSync("rs", "repo", "https://git.example/fleets", "/fleets", true)
	f := fleet.Fleet{}
	f.Metadata.Name, f.Metadata.Owner = "gitfleet", "ResourceSync/rs"
	f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "img:1"}}
	fk.PutFleet(f)
	w := fleetDo(s, "PUT", "/api/fleet/fleets/gitfleet", `{"fleet":{"metadata":{"name":"gitfleet"},"spec":{"template":{"spec":{"os":{"image":"img:2"}}}}}}`)
	var res fleetWriteResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if w.Code != 200 || res.Mode != "patch" || res.GitOps == nil || !strings.Contains(res.GitOps.Patch, "img:2") || res.GitOps.RepositoryURL != "https://git.example/fleets" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if fk.Fleets["gitfleet"].Spec.Template.OSImage() != "img:1" {
		t.Fatal("git-managed fleet was written")
	}
	if w := fleetDo(s, "DELETE", "/api/fleet/fleets/gitfleet?confirm=gitfleet", ""); !strings.Contains(w.Body.String(), `"mode":"patch"`) || fk.Fleets["gitfleet"] == nil {
		t.Fatalf("delete %s", w.Body)
	}
	if w := fleetDo(s, "GET", "/api/fleet/gitsources", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "git.example") {
		t.Fatalf("gitsources %d %s", w.Code, w.Body)
	}
}
