package telemetrylab

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/fleet"
)

// F19: Booty's certificate request for ws1's collector
// (pkg/fleet/telemetry.go OTelCertRequest) is not a Flight Control 1.4.1
// certificate config. The API rejects its {{.DEVICE_ID}}, as fleet
// templates may only reference .metadata.name and .metadata.labels.<key>
// (api/v1beta1/validation.go); the agent's certs.d schema
// (internal/agent/device/certmanager) has name, provisioner and storage,
// none of which Booty sets, and skips drop-ins without a name; filesystem
// storage writes no CA, so nothing writes OTelCAFile; and the agent reads
// certs.d only at start, on SIGHUP and hourly, while a rollout reloads it
// only for conf.d.
const (
	// F19Rejected is the API's error for Booty's provider.
	F19Rejected = "template references unsupported field: .DEVICE_ID"
	// CertDropIn is where Booty's provider puts the request.
	CertDropIn = "/etc/flightctl/certs.d/otel.yaml"
	// TelemetryGatewayTLS is the telemetry gateway's server certificate
	// Secret in platform.FleetNamespace; its ca.crt is the device CA that
	// signs both the gateway and the collector's client certificate.
	TelemetryGatewayTLS = "flightctl-telemetry-gateway-server-tls"
)

// LabCertConfig is the certs.d drop-in the lab's provider writes in place
// of Booty's: the same signer, common name and files in Flight Control's
// schema. The device-svc-client signer wants a common name ending in
// -<device name>.
const LabCertConfig = `# booty-lab (F19): Booty's OTelCertRequest in Flight Control's certs.d schema.
name: otel
provisioner:
  type: csr
  config:
    signer: flightctl.io/device-svc-client
    common-name: otel-{{ .metadata.name }}
storage:
  type: filesystem
  config:
    cert-path: ` + OTelCertFile + `
    key-path: ` + OTelKeyFile + `
`

// LabProvider is the lab's stand-in for Booty's booty-telemetry config
// provider (fleet.TelemetryProvider): the collector config, LabCertConfig
// and the device CA, which the config's tls.ca_file names.
func LabProvider(config string, ca []byte) (map[string]any, error) {
	if config == "" {
		return nil, errors.New("lab telemetry provider: no collector config")
	}
	block, rest := pem.Decode(ca)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("lab telemetry provider: the device CA is not one PEM certificate")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, fmt.Errorf("lab telemetry provider: the device CA: %w", err)
	}
	return map[string]any{
		"name": fleet.TelemetryConfigName,
		"inline": []any{
			map[string]any{"path": OTelConfigPath, "mode": 0o644, "content": config},
			map[string]any{"path": CertDropIn, "mode": 0o644, "content": LabCertConfig},
			map[string]any{"path": OTelCAFile, "mode": 0o644, "content": string(ca)},
		},
	}, nil
}

// LabManifest returns f with provider in place of any booty-telemetry
// provider, as the JSON document `bootyctl fleet fleets apply -f -` reads
// (fleet.Manifest). f is not changed.
func LabManifest(f fleet.Fleet, provider map[string]any) ([]byte, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	var out fleet.Fleet
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out.Spec.Template.Spec == nil {
		out.Spec.Template.Spec = map[string]any{}
	}
	out.Spec.Template.SetTelemetry("", false)
	cfgs, _ := out.Spec.Template.Spec["config"].([]any)
	out.Spec.Template.Spec["config"] = append(cfgs, provider)
	if err := fleet.ValidateFleet(out); err != nil {
		return nil, err
	}
	return json.Marshal(fleet.Manifest(out))
}

// OTLPEndpoint is exporters.otlp.endpoint of a collector config.
func OTLPEndpoint(config string) (string, error) {
	var c struct {
		Exporters struct {
			OTLP struct {
				Endpoint string `yaml:"endpoint"`
			} `yaml:"otlp"`
		} `yaml:"exporters"`
	}
	if err := yaml.Unmarshal([]byte(config), &c); err != nil {
		return "", fmt.Errorf("collector config: %w", err)
	}
	if c.Exporters.OTLP.Endpoint == "" {
		return "", errors.New("collector config: no exporters.otlp.endpoint")
	}
	return c.Exporters.OTLP.Endpoint, nil
}
