package imagecheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// States of a check.
const (
	StateRunning = "running"
	StateDone    = "done"
	StateError   = "error"
)

// Report is one image's check.
type Report struct {
	Image     string    `json:"image"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	// CheckedAt is when the check finished (zero while running).
	CheckedAt       time.Time       `json:"checkedAt,omitzero"`
	Policy          Policy          `json:"policy"`
	Vulnerabilities VulnSummary     `json:"vulnerabilities"`
	Signature       SignatureResult `json:"signature"`
	Decision        Decision        `json:"decision"`
	// PinnedImage is Image at the digest that was scanned and verified
	// (repo@sha256:...); Booty rolls out this reference, not the tag.
	PinnedImage string `json:"pinnedImage,omitempty"`
}

// Passed reports a finished, unblocked check.
func (r Report) Passed() bool { return r.State == StateDone && !r.Decision.Blocked }

// Decision is the policy verdict.
type Decision struct {
	Blocked  bool     `json:"blocked"`
	Reasons  []string `json:"reasons,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// Vuln is one finding.
type Vuln struct {
	ID               string `json:"id"`
	Package          string `json:"package"`
	InstalledVersion string `json:"installedVersion,omitempty"`
	FixedVersion     string `json:"fixedVersion,omitempty"`
	Severity         string `json:"severity"`
	Title            string `json:"title,omitempty"`
	Target           string `json:"target,omitempty"`
}

// VulnSummary counts findings by severity and keeps the worst few.
type VulnSummary struct {
	Counts map[string]int `json:"counts"`
	Total  int            `json:"total"`
	// Top are the most severe findings (at most MaxTopVulns).
	Top []Vuln `json:"top,omitempty"`
	// Digest is the scanned image digest, when Trivy reports it.
	Digest string `json:"digest,omitempty"`
}

// MaxTopVulns bounds Report.Vulnerabilities.Top.
const MaxTopVulns = 25

// SignatureResult is the Cosign verification.
type SignatureResult struct {
	// Checked is false when no signer is configured.
	Checked  bool `json:"checked"`
	Verified bool `json:"verified"`
	// Signer names what verified it: "key[0]" or the keyless identity.
	Signer string `json:"signer,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// trivyReport is the subset of `trivy image --format json` Booty reads.
type trivyReport struct {
	Metadata struct {
		RepoDigests []string `json:"RepoDigests"`
	} `json:"Metadata"`
	Results []struct {
		Target          string `json:"Target"`
		Vulnerabilities []struct {
			VulnerabilityID  string `json:"VulnerabilityID"`
			PkgName          string `json:"PkgName"`
			InstalledVersion string `json:"InstalledVersion"`
			FixedVersion     string `json:"FixedVersion"`
			Severity         string `json:"Severity"`
			Title            string `json:"Title"`
		} `json:"Vulnerabilities"`
	} `json:"Results"`
}

// jsonStart skips log lines before the first line that opens a JSON
// value with open (pod logs interleave stderr and stdout).
func jsonStart(out []byte, open byte) ([]byte, bool) {
	for i := 0; i < len(out); {
		if out[i] == open {
			return out[i:], true
		}
		j := bytes.IndexByte(out[i:], '\n')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return nil, false
}

// ParseTrivy summarizes a Trivy JSON report.
func ParseTrivy(out []byte) (VulnSummary, error) {
	s := VulnSummary{Counts: map[string]int{}}
	b, ok := jsonStart(out, '{')
	if !ok {
		return s, fmt.Errorf("trivy: no JSON report in output: %s", tail(out))
	}
	var r trivyReport
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&r); err != nil {
		return s, fmt.Errorf("trivy: %w", err)
	}
	if len(r.Metadata.RepoDigests) > 0 {
		s.Digest = r.Metadata.RepoDigests[0]
	}
	var all []Vuln
	seen := map[string]bool{}
	for _, res := range r.Results {
		for _, v := range res.Vulnerabilities {
			key := v.VulnerabilityID + "\x00" + v.PkgName + "\x00" + v.InstalledVersion
			if seen[key] {
				continue
			}
			seen[key] = true
			sev := strings.ToUpper(v.Severity)
			if SeverityRank(sev) == 0 {
				sev = "UNKNOWN"
			}
			s.Counts[sev]++
			s.Total++
			all = append(all, Vuln{ID: v.VulnerabilityID, Package: v.PkgName, InstalledVersion: v.InstalledVersion,
				FixedVersion: v.FixedVersion, Severity: sev, Title: v.Title, Target: res.Target})
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		ri, rj := SeverityRank(all[i].Severity), SeverityRank(all[j].Severity)
		if ri != rj {
			return ri > rj
		}
		return all[i].ID < all[j].ID
	})
	if len(all) > MaxTopVulns {
		all = all[:MaxTopVulns]
	}
	s.Top = all
	return s, nil
}

// cosignPayload is one entry of `cosign verify` JSON output.
type cosignPayload struct {
	Optional map[string]any `json:"optional"`
}

// ParseCosign interprets one `cosign verify` run: exit code 0 and a JSON
// array of verified payloads means verified.
func ParseCosign(out []byte, exitCode int) (verified bool, subject, detail string) {
	if exitCode != 0 {
		return false, "", tail(out)
	}
	b, ok := jsonStart(out, '[')
	if !ok {
		return false, "", "cosign exited 0 without a verification payload"
	}
	var ps []cosignPayload
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&ps); err != nil || len(ps) == 0 {
		return false, "", "cosign output not understood"
	}
	if s, _ := ps[0].Optional["Subject"].(string); s != "" {
		subject = s
	}
	return true, subject, ""
}

// tail returns the last line(s) of output for error messages.
func tail(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) > 400 {
		s = "…" + s[len(s)-400:]
	}
	if s == "" {
		return "no output"
	}
	return s
}

// ErrNoScanner means the cluster cannot run checks (no Kubernetes client
// or the image-check addon is off).
var ErrNoScanner = errors.New("image checks are not available")
