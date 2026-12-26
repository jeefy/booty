package fleetlab

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/pkg/fleet"
)

const bundleID = "0123456789abcdef0123456789abcdef"

func TestParseInstall(t *testing.T) {
	for _, base := range []string{"http://10.77.0.11:8080", "https://booty.lab.booty.test"} {
		// pkg/server/fleet_api.go formats the command like this.
		cmd := fmt.Sprintf("curl -fsSL %s/fleet/bundle/%s | sudo sh", base, bundleID)
		link, err := ParseInstall(cmd + "\n")
		if err != nil || link != base+"/fleet/bundle/"+bundleID {
			t.Errorf("ParseInstall(%q) = %q, %v", cmd, link, err)
		}
	}
	for _, bad := range []string{
		"curl -fsSL http://192.168.0.10:8080/fleet/bundle/" + bundleID + " | sudo sh",
		"curl -fsSL http://127.0.0.1:8080/fleet/bundle/" + bundleID + " | sudo sh",
		"curl -fsSL https://booty.example.com/fleet/bundle/" + bundleID + " | sudo sh",
		"curl -fsSL http://10.77.0.11:8080/fleet/bundle/" + bundleID[:30] + " | sudo sh",
		"curl -fsSL http://10.77.0.11:8080/fleet/bundle/" + bundleID + " | sh",
		"wget -qO- http://10.77.0.11:8080/fleet/bundle/" + bundleID + " | sudo sh",
	} {
		_, err := ParseInstall(bad)
		if err == nil {
			t.Errorf("ParseInstall(%q) succeeded", bad)
			continue
		}
		if strings.Contains(err.Error(), bundleID[:30]) {
			t.Errorf("ParseInstall error echoes the bundle id: %v", err)
		}
	}
}

// agentYAML is an agent config shaped like pkg/fleet/enroll.go writes it.
func agentYAML(t *testing.T, server string, labels map[string]string, key string) string {
	t.Helper()
	c := map[string]any{
		"enrollment-service": map[string]any{
			"service":                map[string]any{"server": server, "certificate-authority-data": "Q0E="},
			"authentication":         map[string]any{"client-certificate-data": "Q0VSVA==", "client-key-data": key},
			"enrollment-ui-endpoint": "https://ui.fleet.lab.booty.test",
		},
		"default-labels": labels,
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const agentServer = "https://agent-api.fleet.lab.booty.test"

var ws1Labels = map[string]string{"site": "home", HostLabel: "ws1"}

func TestCheckIgnition(t *testing.T) {
	snippet, err := (&fleet.Bundle{ConfigYAML: agentYAML(t, agentServer, ws1Labels, "S0VZ")}).IgnitionSnippet()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckIgnition(snippet, ws1Labels); err != nil {
		t.Errorf("CheckIgnition: %v", err)
	}
	if err := CheckIgnition(snippet, map[string]string{"site": "home"}); err == nil || !strings.Contains(err.Error(), "default-labels") {
		t.Errorf("CheckIgnition(other labels) = %v", err)
	}
	for name, cfg := range map[string]string{
		"outside": agentYAML(t, "https://agent-api.example.com", ws1Labels, "S0VZ"),
		"http":    agentYAML(t, "http://agent-api.fleet.lab.booty.test", ws1Labels, "S0VZ"),
		"no key":  agentYAML(t, agentServer, ws1Labels, ""),
	} {
		s, err := (&fleet.Bundle{ConfigYAML: cfg}).IgnitionSnippet()
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckIgnition(s, ws1Labels); err == nil {
			t.Errorf("%s: CheckIgnition succeeded", name)
		}
	}
	if err := CheckIgnition(strings.Replace(snippet, `"3.4.0"`, `"3.3.0"`, 1), ws1Labels); err == nil {
		t.Error("CheckIgnition accepted Ignition 3.3.0")
	}
	if err := CheckIgnition(strings.Replace(snippet, `"enabled": true`, `"enabled": false`, 1), ws1Labels); err == nil {
		t.Error("CheckIgnition accepted a disabled unit")
	}
	if err := CheckIgnition(strings.Replace(snippet, `"mode": 384`, `"mode": 420`, 1), ws1Labels); err == nil {
		t.Error("CheckIgnition accepted mode 0644")
	}
}

func TestCheckShell(t *testing.T) {
	secret := base64.StdEncoding.EncodeToString([]byte("PRIVATE KEY"))
	// bootyctl prints the command and a newline.
	sh := (&fleet.Bundle{ConfigYAML: agentYAML(t, agentServer, ws1Labels, secret)}).ShellCommand() + "\n"
	if err := CheckShell(sh, ws1Labels); err != nil {
		t.Errorf("CheckShell: %v", err)
	}
	err := CheckShell(sh, map[string]string{HostLabel: "ws2"})
	if err == nil {
		t.Fatal("CheckShell accepted other labels")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("CheckShell error echoes the key: %v", err)
	}
	for _, bad := range []string{strings.Replace(sh, "sudo install", "install", 1), strings.Replace(sh, "\nBOOTY_FLIGHTCTL_EOF", "\nEOF", 1), "echo hi\n"} {
		if err := CheckShell(bad, ws1Labels); err == nil {
			t.Errorf("CheckShell(%.40q) succeeded", bad)
		}
	}
}

func TestZbarArgs(t *testing.T) {
	args, err := ZbarArgs("docker.io/demisto/qrcode:1@sha256:00", "/tmp/qr", "ws1.png")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, " ")
	for _, want := range []string{"run --rm --network=none", "-v /tmp/qr:/qr:ro,Z", "--entrypoint python3 docker.io/demisto/qrcode:1@sha256:00 -I -c", `cv2.imread("/qr/ws1.png")`} {
		if !strings.Contains(got, want) {
			t.Errorf("ZbarArgs = %s, want %q in it", got, want)
		}
	}
	for _, bad := range []string{"../ws1.png", `a"b.png`, ""} {
		if _, err := ZbarArgs("img", "/tmp/qr", bad); err == nil {
			t.Errorf("ZbarArgs(%q) succeeded", bad)
		}
	}
}

func TestEnrollmentRequests(t *testing.T) {
	raw := []byte(`{"items":[
{"metadata":{"name":"aa","creationTimestamp":"2026-12-21T10:00:00Z"},"spec":{"csr":"x","labels":{"lab-host":"ws2"}},"status":{"conditions":[],"approval":{"approved":false}},"state":"Denied"},
{"metadata":{"name":"bb","creationTimestamp":"2026-12-21T11:00:00Z"},"spec":{"csr":"x","labels":{"lab-host":"ws2"}},"state":"Pending"},
{"metadata":{"name":"cc","creationTimestamp":"2026-12-21T09:00:00Z"},"spec":{"csr":"x","labels":{"lab-host":"ws1"}},"state":"Pending"}]}`)
	ers, err := ParseERs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := FindER(ers, HostLabel, "ws2"); !ok || e.Metadata.Name != "bb" || e.State != "Pending" {
		t.Errorf("FindER(ws2) = %s %s %v, want bb Pending", e.Metadata.Name, e.State, ok)
	}
	if e, ok := FindER(ers, HostLabel, "ws2", "bb"); !ok || e.Metadata.Name != "aa" || e.State != "Denied" {
		t.Errorf("FindER(ws2, skip bb) = %s %s %v, want aa Denied", e.Metadata.Name, e.State, ok)
	}
	if _, ok := FindER(ers, HostLabel, "ws3"); ok {
		t.Error("FindER found ws3")
	}
	if _, err := ParseERs([]byte(`[]`)); err == nil {
		t.Error("ParseERs accepted a bare list")
	}
}

func TestDevices(t *testing.T) {
	raw := []byte(`{"items":[{"apiVersion":"flightctl.io/v1beta1","kind":"Device","metadata":{"name":"d1","owner":"Fleet/bluefin",
"labels":{"fleet":"bluefin","ring":"canary","site":"home","lab-host":"ws1"}},
"status":{"conditions":[],"summary":{"status":"Online"},"updated":{"status":"UpToDate"},"applicationsSummary":{"status":"Healthy"},
"os":{"image":"x"},"lifecycle":{"status":"Enrolled"},"integrity":{"status":"Verified","tpm":{"status":"Verified"}}}},
{"metadata":{"name":"d2","labels":{"lab-host":"ws2"}},"status":{"lifecycle":{"status":"Decommissioned"}}}]}`)
	ds, err := ParseDevices(raw)
	if err != nil {
		t.Fatal(err)
	}
	d1, ok := FindDevice(ds, "d1")
	if !ok {
		t.Fatal("FindDevice(d1) found nothing")
	}
	if m := MissingLabels(d1, map[string]string{"fleet": "bluefin", "ring": "canary", "site": "home"}); len(m) != 0 {
		t.Errorf("MissingLabels = %v", m)
	}
	if m := MissingLabels(d1, map[string]string{"ring": "stable", "gpu": "nvidia"}); strings.Join(m, ",") != "gpu=nvidia,ring=stable" {
		t.Errorf("MissingLabels = %v, want gpu=nvidia,ring=stable", m)
	}
	if got := string(Integrity(d1)); got != `{"status":"Verified","tpm":{"status":"Verified"}}` {
		t.Errorf("Integrity = %s", got)
	}
	d2, _ := FindDevice(ds, "d2")
	if Decommissioned(d1) || !Decommissioned(d2) || Integrity(d2) != nil {
		t.Errorf("Decommissioned(d1, d2) = %v, %v; Integrity(d2) = %s", Decommissioned(d1), Decommissioned(d2), Integrity(d2))
	}
	if _, ok := FindDevice(ds, "d3"); ok {
		t.Error("FindDevice found d3")
	}
}

func TestBootc(t *testing.T) {
	raw := []byte(`{"apiVersion":"org.containers.bootc/v1","kind":"BootcHost","metadata":{"name":"host"},
"spec":{"image":{"image":"10.77.0.1:5000/booty-lab-ws:v2","transport":"registry"}},
"status":{"staged":null,"booted":{"image":{"image":{"image":"10.77.0.1:5000/booty-lab-ws:v2","transport":"registry"},
"version":"43","timestamp":null,"imageDigest":"sha256:1111"},"pinned":false},"rollback":null,"type":"bootcHost"}}`)
	b, err := ParseBootc(raw)
	if err != nil {
		t.Fatal(err)
	}
	if b != (Booted{Image: infra.WSImage("v2"), Digest: "sha256:1111"}) {
		t.Fatalf("ParseBootc = %+v", b)
	}
	if err := CheckBooted(b, "v2\n", infra.WSRepository, "v2"); err != nil {
		t.Errorf("CheckBooted: %v", err)
	}
	if err := CheckBooted(b, "v2\n", infra.WSRepository, "v1"); err == nil {
		t.Error("CheckBooted(v1) accepted v2")
	}
	pinned := Booted{Image: infra.WSRepository + "@sha256:2222"}
	if err := CheckBooted(pinned, "v1", infra.WSRepository, "v1"); err != nil {
		t.Errorf("CheckBooted(digest) = %v", err)
	}
	if _, err := ParseBootc([]byte(`{"status":{"booted":null}}`)); err == nil {
		t.Error("ParseBootc accepted no booted image")
	}
}

func TestRenderedDrift(t *testing.T) {
	clean := []byte(`{"device":"d1","fleet":"bluefin","base":"templateVersion","templateVersion":"bluefin-4","fleetTemplateVersion":"bluefin-4",
"outdated":false,"renderedVersion":"7","conflictPaused":false,"template":{},"rendered":{},
"diff":[{"path":"/consoles","op":"added","rendered":[]},{"path":"/config/0/name","op":"changed","template":"{{ .metadata.name }}","rendered":"d1","parameterized":true}]}`)
	r, err := ParseRendered(clean)
	if err != nil {
		t.Fatal(err)
	}
	if d := r.Drift(FleetName); len(d) != 0 {
		t.Errorf("Drift = %v, want none", d)
	}
	r.Diff = append(r.Diff, fleet.SpecChange{Path: "/os/image", Op: "changed"})
	r.Outdated, r.FleetTemplateVersion, r.ConflictPaused = true, "bluefin-5", true
	d := strings.Join(r.Drift("other"), "; ")
	for _, want := range []string{`owned by fleet "bluefin"`, `rendered from "bluefin-4", the fleet is at "bluefin-5"`, "paused", "changed /os/image"} {
		if !strings.Contains(d, want) {
			t.Errorf("Drift = %s, want %q in it", d, want)
		}
	}
	if _, err := ParseRendered([]byte("{")); err == nil {
		t.Error("ParseRendered accepted garbage")
	}
}

func TestLabHost(t *testing.T) {
	for host, want := range map[string]bool{
		"10.77.0.11:8080": true, "10.77.0.21": true, "agent-api.fleet.lab.booty.test": true,
		"lab.booty.test:443": true, "10.78.0.1": false, "100.64.0.10": false, "booty.test": false,
		"evil-lab.booty.test": false, "lab.booty.test.example.com": false,
	} {
		if got := labHost(host); got != want {
			t.Errorf("labHost(%s) = %v, want %v", host, got, want)
		}
	}
}
