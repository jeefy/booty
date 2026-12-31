package imagelab

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
)

func TestFindFleet(t *testing.T) {
	raw := readFixture(t, "fleets-list.json")
	f, ok, err := FindFleet(raw, "bluefin")
	if err != nil || !ok {
		t.Fatalf("FindFleet = %v, %v", ok, err)
	}
	if f.OSImage != "10.77.0.1:5000/booty-lab/ws:lab" || f.ManagedBy != "" || f.Spec.Template.OSImage() != f.OSImage {
		t.Errorf("bluefin = %+v", f)
	}
	p, ok, err := FindFleet(raw, ProbeFleet)
	if err != nil || !ok || p.OSImage != Pinned(testRefs.Vuln, VulnSourceDigest) {
		t.Errorf("FindFleet(%s) = %+v, %v, %v", ProbeFleet, p, ok, err)
	}
	if _, ok, err := FindFleet(raw, "nope"); ok || err != nil {
		t.Errorf("FindFleet(nope) = %v, %v", ok, err)
	}
	// The fixture holds exactly what the server's fleetSummary carries.
	var res struct {
		Items []ListedFleet `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, b, []byte(raw))
	if _, _, err := FindFleet(`{"items":[{"metadata":{"name":"x"},"spec":{"template":{"spec":{}}},"owner":"y"}]}`, "x"); err == nil ||
		!strings.Contains(err.Error(), `unknown field "owner"`) {
		t.Errorf("FindFleet with an unknown field = %v", err)
	}
}

func TestFleetManifest(t *testing.T) {
	f, _, err := FindFleet(readFixture(t, "fleets-list.json"), "bluefin")
	if err != nil {
		t.Fatal(err)
	}
	b, err := FleetManifest(f.Fleet, testRefs.Unsigned)
	if err != nil {
		t.Fatal(err)
	}
	if f.Spec.Template.OSImage() != "10.77.0.1:5000/booty-lab/ws:lab" {
		t.Errorf("FleetManifest changed its argument: %s", f.Spec.Template.OSImage())
	}
	var m fleet.Fleet
	strictJSON(t, b, &m)
	if err := fleet.ValidateFleet(m); err != nil {
		t.Fatal(err)
	}
	if m.Spec.Template.OSImage() != testRefs.Unsigned || m.Status != nil || m.Metadata.ResourceVersion != "" ||
		m.Metadata.Annotations != nil || m.Metadata.Name != "bluefin" ||
		!reflect.DeepEqual(m.Spec.Selector, f.Spec.Selector) || !reflect.DeepEqual(m.Spec.RolloutPolicy, f.Spec.RolloutPolicy) {
		t.Errorf("FleetManifest(bluefin) = %s", b)
	}

	b, err = FleetManifest(NewProbeFleet(), testRefs.Vuln)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{
  "apiVersion": "flightctl.io/v1beta1",
  "kind": "Fleet",
  "metadata": {
    "name": "booty-lab-p8"
  },
  "spec": {
    "selector": {
      "matchLabels": {
        "booty-lab-p8": "none"
      }
    },
    "template": {
      "spec": {
        "os": {
          "image": "ttl.sh/booty-lab-0123456789abcdef-vuln:2h"
        }
      }
    }
  }
}`
	if string(b) != want {
		t.Errorf("FleetManifest(probe) =\n%s\nwant\n%s", b, want)
	}
	bad := NewProbeFleet()
	bad.Metadata.Name = "Booty_Lab"
	if _, err := FleetManifest(bad, testRefs.Vuln); err == nil || !strings.Contains(err.Error(), "RFC 1123") {
		t.Errorf("FleetManifest with a bad name = %v", err)
	}
}

func TestParseVersions(t *testing.T) {
	vs, err := ParseVersions(readFixture(t, "versions.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Version{
		{"booty-lab-p8-2", "12s", Pinned(testRefs.Signed, signedDigest)},
		{"booty-lab-p8-1", "2m", Pinned(testRefs.Vuln, VulnSourceDigest)},
	}
	if !reflect.DeepEqual(vs, want) {
		t.Errorf("ParseVersions = %+v, want %+v", vs, want)
	}
	if vs, err := ParseVersions("NAME  AGE  IMAGE\n"); err != nil || len(vs) != 0 {
		t.Errorf("ParseVersions(header only) = %v, %v", vs, err)
	}
	for _, in := range []string{"", "NAME IMAGE\nx y\n", "NAME AGE IMAGE\nx 1m\n"} {
		if _, err := ParseVersions(in); err == nil {
			t.Errorf("ParseVersions(%q) accepted", in)
		}
	}
}

func TestAudit(t *testing.T) {
	raw := readFixture(t, "audit.jsonl")
	es, err := ParseAudit(raw)
	if err != nil || len(es) != 3 {
		t.Fatalf("ParseAudit = %d entries, %v", len(es), err)
	}
	for i, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		b, err := json.Marshal(es[i])
		if err != nil {
			t.Fatal(err)
		}
		jsonEqual(t, b, []byte(line))
	}
	if _, err := ParseAudit(`{"time":"2026-12-21T19:05:40Z","who":"x"}`); err == nil || !strings.Contains(err.Error(), "audit line 1") {
		t.Errorf("ParseAudit with an unknown field = %v", err)
	}

	e, ok := FindOverride(es, ProbeFleet, testRefs.Vuln)
	if !ok || e.Event != OverrideEvent {
		t.Fatalf("FindOverride = %+v, %v", e, ok)
	}
	if _, ok := FindOverride(es, "bluefin", testRefs.Vuln); ok {
		t.Error("FindOverride found an override for bluefin")
	}
	for _, critical := range []int{3, 0} {
		if err := CheckOverride(e, "POST", "/api/fleet/fleets", critical); err != nil {
			t.Errorf("CheckOverride(critical %d) = %v", critical, err)
		}
	}
	viewer := e
	viewer.Role = auth.RoleViewer
	for _, tc := range []struct {
		e                   auth.AuditEntry
		method, route, want string
		critical            int
	}{
		{e, "POST", "/api/fleet/fleets", `want "4 vulnerabilities at or above CRITICAL"`, 4},
		{e, "POST", "/api/fleet/fleets/booty-lab-p8/rollback", "want POST /api/fleet/fleets/booty-lab-p8/rollback", 3},
		{viewer, "POST", "/api/fleet/fleets", "want a named operator or admin", 3},
	} {
		if err := CheckOverride(tc.e, tc.method, tc.route, tc.critical); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("CheckOverride = %v, want %q", err, tc.want)
		}
	}
}
