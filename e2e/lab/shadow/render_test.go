package shadow

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/hardware"
)

const dataFixture = "../testdata/shadow/datadir"

// The synthetic data dir must hold a hardware.json Booty itself would
// load: a JSON object of MAC to hardware.Host (pkg/hardware/mac.go reload).
func TestHardwareFixtureStrict(t *testing.T) {
	data, err := os.ReadFile(dataFixture + "/hardware.json")
	if err != nil {
		t.Fatal(err)
	}
	var hosts map[string]*hardware.Host
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&hosts); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 4 {
		t.Fatalf("hosts = %d", len(hosts))
	}
}

func TestMACs(t *testing.T) {
	data, err := os.ReadFile(dataFixture + "/hardware.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := MACs(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aa:bb:cc:00:00:01", "aa:bb:cc:00:00:02", "aa:bb:cc:00:00:03"}
	if !slices.Equal(got, want) {
		t.Fatalf("MACs = %v, want %v", got, want)
	}
	if _, err := MACs([]byte(`[]`)); err == nil {
		t.Fatal("MACs accepted a JSON list")
	}
}

func TestRenderRequests(t *testing.T) {
	got := RenderRequests([]string{"aa:bb:cc:00:00:01"})
	want := []string{
		"/booty.ipxe?mac=aa:bb:cc:00:00:01",
		"/ignition.json?mac=aa:bb:cc:00:00:01",
		"/update-check?mac=aa:bb:cc:00:00:01",
		"/version.txt", "/version.json", "/info",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RenderRequests = %v", got)
	}
}

func TestCompareRender(t *testing.T) {
	a := &Allow{Renders: []AllowRender{{Path: "/info", IgnoreJSON: []string{"booty.version", "booty.timestamp", "syncErrors.*.at"}, Reason: "r"}}}
	if err := a.compile(); err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile("../testdata/shadow/info-v1.1.0.json")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := os.ReadFile("../testdata/shadow/info-pr.json")
	if err != nil {
		t.Fatal(err)
	}
	js := func(b []byte) Response { return Response{Status: 200, ContentType: "application/json", Body: b} }

	// Captured from v1.1.0 and #104: only the allowed fields differ.
	if d := a.CompareRender("/info", js(base), js(pr)); d != "" {
		t.Fatalf("captured /info differs: %s", d)
	}
	// The allow entry is per path; the query string does not matter.
	if d := a.CompareRender("/info?x=1", js(base), js(pr)); d != "" {
		t.Fatalf("/info?x=1: %s", d)
	}
	// The same bodies at a path without an entry differ.
	if d := a.CompareRender("/version.json", js(base), js(pr)); !strings.Contains(d, "booty.timestamp") {
		t.Fatalf("/version.json: %q", d)
	}
	// A field outside the allow-list is reported by its path.
	changed := bytes.Replace(pr, []byte(`"hosts":3`), []byte(`"hosts":4`), 1)
	if d := a.CompareRender("/info", js(base), js(changed)); !strings.Contains(d, "fleet.hosts") {
		t.Fatalf("fleet.hosts change: %q", d)
	}
	// An array element is reported by its index.
	changed = bytes.Replace(pr, []byte(`"trusted":["microsoft"]`), []byte(`"trusted":["other"]`), 1)
	if d := a.CompareRender("/info", js(base), js(changed)); !strings.Contains(d, "secureBoot.trusted.0") {
		t.Fatalf("array change: %q", d)
	}

	text := func(s string) Response {
		return Response{Status: 200, ContentType: "text/plain; charset=utf-8", Body: []byte(s)}
	}
	if d := a.CompareRender("/booty.ipxe?mac=m", text("#!ipxe\n"), text("#!ipxe\n")); d != "" {
		t.Fatalf("same text: %s", d)
	}
	for name, tc := range map[string][2]Response{
		"body":   {text("#!ipxe\nchain a\n"), text("#!ipxe\nchain b\n")},
		"status": {text("x"), {Status: 404, ContentType: "text/plain; charset=utf-8", Body: []byte("x")}},
		"type":   {text("{}"), js([]byte("{}"))},
	} {
		if d := a.CompareRender("/booty.ipxe?mac=m", tc[0], tc[1]); d == "" {
			t.Errorf("%s difference not reported", name)
		}
	}
}
