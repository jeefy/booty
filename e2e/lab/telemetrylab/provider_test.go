package telemetrylab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/fleet"
)

const testDomain = "fleet.lab.booty.test"

// testCA is a self-signed CA certificate in PEM.
func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "flightctl-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestF19IsBootys(t *testing.T) {
	// F19's cause: Booty's request uses a template field Flight Control
	// rejects and none of the keys its agent reads.
	var req map[string]any
	if err := yaml.Unmarshal([]byte(fleet.OTelCertRequest), &req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fleet.OTelCertRequest, "{{.DEVICE_ID}}") {
		t.Error("Booty's OTelCertRequest no longer uses {{.DEVICE_ID}}; recheck F19")
	}
	for _, key := range []string{"name", "provisioner", "storage"} {
		if _, ok := req[key]; ok {
			t.Errorf("Booty's OTelCertRequest now sets %s; recheck F19", key)
		}
	}
	var paths []string
	for _, f := range fleet.TelemetryProvider(testDomain)["inline"].([]any) {
		paths = append(paths, f.(map[string]any)["path"].(string))
	}
	if want := []string{OTelConfigPath, CertDropIn}; !reflect.DeepEqual(paths, want) {
		t.Errorf("Booty's provider writes %v, want %v", paths, want)
	}
}

func TestLabCertConfig(t *testing.T) {
	var cfg struct {
		Name        string `yaml:"name"`
		Provisioner struct {
			Type   string            `yaml:"type"`
			Config map[string]string `yaml:"config"`
		} `yaml:"provisioner"`
		Storage struct {
			Type   string            `yaml:"type"`
			Config map[string]string `yaml:"config"`
		} `yaml:"storage"`
	}
	if err := yaml.Unmarshal([]byte(LabCertConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "otel" || cfg.Provisioner.Type != "csr" || cfg.Storage.Type != "filesystem" {
		t.Errorf("LabCertConfig is %+v, want name otel, a csr provisioner and filesystem storage", cfg)
	}
	if want := map[string]string{"signer": "flightctl.io/device-svc-client", "common-name": "otel-{{ .metadata.name }}"}; !reflect.DeepEqual(cfg.Provisioner.Config, want) {
		t.Errorf("provisioner config %v, want %v", cfg.Provisioner.Config, want)
	}
	if want := map[string]string{"cert-path": OTelCertFile, "key-path": OTelKeyFile}; !reflect.DeepEqual(cfg.Storage.Config, want) {
		t.Errorf("storage config %v, want %v", cfg.Storage.Config, want)
	}
	// Fleet templates may reference only .metadata.name and
	// .metadata.labels.<key>.
	for _, m := range regexp.MustCompile(`\{\{(.*?)\}\}`).FindAllStringSubmatch(LabCertConfig, -1) {
		if f := strings.TrimSpace(m[1]); f != ".metadata.name" {
			t.Errorf("LabCertConfig references %q", f)
		}
	}
}

func TestLabProvider(t *testing.T) {
	ca := testCA(t)
	cfg := fleet.OTelConfig("telemetry." + testDomain + ":443")
	p, err := LabProvider(cfg, ca)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"name": fleet.TelemetryConfigName,
		"inline": []any{
			map[string]any{"path": OTelConfigPath, "mode": 0o644, "content": cfg},
			map[string]any{"path": CertDropIn, "mode": 0o644, "content": LabCertConfig},
			map[string]any{"path": OTelCAFile, "mode": 0o644, "content": string(ca)},
		},
	}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("LabProvider = %#v, want %#v", p, want)
	}

	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})
	junk := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}})
	for name, tc := range map[string]struct {
		cfg string
		ca  []byte
	}{
		"no config":     {"", ca},
		"no CA":         {cfg, nil},
		"not PEM":       {cfg, []byte("ca")},
		"a key":         {cfg, key},
		"bad DER":       {cfg, junk},
		"trailing junk": {cfg, append(append([]byte{}, ca...), []byte("junk")...)},
	} {
		if _, err := LabProvider(tc.cfg, tc.ca); err == nil {
			t.Errorf("%s: LabProvider gave no error", name)
		}
	}
}

// testFleet is a fleet with another config provider and, when booty is
// set, Booty's telemetry provider after it.
func testFleet(booty bool) fleet.Fleet {
	f := fleet.Fleet{
		APIVersion: "flightctl.io/v1beta1",
		Kind:       "Fleet",
		Metadata:   fleet.Meta{Name: "bluefin", ResourceVersion: "7"},
		Spec: fleet.FleetSpec{
			Selector: &fleet.LabelSelector{MatchLabels: map[string]string{"fleet": "bluefin"}},
			Template: fleet.FleetTemplate{Spec: map[string]any{
				"os": map[string]any{"image": "registry.lab/ws:1"},
				"config": []any{map[string]any{"name": "motd", "inline": []any{
					map[string]any{"path": "/etc/motd", "content": "hi"},
				}}},
			}},
		},
		Status: &fleet.FleetStatus{},
	}
	if booty {
		f.Spec.Template.SetTelemetry(testDomain, true)
	}
	return f
}

func TestLabManifest(t *testing.T) {
	p, err := LabProvider(fleet.OTelConfig("telemetry."+testDomain+":443"), testCA(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, booty := range []bool{false, true} {
		f := testFleet(booty)
		before, _ := json.Marshal(f)
		out, err := LabManifest(f, p)
		if err != nil {
			t.Fatalf("booty=%v: %v", booty, err)
		}
		if after, _ := json.Marshal(f); string(after) != string(before) {
			t.Errorf("booty=%v: LabManifest changed its input", booty)
		}
		var m struct {
			Metadata map[string]any `json:"metadata"`
			Status   any            `json:"status"`
			Spec     struct {
				Selector any `json:"selector"`
				Template struct {
					Spec struct {
						OS     any              `json:"os"`
						Config []map[string]any `json:"config"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		if m.Metadata["name"] != "bluefin" || m.Metadata["resourceVersion"] != nil || m.Status != nil {
			t.Errorf("booty=%v: manifest metadata %v, status %v; want name bluefin, no resourceVersion and no status", booty, m.Metadata, m.Status)
		}
		if m.Spec.Selector == nil || m.Spec.Template.Spec.OS == nil {
			t.Errorf("booty=%v: manifest lost the selector or os: %s", booty, out)
		}
		var names []any
		for _, c := range m.Spec.Template.Spec.Config {
			names = append(names, c["name"])
		}
		if want := []any{"motd", fleet.TelemetryConfigName}; !reflect.DeepEqual(names, want) {
			t.Fatalf("booty=%v: config providers %v, want %v", booty, names, want)
		}
		inline, _ := m.Spec.Template.Spec.Config[1]["inline"].([]any)
		if len(inline) != 3 || inline[1].(map[string]any)["content"] != LabCertConfig {
			t.Errorf("booty=%v: %s is not the lab provider: %v", booty, fleet.TelemetryConfigName, inline)
		}
	}

	bad := testFleet(false)
	bad.Metadata.Name = "Blue_Fin"
	if _, err := LabManifest(bad, p); err == nil {
		t.Error("LabManifest accepted an invalid fleet name")
	}
}

func TestOTLPEndpoint(t *testing.T) {
	want := "telemetry." + testDomain + ":4317"
	got, err := OTLPEndpoint(fleet.OTelConfig(want))
	if err != nil || got != want {
		t.Errorf("OTLPEndpoint = %q, %v; want %q", got, err, want)
	}
	for _, bad := range []string{"receivers: {}\n", "exporters: [\n"} {
		if got, err := OTLPEndpoint(bad); err == nil {
			t.Errorf("OTLPEndpoint(%q) = %q, want an error", bad, got)
		}
	}
}

// liveGateway is homelab-gateway's spec as `kubectl get -o json` printed
// it in the lab with the fleet addon on (pkg/platform templates.go and
// fleet.go renderFleetGatewayListener), plus extra listeners.
func liveGateway(extra ...string) []byte {
	ls := append([]string{
		`{"allowedRoutes":{"namespaces":{"from":"All"}},"name":"http","port":80,"protocol":"HTTP"}`,
		`{"allowedRoutes":{"namespaces":{"from":"All"}},"name":"https","port":443,"protocol":"HTTPS","tls":{"certificateRefs":[{"group":"","kind":"Secret","name":"homelab-wildcard-tls"}],"mode":"Terminate"}}`,
		`{"allowedRoutes":{"kinds":[{"group":"gateway.networking.k8s.io","kind":"TLSRoute"}],"namespaces":{"from":"All"}},"hostname":"*.` + testDomain + `","name":"fleet-tls","port":443,"protocol":"TLS","tls":{"mode":"Passthrough"}}`,
	}, extra...)
	return []byte(`{"kind":"Gateway","metadata":{"name":"homelab-gateway","namespace":"envoy-gateway-system"},"spec":{"gatewayClassName":"eg","listeners":[` + strings.Join(ls, ",") + `]}}`)
}

func TestServedEndpoint(t *testing.T) {
	host := "telemetry." + testDomain
	for _, tc := range []struct {
		name, endpoint string
		gateway        []byte
		want           string
	}{
		{"F20: only 443 serves the fleet domain", host + ":4317", liveGateway(), host + ":443"},
		{"already served", host + ":443", liveGateway(), host + ":443"},
		{"a 4317 listener", host + ":4317", liveGateway(`{"name":"otlp","hostname":"` + host + `","port":4317,"protocol":"TLS","tls":{"mode":"Passthrough"}}`), host + ":4317"},
		{"a listener for every host", host + ":4317", liveGateway(`{"name":"any","port":8443,"protocol":"TLS","tls":{"mode":"Passthrough"}}`), host + ":443"},
		{"upper case", "TELEMETRY.FLEET.LAB.BOOTY.TEST:4317", liveGateway(), "TELEMETRY.FLEET.LAB.BOOTY.TEST:443"},
	} {
		got, err := ServedEndpoint(tc.endpoint, tc.gateway)
		if err != nil || got != tc.want {
			t.Errorf("%s: ServedEndpoint = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name, endpoint string
		gateway        []byte
	}{
		{"another domain", "telemetry.other.test:4317", liveGateway()},
		{"the wildcard's own suffix", testDomain + ":4317", liveGateway()},
		{"terminating TLS only", host + ":4317", []byte(`{"spec":{"listeners":[{"name":"t","hostname":"` + host + `","port":4317,"protocol":"TLS","tls":{"mode":"Terminate"}}]}}`)},
		{"no port", host, liveGateway()},
		{"not JSON", host + ":4317", []byte("gateway")},
	} {
		if got, err := ServedEndpoint(tc.endpoint, tc.gateway); err == nil {
			t.Errorf("%s: ServedEndpoint = %q, want an error", tc.name, got)
		}
	}
}

func TestRewriteEndpoint(t *testing.T) {
	from, to := "telemetry."+testDomain+":4317", "telemetry."+testDomain+":443"
	got, err := RewriteEndpoint(fleet.OTelConfig(from), from, to)
	if err != nil || got != fleet.OTelConfig(to) {
		t.Errorf("RewriteEndpoint = %v; want Booty's config for %s:\n%s", err, to, got)
	}
	twice := fleet.OTelConfig(from) + "#    endpoint: " + from + "\n"
	for name, cfg := range map[string]string{"absent": fleet.OTelConfig(to), "twice": twice} {
		if _, err := RewriteEndpoint(cfg, from, to); err == nil {
			t.Errorf("%s: RewriteEndpoint gave no error", name)
		}
	}
}
