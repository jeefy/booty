package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"gopkg.in/yaml.v3"
)

// EnrollmentSigner is flightctl's signer for agent enrollment certificates.
// The API signs CSRs for it as soon as an authorised user (the admin,
// org-admin or installer role) creates them.
const EnrollmentSigner = "flightctl.io/enrollment"

// Enrollment bundle validity bounds.
const (
	MinEnrollmentTTL     = time.Hour
	MaxEnrollmentTTL     = 365 * 24 * time.Hour
	DefaultEnrollmentTTL = 7 * 24 * time.Hour
)

// EnrollmentConfig is GET /api/v1/enrollmentconfig.
type EnrollmentConfig struct {
	EnrollmentService struct {
		Service struct {
			Server                   string `json:"server"`
			CertificateAuthorityData string `json:"certificate-authority-data"`
		} `json:"service"`
		EnrollmentUIEndpoint string `json:"enrollment-ui-endpoint"`
	} `json:"enrollment-service"`
}

// Bundle is what an agent needs to enroll: /etc/flightctl/config.yaml
// with an embedded, short-lived enrollment certificate and key, exactly
// as `flightctl certificate request --signer=enrollment --output=embedded`
// produces it.
type Bundle struct {
	CSRName    string    `json:"csrName"`
	Server     string    `json:"server"`
	UIEndpoint string    `json:"uiEndpoint,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt"`
	ConfigYAML string    `json:"configYAML"`
}

// agentConfig mirrors the agent's config.yaml (internal/agent/config and
// internal/client/config upstream); []byte fields are base64 in YAML.
type agentConfig struct {
	EnrollmentService struct {
		Service struct {
			Server                   string `yaml:"server"`
			CertificateAuthorityData string `yaml:"certificate-authority-data"`
		} `yaml:"service"`
		Authentication struct {
			ClientCertificateData string `yaml:"client-certificate-data"`
			ClientKeyData         string `yaml:"client-key-data"`
		} `yaml:"authentication"`
		EnrollmentUIEndpoint string `yaml:"enrollment-ui-endpoint,omitempty"`
	} `yaml:"enrollment-service"`
	DefaultLabels map[string]string `yaml:"default-labels,omitempty"`
}

type csrResource struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       struct {
		ExpirationSeconds int32    `json:"expirationSeconds"`
		Request           []byte   `json:"request"`
		SignerName        string   `json:"signerName"`
		Usages            []string `json:"usages"`
	} `json:"spec"`
	Status *struct {
		Certificate []byte      `json:"certificate,omitempty"`
		Conditions  []Condition `json:"conditions"`
	} `json:"status,omitempty"`
}

// BundleOptions configures CreateEnrollmentBundle.
type BundleOptions struct {
	// Name prefixes the CSR name (default "booty-enrollment").
	Name string
	TTL  time.Duration
	// Labels go into the agent's default-labels, which the device reports
	// in its EnrollmentRequest (approval can still override them).
	Labels map[string]string
	// PollInterval/PollTimeout wait for the certificate (defaults 500ms/30s).
	PollInterval, PollTimeout time.Duration
}

// CreateEnrollmentBundle creates a key pair, has flightctl sign an
// enrollment certificate for it and renders the agent config.
func (c *Client) CreateEnrollmentBundle(ctx context.Context, o BundleOptions) (*Bundle, error) {
	if o.TTL == 0 {
		o.TTL = DefaultEnrollmentTTL
	}
	if o.TTL < MinEnrollmentTTL || o.TTL > MaxEnrollmentTTL {
		return nil, fmt.Errorf("ttl must be between %s and %s", MinEnrollmentTTL, MaxEnrollmentTTL)
	}
	if o.Name == "" {
		o.Name = "booty-enrollment"
	}
	if o.PollInterval == 0 {
		o.PollInterval = 500 * time.Millisecond
	}
	if o.PollTimeout == 0 {
		o.PollTimeout = 30 * time.Second
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}
	name := o.Name + "-" + hex.EncodeToString(suffix)
	if err := ValidName(name); err != nil {
		return nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		SignatureAlgorithm: x509.ECDSAWithSHA256, Subject: pkix.Name{CommonName: name},
	}, key)
	if err != nil {
		return nil, err
	}
	var csr csrResource
	csr.APIVersion, csr.Kind, csr.Metadata.Name = "v1beta1", "CertificateSigningRequest", name
	csr.Spec.ExpirationSeconds = int32(o.TTL / time.Second)
	csr.Spec.Request = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	csr.Spec.SignerName = EnrollmentSigner
	csr.Spec.Usages = []string{"clientAuth", "CA:false"}
	if err := c.Do(ctx, http.MethodPost, "/api/v1/certificatesigningrequests", "", csr, nil); err != nil {
		return nil, fmt.Errorf("creating CSR %s: %w", name, err)
	}

	var cert []byte
	deadline := time.Now().Add(o.PollTimeout)
	for {
		var got csrResource
		if err := c.Get(ctx, "/api/v1/certificatesigningrequests/"+url.PathEscape(name), &got); err != nil {
			return nil, err
		}
		if got.Status != nil {
			if len(got.Status.Certificate) > 0 {
				cert = got.Status.Certificate
				break
			}
			for _, cd := range got.Status.Conditions {
				if (cd.Type == "Denied" || cd.Type == "Failed") && cd.Status == "True" {
					return nil, fmt.Errorf("CSR %s %s: %s", name, cd.Type, cd.Message)
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("CSR %s was not signed within %s (does Booty's identity have the flightctl-org-admin role?)", name, o.PollTimeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(o.PollInterval):
		}
	}

	var ec EnrollmentConfig
	if err := c.Get(ctx, "/api/v1/enrollmentconfig", &ec); err != nil {
		return nil, err
	}
	if ec.EnrollmentService.Service.Server == "" {
		return nil, errors.New("enrollmentconfig has no enrollment service URL")
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	var ac agentConfig
	ac.EnrollmentService.Service.Server = ec.EnrollmentService.Service.Server
	// The API returns the CA base64-encoded already, as config.yaml wants it.
	ac.EnrollmentService.Service.CertificateAuthorityData = ec.EnrollmentService.Service.CertificateAuthorityData
	ac.EnrollmentService.Authentication.ClientCertificateData = base64.StdEncoding.EncodeToString(cert)
	ac.EnrollmentService.Authentication.ClientKeyData = base64.StdEncoding.EncodeToString(keyPEM)
	ac.EnrollmentService.EnrollmentUIEndpoint = ec.EnrollmentService.EnrollmentUIEndpoint
	if len(o.Labels) > 0 {
		ac.DefaultLabels = o.Labels
	}
	y, err := yaml.Marshal(ac)
	if err != nil {
		return nil, err
	}
	exp := time.Now().Add(o.TTL).UTC()
	if blk, _ := pem.Decode(cert); blk != nil {
		if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
			exp = c.NotAfter.UTC()
		}
	}
	return &Bundle{
		CSRName: name, Server: ec.EnrollmentService.Service.Server,
		UIEndpoint: ec.EnrollmentService.EnrollmentUIEndpoint, ExpiresAt: exp, ConfigYAML: string(y),
	}, nil
}

// IgnitionSnippet is an Ignition 3.4 config that writes the bundle to
// /etc/flightctl/config.yaml (0600) and enables flightctl-agent.
func (b *Bundle) IgnitionSnippet() (string, error) {
	ign := map[string]any{
		"ignition": map[string]any{"version": "3.4.0"},
		"storage": map[string]any{"files": []any{map[string]any{
			"path": "/etc/flightctl/config.yaml", "mode": 0o600, "overwrite": true,
			"contents": map[string]any{"source": "data:;base64," + base64.StdEncoding.EncodeToString([]byte(b.ConfigYAML))},
		}}},
		"systemd": map[string]any{"units": []any{map[string]any{"name": "flightctl-agent.service", "enabled": true}}},
	}
	out, err := json.MarshalIndent(ign, "", "  ")
	return string(out), err
}

// ShellCommand installs the bundle on a running host.
func (b *Bundle) ShellCommand() string {
	// A heredoc keeps the private key out of argv (ps, /proc/<pid>/cmdline).
	return fmt.Sprintf("base64 -d <<'BOOTY_FLIGHTCTL_EOF' | sudo install -D -m 0600 /dev/stdin /etc/flightctl/config.yaml && sudo systemctl enable --now flightctl-agent\n%s\nBOOTY_FLIGHTCTL_EOF",
		base64.StdEncoding.EncodeToString([]byte(b.ConfigYAML)))
}
