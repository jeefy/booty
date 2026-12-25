package imagelab

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/imagecheck"
)

// Severity is the policy threshold phase 8 configures.
const Severity = "CRITICAL"

// NoSignature starts the block reason of an image no configured key
// verifies (imagecheck.Evaluate).
const NoSignature = "no valid signature from the configured signers"

// VulnReason is the block reason for n findings at or above Severity
// (imagecheck.Evaluate).
func VulnReason(n int) string {
	return fmt.Sprintf("%d vulnerabilities at or above %s", n, Severity)
}

// Check is the output of `bootyctl fleet image-check --json`: the server's
// imageCheckResult (pkg/server/fleet_imagecheck.go), printed raw.
type Check struct {
	Enabled bool               `json:"enabled"`
	Report  *imagecheck.Report `json:"report,omitempty"`
}

// ParseImageCheck decodes image-check --json output strictly and returns
// its report. Checks must be on and the report present.
func ParseImageCheck(out string) (imagecheck.Report, error) {
	var c Check
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return imagecheck.Report{}, fmt.Errorf("image-check --json: %w", err)
	}
	if !c.Enabled {
		return imagecheck.Report{}, errors.New("image-check --json: image checks are off")
	}
	if c.Report == nil {
		return imagecheck.Report{}, errors.New("image-check --json: no report")
	}
	return *c.Report, nil
}

// checkCommon checks what every phase 8 report shares: it is image's,
// finished, pinned to pinned, and made under the phase's policy (Severity
// and the one throwaway key with fingerprint fp, nothing else).
func checkCommon(r imagecheck.Report, image, pinned, fp string) []error {
	var errs []error
	if r.Image != image {
		errs = append(errs, fmt.Errorf("report is for %q, want %q", r.Image, image))
	}
	if r.State != imagecheck.StateDone {
		errs = append(errs, fmt.Errorf("state %q (error %q), want %s", r.State, r.Error, imagecheck.StateDone))
	}
	p := r.Policy
	if p.Threshold() != Severity || p.IgnoreUnfixed || p.KeylessIdentity != "" || p.KeylessIssuer != "" ||
		!slices.Equal(p.PublicKeys, []string{fp}) {
		errs = append(errs, fmt.Errorf("policy %+v, want severityThreshold %s and publicKeys [%s] only", p, Severity, fp))
	}
	if r.PinnedImage != pinned {
		errs = append(errs, fmt.Errorf("pinnedImage %q, want %q", r.PinnedImage, pinned))
	}
	return errs
}

func verifiedByKey0(s imagecheck.SignatureResult) bool {
	return s.Checked && s.Verified && strings.HasPrefix(s.Signer, "key[0]")
}

// CheckSigned checks the signed image's report: it passes, signed by
// key[0], with no CRITICAL findings.
func CheckSigned(r imagecheck.Report, image, pinned, fp string) error {
	errs := checkCommon(r, image, pinned, fp)
	if r.Decision.Blocked || len(r.Decision.Reasons) > 0 {
		errs = append(errs, fmt.Errorf("blocked %v, reasons %q; want a pass", r.Decision.Blocked, r.Decision.Reasons))
	}
	if !verifiedByKey0(r.Signature) {
		errs = append(errs, fmt.Errorf("signature %+v, want verified by key[0]", r.Signature))
	}
	if n := r.Vulnerabilities.Counts[Severity]; n != 0 {
		errs = append(errs, fmt.Errorf("%d %s findings, want 0", n, Severity))
	}
	return errors.Join(errs...)
}

// CheckUnsigned checks the unsigned image's report: blocked for the
// missing signature and for nothing else.
func CheckUnsigned(r imagecheck.Report, image, pinned, fp string) error {
	errs := checkCommon(r, image, pinned, fp)
	if !r.Decision.Blocked || len(r.Decision.Reasons) != 1 || !strings.HasPrefix(r.Decision.Reasons[0], NoSignature) {
		errs = append(errs, fmt.Errorf("blocked %v, reasons %q; want blocked with one reason starting %q",
			r.Decision.Blocked, r.Decision.Reasons, NoSignature))
	}
	if !r.Signature.Checked || r.Signature.Verified {
		errs = append(errs, fmt.Errorf("signature %+v, want checked and not verified", r.Signature))
	}
	if n := r.Vulnerabilities.Counts[Severity]; n != 0 {
		errs = append(errs, fmt.Errorf("%d %s findings, want 0", n, Severity))
	}
	return errors.Join(errs...)
}

// CheckVulnerable checks the vulnerable image's report: signed by key[0]
// and blocked only for its CRITICAL findings, which include VulnCVEs when
// they all fit in the report's top list. It returns the CRITICAL count.
func CheckVulnerable(r imagecheck.Report, image, pinned, fp string) (int, error) {
	errs := checkCommon(r, image, pinned, fp)
	n := r.Vulnerabilities.Counts[Severity]
	if n == 0 {
		errs = append(errs, fmt.Errorf("no %s findings (counts %v)", Severity, r.Vulnerabilities.Counts))
	}
	if !r.Decision.Blocked || !slices.Equal(r.Decision.Reasons, []string{VulnReason(n)}) {
		errs = append(errs, fmt.Errorf("blocked %v, reasons %q; want blocked with reasons [%q]",
			r.Decision.Blocked, r.Decision.Reasons, VulnReason(n)))
	}
	if !verifiedByKey0(r.Signature) {
		errs = append(errs, fmt.Errorf("signature %+v, want verified by key[0]", r.Signature))
	}
	if n > 0 && n <= imagecheck.MaxTopVulns {
		for _, id := range VulnCVEs {
			if !slices.ContainsFunc(r.Vulnerabilities.Top, func(v imagecheck.Vuln) bool {
				return v.ID == id && v.Severity == Severity
			}) {
				errs = append(errs, fmt.Errorf("%s is not among the %s findings", id, Severity))
			}
		}
	}
	return n, errors.Join(errs...)
}

// Trivy server facts from the aquasecurity/trivy chart Booty pins
// (TrivyChartVersion, release "trivy" in namespace trivy): a StatefulSet
// whose container "main" keeps its cache in /home/scanner/.cache/trivy.
const (
	TrivyStatefulSet = "trivy"
	TrivyPod         = "trivy-0"
	TrivyContainer   = "main"
	TrivyDBMetadata  = "/home/scanner/.cache/trivy/db/metadata.json"
)

// TrivyDB is the Trivy server's db/metadata.json. Trivy owns the format,
// so it is decoded leniently.
type TrivyDB struct {
	Version      int       `json:"Version"`
	NextUpdate   time.Time `json:"NextUpdate"`
	UpdatedAt    time.Time `json:"UpdatedAt"`
	DownloadedAt time.Time `json:"DownloadedAt"`
}

// ParseTrivyDB decodes metadata.json and requires a downloaded database.
func ParseTrivyDB(out string) (TrivyDB, error) {
	var m TrivyDB
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return m, fmt.Errorf("trivy db metadata: %w", err)
	}
	if m.Version <= 0 || m.UpdatedAt.IsZero() || m.DownloadedAt.IsZero() {
		return m, fmt.Errorf("trivy db metadata %+v: no downloaded database", m)
	}
	return m, nil
}
