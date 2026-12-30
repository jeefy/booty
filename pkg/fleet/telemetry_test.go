package fleet

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"path"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestSetTelemetry(t *testing.T) {
	tp := FleetTemplate{Spec: map[string]any{"config": []any{map[string]any{"name": "other"}}}}
	p := TelemetryProvider("fleet.home.lan", testCAPEM(t))
	tp.SetTelemetry(p)
	tp.SetTelemetry(p)
	cfgs := tp.Spec["config"].([]any)
	if len(cfgs) != 2 || !tp.HasTelemetry() {
		t.Fatalf("config %v", cfgs)
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte(OTelConfig(TelemetryEndpoint("fleet.home.lan."))), &m); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(OTelConfig("x"), "/etc/otelcol/certs/otel.crt") {
		t.Error("certs")
	}
	tp.SetTelemetry(nil)
	if tp.HasTelemetry() || len(tp.Spec["config"].([]any)) != 1 {
		t.Error("not removed")
	}
}

// F20: homelab-gateway serves telemetry.<fleet domain> only on its fleet-tls
// listener (TLS passthrough, port 443); nothing listens on 4317 there.
func TestTelemetryEndpoint(t *testing.T) {
	if got, want := TelemetryEndpoint("a.b."), "telemetry.a.b:443"; got != want {
		t.Errorf("TelemetryEndpoint(a.b.) = %s, want %s", got, want)
	}
	if !strings.Contains(OTelConfig(TelemetryEndpoint("a.b")), "endpoint: telemetry.a.b:443\n") {
		t.Error("the collector config does not send to port 443")
	}
}

// templateRef matches a Go template action in a fleet template string.
var templateRef = regexp.MustCompile(`\{\{(.*?)\}\}`)

// F19: Flight Control 1.4.1 lets fleet templates reference only
// .metadata.name and .metadata.labels.<key>, and its agent reads a certs.d
// drop-in's name, provisioner and storage (skipping drop-ins without a
// name). The certificate and key go where the collector config looks.
func TestOTelCertRequestSchema(t *testing.T) {
	var req struct {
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
	dec := yaml.NewDecoder(strings.NewReader(OTelCertRequest))
	dec.KnownFields(true)
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("OTelCertRequest is not a certs.d drop-in: %v", err)
	}
	if req.Name != "otel" || req.Provisioner.Type != "csr" || req.Storage.Type != "filesystem" {
		t.Errorf("OTelCertRequest is %+v, want name otel, a csr provisioner and filesystem storage", req)
	}
	if want := map[string]string{"signer": "flightctl.io/device-svc-client", "common-name": "otel-{{ .metadata.name }}"}; !reflect.DeepEqual(req.Provisioner.Config, want) {
		t.Errorf("provisioner config %v, want %v", req.Provisioner.Config, want)
	}
	var cfg struct {
		Exporters struct {
			OTLP struct {
				TLS map[string]string `yaml:"tls"`
			} `yaml:"otlp"`
		} `yaml:"exporters"`
	}
	if err := yaml.Unmarshal([]byte(OTelConfig("x:443")), &cfg); err != nil {
		t.Fatal(err)
	}
	tls := cfg.Exporters.OTLP.TLS
	if want := map[string]string{"cert-path": tls["cert_file"], "key-path": tls["key_file"]}; !reflect.DeepEqual(req.Storage.Config, want) {
		t.Errorf("storage config %v, want the collector's files %v", req.Storage.Config, want)
	}
	for _, m := range templateRef.FindAllStringSubmatch(OTelCertRequest, -1) {
		if f := strings.TrimSpace(m[1]); f != ".metadata.name" {
			t.Errorf("OTelCertRequest references %q, which Flight Control rejects in fleet templates", f)
		}
	}
}

// testCAPEM is a self-signed CA certificate in PEM.
func testCAPEM(t *testing.T) []byte {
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

// F19: the provider ships everything the collector's TLS needs (its config,
// the certificate request, Flight Control's CA) and the hook that makes the
// agent act on the request, with no template field Flight Control rejects.
func TestTelemetryProvider(t *testing.T) {
	ca := testCAPEM(t)
	p := TelemetryProvider("fleet.home.lan.", ca)
	if p["name"] != TelemetryConfigName {
		t.Errorf("provider name %v", p["name"])
	}
	var paths []string
	files := map[string]string{}
	for _, f := range p["inline"].([]any) {
		m := f.(map[string]any)
		file, content := m["path"].(string), m["content"].(string)
		paths = append(paths, file)
		files[file] = content
		for _, r := range templateRef.FindAllStringSubmatch(content, -1) {
			if f := strings.TrimSpace(r[1]); f != ".metadata.name" {
				t.Errorf("%s references %q, which Flight Control rejects in fleet templates", file, f)
			}
		}
	}
	if want := []string{OTelConfigPath, OTelCertDropIn, OTelCAPath, OTelReloadHookPath}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("the provider writes %v, want %v", paths, want)
	}
	if files[OTelConfigPath] != OTelConfig(TelemetryEndpoint("fleet.home.lan")) || files[OTelCertDropIn] != OTelCertRequest ||
		files[OTelCAPath] != string(ca) || files[OTelReloadHookPath] != OTelReloadHook {
		t.Errorf("provider contents %v", files)
	}
	if !strings.Contains(OTelConfig("x"), "ca_file: "+OTelCAPath+"\n") {
		t.Errorf("the collector config does not read its CA from %s", OTelCAPath)
	}
	if d := path.Dir(OTelCertDropIn); d != "/etc/flightctl/certs.d" {
		t.Errorf("certificate request in %s, not the agent's certs.d", d)
	}
}

// F19: the agent reads certs.d only at start, on SIGHUP and hourly, and its
// default afterupdating hook (00-default.yaml) sends SIGHUP only for conf.d.
// It reads hooks.d/afterupdating/*.yaml strictly when the hook runs, so a
// malformed file would break every afterupdating hook.
func TestOTelReloadHook(t *testing.T) {
	var actions []struct {
		If []struct {
			Path string   `yaml:"path"`
			Op   []string `yaml:"op"`
		} `yaml:"if"`
		Run string `yaml:"run"`
	}
	dec := yaml.NewDecoder(strings.NewReader(OTelReloadHook))
	dec.KnownFields(true)
	if err := dec.Decode(&actions); err != nil {
		t.Fatalf("OTelReloadHook: %v", err)
	}
	if len(actions) != 1 || len(actions[0].If) != 1 {
		t.Fatalf("OTelReloadHook has actions %+v, want one with one condition", actions)
	}
	cond := actions[0].If[0]
	if want := path.Dir(OTelCertDropIn) + "/"; cond.Path != want {
		t.Errorf("hook condition path %q, want the directory %q", cond.Path, want)
	}
	if want := []string{"created", "updated", "removed"}; !reflect.DeepEqual(cond.Op, want) {
		t.Errorf("hook condition ops %v, want %v", cond.Op, want)
	}
	if want := `/bin/sh -c 'kill -HUP ${FLIGHTCTL_AGENT_PID}'`; actions[0].Run != want {
		t.Errorf("hook runs %q, want %q", actions[0].Run, want)
	}
	if d, f := path.Split(OTelReloadHookPath); d != "/etc/flightctl/hooks.d/afterupdating/" || f == "00-default.yaml" || path.Ext(f) != ".yaml" {
		t.Errorf("hook at %s, want a new *.yaml in /etc/flightctl/hooks.d/afterupdating/", OTelReloadHookPath)
	}
}

func TestParseCABundle(t *testing.T) {
	ca := testCAPEM(t)
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	for name, in := range map[string][]byte{
		"one":             ca,
		"bundle":          append(append([]byte{}, ca...), testCAPEM(t)...),
		"leading comment": append([]byte("# Issuer: test\n"), ca...),
	} {
		if got, err := parseCABundle(b64(in)); err != nil || !bytes.Equal(got, in) {
			t.Errorf("%s: parseCABundle = %q, %v", name, got, err)
		}
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})
	junk := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}})
	for name, in := range map[string]string{
		"empty":         "",
		"not base64":    "!!",
		"not PEM":       b64([]byte("ca")),
		"a key":         b64(key),
		"bad DER":       b64(junk),
		"trailing junk": b64(append(append([]byte{}, ca...), "junk"...)),
	} {
		if _, err := parseCABundle(in); err == nil {
			t.Errorf("%s: parseCABundle gave no error", name)
		}
	}
}
