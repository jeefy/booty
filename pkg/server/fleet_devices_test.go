package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
)

func TestFleetDeviceResumeAndDecommission(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Devices["ws1"].Metadata.Annotations = map[string]string{fleet.AnnotationConflictPaused: "true"}

	if w := fleetDo(s, "POST", "/api/fleet/devices/ws1/resume", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"resumed":1`) {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	if w := fleetDo(s, "POST", "/api/fleet/devices/ws1/decommission", `{"target":"FactoryReset"}`); w.Code != 412 {
		t.Fatalf("no confirm: %d", w.Code)
	}
	if w := fleetDo(s, "POST", "/api/fleet/devices/ws1/decommission", `{"target":"Terminal","confirm":"ws1"}`); w.Code != 400 {
		t.Fatalf("bad target: %d", w.Code)
	}
	if w := fleetDo(s, "POST", "/api/fleet/devices/ws1/decommission", `{"target":"FactoryReset","confirm":"ws2"}`); w.Code != 412 {
		t.Fatalf("wrong confirm: %d", w.Code)
	}
	if len(fk.Decommissions) != 0 {
		t.Fatal("decommissioned without confirmation")
	}
	if w := fleetDo(s, "POST", "/api/fleet/devices/ws1/decommission", `{"confirm":"ws1"}`); w.Code != 200 || fk.Decommissions["ws1"] != "Unenroll" {
		t.Fatalf("decommission: %d %s %v", w.Code, w.Body, fk.Decommissions)
	}
	if w := fleetDo(s, "POST", "/api/fleet/devices/nope/decommission", `{"confirm":"nope"}`); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
}

func TestFleetDeviceRenderedDrift(t *testing.T) {
	s, fk := fleetTestServer(t)
	fk.AddFleet("bluefin", map[string]string{"os": "bluefin"})
	f := *fk.Fleets["bluefin"]
	f.Spec.Template.Spec = map[string]any{"os": map[string]any{"image": "quay.io/bluefin:{{ .metadata.labels.stream }}"}}
	f.Metadata.Generation, f.Metadata.Annotations = 2, nil
	fk.PutFleet(f) // v2
	fk.AddDevice("ws1", map[string]string{"os": "bluefin", "stream": "41"}, "Online", time.Now())
	fk.SetDeviceOwner("ws1", "Fleet/bluefin", map[string]string{fleet.AnnotationRenderedTemplateVersion: "v1", fleet.AnnotationRenderedVersion: "7"})
	fk.Rendered["ws1"] = json.RawMessage(`{"os":{"image":"quay.io/bluefin:41"}}`)

	w := fleetDo(s, "GET", "/api/fleet/devices/ws1/rendered", "")
	if w.Code != 200 {
		t.Fatalf("rendered: %d %s", w.Code, w.Body)
	}
	var v fleetRenderedView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v.Fleet != "bluefin" || v.Base != "templateVersion" || v.TemplateVersion != "v1" || v.RenderedVersion != "7" {
		t.Fatalf("view %+v", v)
	}
	if v.FleetTemplateVersion == "" || v.FleetTemplateVersion == "v1" || !v.Outdated {
		t.Fatalf("outdated not detected: %+v", v)
	}
	if len(v.Diff) != 1 || v.Diff[0].Path != "/os" || v.Diff[0].Op != "added" {
		t.Fatalf("diff vs v1 (empty template): %+v", v.Diff)
	}

	fk.SetDeviceOwner("ws1", "Fleet/bluefin", map[string]string{fleet.AnnotationRenderedTemplateVersion: v.FleetTemplateVersion})
	w = fleetDo(s, "GET", "/api/fleet/devices/ws1/rendered", "")
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v.Outdated || len(v.Diff) != 1 || v.Diff[0].Path != "/os/image" || !v.Diff[0].Parameterized {
		t.Fatalf("diff vs current: %+v", v)
	}

	fk.AddDevice("solo", nil, "Online", time.Now())
	w = fleetDo(s, "GET", "/api/fleet/devices/solo/rendered", "")
	v = fleetRenderedView{}
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if w.Code != 200 || v.Base != "deviceSpec" || v.Fleet != "" {
		t.Fatalf("solo: %d %+v", w.Code, v)
	}
}
