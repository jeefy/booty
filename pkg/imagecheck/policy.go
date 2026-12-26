// Package imagecheck scans OS images before a fleet rolls them out: a
// Trivy vulnerability scan (client pod against the in-cluster Trivy
// server) and a Cosign signature verification, evaluated against a
// configurable policy. A blocked result stops the rollout unless an
// operator overrides it with a typed, audited confirmation.
package imagecheck

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Severities in increasing order (Trivy's names).
var severities = []string{"UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL"}

// SeverityRank orders a Trivy severity (UNKNOWN = 0 ... CRITICAL = 4;
// unrecognized = 0).
func SeverityRank(s string) int {
	s = strings.ToUpper(strings.TrimSpace(s))
	for i, v := range severities {
		if v == s {
			return i
		}
	}
	return 0
}

// DefaultSeverityThreshold blocks on CRITICAL findings.
const DefaultSeverityThreshold = "CRITICAL"

// MaxPublicKeys caps the Cosign keys (one verifier container each).
const MaxPublicKeys = 4

// Policy decides whether a scanned image may roll out.
type Policy struct {
	// SeverityThreshold blocks on any finding at or above it (LOW, MEDIUM,
	// HIGH, CRITICAL; default CRITICAL). "NONE" never blocks on findings.
	SeverityThreshold string `json:"severityThreshold,omitempty"`
	// IgnoreUnfixed skips findings without a fixed version.
	IgnoreUnfixed bool `json:"ignoreUnfixed,omitempty"`
	// PublicKeys are PEM Cosign public keys (any one may verify). With
	// keys or a keyless identity configured, a signature is required: an
	// image no configured signer verifies is blocked.
	PublicKeys []string `json:"publicKeys,omitempty"`
	// KeylessIdentity is a regular expression for the Fulcio certificate
	// identity (e.g. ^https://github.com/ublue-os/bluefin/); with
	// KeylessIssuer it enables keyless verification.
	KeylessIdentity string `json:"keylessIdentity,omitempty"`
	// KeylessIssuer is the OIDC issuer of the signing identity (e.g.
	// https://token.actions.githubusercontent.com).
	KeylessIssuer string `json:"keylessIssuer,omitempty"`
}

// Threshold is the effective severity threshold.
func (p Policy) Threshold() string {
	t := strings.ToUpper(strings.TrimSpace(p.SeverityThreshold))
	if t == "" {
		return DefaultSeverityThreshold
	}
	return t
}

// Keyless reports whether keyless verification is configured.
func (p Policy) Keyless() bool { return p.KeylessIdentity != "" && p.KeylessIssuer != "" }

// VerifiesSignatures reports whether any signature check runs.
func (p Policy) VerifiesSignatures() bool { return len(p.PublicKeys) > 0 || p.Keyless() }

// Validate checks the policy.
func (p Policy) Validate() error {
	switch p.Threshold() {
	case "NONE", "LOW", "MEDIUM", "HIGH", "CRITICAL":
	default:
		return fmt.Errorf("imageChecks.severityThreshold %q must be NONE, LOW, MEDIUM, HIGH or CRITICAL", p.SeverityThreshold)
	}
	if len(p.PublicKeys) > MaxPublicKeys {
		return fmt.Errorf("imageChecks.publicKeys: at most %d keys", MaxPublicKeys)
	}
	for i, k := range p.PublicKeys {
		b, _ := pem.Decode([]byte(k))
		if b == nil || b.Type != "PUBLIC KEY" {
			return fmt.Errorf("imageChecks.publicKeys[%d] is not a PEM PUBLIC KEY", i)
		}
		if _, err := x509.ParsePKIXPublicKey(b.Bytes); err != nil {
			return fmt.Errorf("imageChecks.publicKeys[%d]: %w", i, err)
		}
	}
	if (p.KeylessIdentity == "") != (p.KeylessIssuer == "") {
		return errors.New("imageChecks.keylessIdentity and keylessIssuer go together")
	}
	if p.KeylessIdentity != "" {
		if _, err := regexp.Compile(p.KeylessIdentity); err != nil {
			return fmt.Errorf("imageChecks.keylessIdentity: %w", err)
		}
		if !strings.HasPrefix(p.KeylessIssuer, "https://") {
			return fmt.Errorf("imageChecks.keylessIssuer %q must be an https URL", p.KeylessIssuer)
		}
	}
	for _, s := range []string{p.KeylessIdentity, p.KeylessIssuer} {
		if strings.ContainsAny(s, "\n\r\x00") {
			return errors.New("imageChecks: control characters in keyless settings")
		}
	}
	return nil
}

// Evaluate applies the policy to a finished scan.
func Evaluate(p Policy, v VulnSummary, s SignatureResult) Decision {
	var d Decision
	if t := p.Threshold(); t != "NONE" {
		min := SeverityRank(t)
		n := 0
		for sev, c := range v.Counts {
			if SeverityRank(sev) >= min && sev != "UNKNOWN" {
				n += c
			}
		}
		if n > 0 {
			d.Reasons = append(d.Reasons, fmt.Sprintf("%d vulnerabilities at or above %s", n, t))
		}
	}
	if !p.VerifiesSignatures() {
		d.Warnings = append(d.Warnings, "no signer configured: the signature was not checked")
	} else if !s.Verified {
		msg := "no valid signature from the configured signers"
		if s.Detail != "" {
			msg += ": " + s.Detail
		}
		d.Reasons = append(d.Reasons, msg)
	}
	d.Blocked = len(d.Reasons) > 0
	return d
}
