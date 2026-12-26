package telemetrylab

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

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

// F20: Booty sends ws1's collector to port 4317 of the telemetry host
// (pkg/fleet/telemetry.go TelemetryEndpoint), but homelab-gateway serves
// the fleet domain's TLSRoutes, the telemetry gateway's included, only on
// its fleet-tls listener, port 443 (pkg/platform/fleet.go
// renderFleetGatewayListener).
const (
	HomelabGateway          = "homelab-gateway"
	HomelabGatewayNamespace = "envoy-gateway-system"
)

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

// ServedEndpoint returns endpoint (host:port) when a TLS passthrough
// listener of gateway (`kubectl get gateway -o json`) serves its host on
// its port, else the host on the lowest port that does. It fails when no
// listener serves the host.
func ServedEndpoint(endpoint string, gateway []byte) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", fmt.Errorf("endpoint %q: %w", endpoint, err)
	}
	var gw struct {
		Spec struct {
			Listeners []struct {
				Name     string `json:"name"`
				Hostname string `json:"hostname"`
				Port     int    `json:"port"`
				Protocol string `json:"protocol"`
				TLS      *struct {
					Mode string `json:"mode"`
				} `json:"tls"`
			} `json:"listeners"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(gateway, &gw); err != nil {
		return "", fmt.Errorf("gateway: %w", err)
	}
	var ports []int
	for _, l := range gw.Spec.Listeners {
		if l.Protocol == "TLS" && l.TLS != nil && l.TLS.Mode == "Passthrough" && listenerHost(l.Hostname, host) {
			ports = append(ports, l.Port)
		}
	}
	if len(ports) == 0 {
		return "", fmt.Errorf("no TLS passthrough listener of the gateway serves %s", host)
	}
	if p, err := strconv.Atoi(port); err == nil && slices.Contains(ports, p) {
		return endpoint, nil
	}
	return net.JoinHostPort(host, strconv.Itoa(slices.Min(ports))), nil
}

// listenerHost reports whether a Gateway API listener hostname matches
// host: empty matches any host, *.suffix any host below suffix.
func listenerHost(hostname, host string) bool {
	hostname, host = strings.ToLower(hostname), strings.ToLower(host)
	if suffix, ok := strings.CutPrefix(hostname, "*"); ok {
		return strings.HasSuffix(host, suffix) && len(host) > len(suffix)
	}
	return hostname == "" || hostname == host
}

// RewriteEndpoint moves a collector config's one `endpoint: from` line to
// to.
func RewriteEndpoint(config, from, to string) (string, error) {
	old := "endpoint: " + from + "\n"
	if n := strings.Count(config, old); n != 1 {
		return "", fmt.Errorf("collector config has %d lines %q, want 1", n, strings.TrimSpace(old))
	}
	return strings.Replace(config, old, "endpoint: "+to+"\n", 1), nil
}
