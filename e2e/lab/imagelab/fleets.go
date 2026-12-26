package imagelab

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
)

// ProbeFleet is the fleet phase 8 creates to roll out the vulnerable image
// with an override. Its selector matches no device, so no machine ever
// pulls that image.
const ProbeFleet = "booty-lab-p8"

// NewProbeFleet is ProbeFleet without an OS image.
func NewProbeFleet() fleet.Fleet {
	return fleet.Fleet{
		APIVersion: "flightctl.io/v1beta1",
		Kind:       "Fleet",
		Metadata:   fleet.Meta{Name: ProbeFleet},
		Spec: fleet.FleetSpec{
			Selector: &fleet.LabelSelector{MatchLabels: map[string]string{ProbeFleet: "none"}},
			Template: fleet.FleetTemplate{Spec: map[string]any{}},
		},
	}
}

// ListedFleet is one item of `bootyctl fleet fleets list --json`
// (fleetSummary in pkg/server/fleet_fleets.go).
type ListedFleet struct {
	fleet.Fleet
	ManagedBy string `json:"managedBy,omitempty"`
	OSImage   string `json:"osImage,omitempty"`
}

// FindFleet decodes `fleet fleets list --json` output strictly and returns
// the fleet called name.
func FindFleet(out, name string) (ListedFleet, bool, error) {
	var res struct {
		Items []ListedFleet `json:"items"`
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return ListedFleet{}, false, fmt.Errorf("fleet fleets list --json: %w", err)
	}
	for _, f := range res.Items {
		if f.Metadata.Name == name {
			return f, true, nil
		}
	}
	return ListedFleet{}, false, nil
}

// FleetManifest is f with its OS image set to image, as the JSON document
// for `bootyctl fleet fleets apply -f`: fleet.Manifest, so without status,
// owner, annotations or resourceVersion. f itself is not changed.
func FleetManifest(f fleet.Fleet, image string) ([]byte, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	var c fleet.Fleet
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.Spec.Template.SetOSImage(image)
	if err := fleet.ValidateFleet(c); err != nil {
		return nil, err
	}
	return json.MarshalIndent(fleet.Manifest(c), "", "  ")
}

// Version is one row of `bootyctl fleet fleets versions <fleet>`.
type Version struct {
	Name, Age, Image string
}

// ParseVersions parses the NAME AGE IMAGE table (newest first).
func ParseVersions(out string) ([]Version, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !slices.Equal(strings.Fields(lines[0]), []string{"NAME", "AGE", "IMAGE"}) {
		return nil, fmt.Errorf("fleet fleets versions: header %q, want NAME AGE IMAGE", lines[0])
	}
	var vs []Version
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		if len(f) != 3 {
			return nil, fmt.Errorf("fleet fleets versions: row %q does not have 3 columns", l)
		}
		vs = append(vs, Version{Name: f[0], Age: f[1], Image: f[2]})
	}
	return vs, nil
}

// AuditFile is the audit log of the Booty that `bootyctl up` installs on
// node1: <dataDir>/auth/audit.jsonl with the default data dir (DefaultDataDir
// in pkg/platform/host.go, newAuthenticator in cmd/auth.go).
const AuditFile = "/var/lib/booty/auth/audit.jsonl"

// OverrideEvent is the audit event of an accepted image-check override
// (auditImageOverride in pkg/server/fleet_imagecheck.go).
const OverrideEvent = "imagecheck.override"

// ParseAudit decodes audit.jsonl lines strictly into auth.AuditEntry.
func ParseAudit(out string) ([]auth.AuditEntry, error) {
	var es []auth.AuditEntry
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e auth.AuditEntry
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("audit line %d: %w", n, err)
		}
		es = append(es, e)
	}
	return es, sc.Err()
}

// FindOverride returns the newest override entry for image on fleetName.
func FindOverride(es []auth.AuditEntry, fleetName, image string) (auth.AuditEntry, bool) {
	target := "fleet/" + fleetName + " image " + image
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Event == OverrideEvent && es[i].Target == target {
			return es[i], true
		}
	}
	return auth.AuditEntry{}, false
}

var vulnReasonRE = regexp.MustCompile(`^[1-9][0-9]* vulnerabilities at or above ` + Severity + `$`)

// CheckOverride checks an override entry written for a method request to
// route by a named operator or admin. The reason must be VulnReason(critical),
// or any positive count when critical is 0 (unknown).
func CheckOverride(e auth.AuditEntry, method, route string, critical int) error {
	var errs []error
	if e.Method != method || e.Route != route {
		errs = append(errs, fmt.Errorf("request %s %s, want %s %s", e.Method, e.Route, method, route))
	}
	if e.Status != 200 || e.Result != "ok" {
		errs = append(errs, fmt.Errorf("status %d result %q, want 200 ok", e.Status, e.Result))
	}
	if e.User == "" || e.Role < auth.RoleOperator {
		errs = append(errs, fmt.Errorf("user %q role %s, want a named operator or admin", e.User, e.Role))
	}
	switch {
	case critical > 0 && e.Reason != VulnReason(critical):
		errs = append(errs, fmt.Errorf("reason %q, want %q", e.Reason, VulnReason(critical)))
	case critical == 0 && !vulnReasonRE.MatchString(e.Reason):
		errs = append(errs, fmt.Errorf("reason %q, want %q", e.Reason, vulnReasonRE))
	}
	return errors.Join(errs...)
}
