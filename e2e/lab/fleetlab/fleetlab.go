// Package fleetlab holds the pure helpers of the lab's Flight Control
// items: phase 6's fleet fixture, rollout progress, bundles, devices, bootc
// status and audit log, and phase 8's fleet-disable checks (the Argo CD
// Application and the cleanup Job). Phase 4's p4Resync reads its Argo CD
// Applications through App too. The phase files drive the lab; everything
// here is unit tested.
package fleetlab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/fleet"
)

const (
	// FleetName is the fleet phase 6 creates and phases 7 and 8 reuse.
	FleetName = "bluefin"
	// Threshold is the fixture's fleet-level successThreshold.
	Threshold = "100%"
	// CanarySelector is the first batch's selector: the device approved
	// with --ring canary.
	CanarySelector = "ring=canary"
	// HostLabel is the default label each bundle gives its device. Enrollment
	// requests and devices are named after the agent's key, so the suite
	// finds them by this label.
	HostLabel = "lab-host"
	// ReleaseFile holds the ws image tag (v1, v2, v3-bad); see
	// hack/lab/ws/Containerfile.
	ReleaseFile = "/usr/share/booty-lab/release"
)

// LoadFleet reads a one-document YAML fleet manifest, decodes it strictly
// into pkg/fleet.Fleet (unknown fields are errors) and runs
// fleet.ValidateFleet.
func LoadFleet(path string) (fleet.Fleet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fleet.Fleet{}, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return fleet.Fleet{}, fmt.Errorf("%s: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fleet.Fleet{}, fmt.Errorf("%s: want exactly one YAML document", path)
	}
	js, err := json.Marshal(doc)
	if err != nil {
		return fleet.Fleet{}, fmt.Errorf("%s: %w", path, err)
	}
	jd := json.NewDecoder(bytes.NewReader(js))
	jd.DisallowUnknownFields()
	var f fleet.Fleet
	if err := jd.Decode(&f); err != nil {
		return fleet.Fleet{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := fleet.ValidateFleet(f); err != nil {
		return fleet.Fleet{}, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// CheckLabFleet checks the shape phase 6 relies on: fleet "bluefin"
// selecting fleet=bluefin (what `enrollments approve --fleet bluefin`
// adds), the OS image image, a BatchSequence whose first batch is the
// canary ring, and a fleet-level successThreshold of 100% with none on the
// batches (F2: `fleets resume` only lowers the fleet-level value).
func CheckLabFleet(f fleet.Fleet, image string) error {
	var errs []error
	if f.APIVersion != "flightctl.io/v1beta1" || f.Kind != "Fleet" {
		errs = append(errs, fmt.Errorf("apiVersion %q kind %q, want flightctl.io/v1beta1 Fleet", f.APIVersion, f.Kind))
	}
	if f.Metadata.Name != FleetName {
		errs = append(errs, fmt.Errorf("name %q, want %s", f.Metadata.Name, FleetName))
	}
	if got := f.Spec.Selector.String(); got != "fleet="+FleetName {
		errs = append(errs, fmt.Errorf("selector %q, want fleet=%s", got, FleetName))
	}
	if got := f.Spec.Template.OSImage(); got != image {
		errs = append(errs, fmt.Errorf("os image %q, want %s", got, image))
	}
	p := f.Spec.RolloutPolicy
	if p == nil || p.DeviceSelection == nil {
		errs = append(errs, errors.New("rolloutPolicy.deviceSelection is missing"))
	} else {
		if p.SuccessThreshold != Threshold {
			errs = append(errs, fmt.Errorf("fleet successThreshold %q, want %s", p.SuccessThreshold, Threshold))
		}
		seq := p.DeviceSelection.Sequence
		if len(seq) == 0 || seq[0].Selector.String() != CanarySelector {
			errs = append(errs, fmt.Errorf("the first batch must select %s", CanarySelector))
		}
		for i, b := range seq {
			if b.SuccessThreshold != "" {
				errs = append(errs, fmt.Errorf("batch %d sets successThreshold %s; set it on the fleet only (F2)", i+1, b.SuccessThreshold))
			}
		}
	}
	if f.Status != nil {
		errs = append(errs, errors.New("the fixture must not carry a status"))
	}
	return errors.Join(errs...)
}

// Manifest returns f with its OS image and fleet-level successThreshold
// replaced, as the JSON document `bootyctl fleet fleets apply -f -` reads
// (fleet.Manifest: no status, no resource version). f is not changed.
func Manifest(f fleet.Fleet, image, threshold string) ([]byte, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	var out fleet.Fleet
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out.Spec.RolloutPolicy == nil {
		return nil, errors.New("the fleet has no rolloutPolicy")
	}
	out.Spec.Template.SetOSImage(image)
	out.Spec.RolloutPolicy.SuccessThreshold = threshold
	if err := fleet.ValidateFleet(out); err != nil {
		return nil, err
	}
	return json.Marshal(fleet.Manifest(out))
}

// FindFleet finds name in the output of `bootyctl fleet fleets list --json`.
func FindFleet(raw []byte, name string) (fleet.Fleet, bool, error) {
	var res struct {
		Items []fleet.Fleet `json:"items"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fleet.Fleet{}, false, fmt.Errorf("fleets list: %w", err)
	}
	for _, f := range res.Items {
		if f.Metadata.Name == name {
			return f, true, nil
		}
	}
	return fleet.Fleet{}, false, nil
}

// HasLine reports whether out has a line equal to line, ignoring the
// surrounding white space.
func HasLine(out, line string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}

// --- rollout ------------------------------------------------------------

// ParseRollout decodes `bootyctl fleet fleets rollout <fleet> --json`.
func ParseRollout(raw []byte) (fleet.RolloutStatus, error) {
	var rs fleet.RolloutStatus
	if err := json.Unmarshal(raw, &rs); err != nil {
		return rs, fmt.Errorf("rollout status: %w", err)
	}
	return rs, nil
}

// Finished reports whether the batch sequence has rolled out the fleet's
// current template version (Inactive, deploying == current).
func Finished(rs fleet.RolloutStatus) bool {
	return rs.State == fleet.RolloutInactive && rs.TemplateVersion != "" &&
		rs.DeployingTemplateVersion == rs.TemplateVersion
}

// UpToDate checks that the fleet has devices devices and all of them run
// the current template version.
func UpToDate(rs fleet.RolloutStatus, devices int) error {
	if rs.Devices != devices || rs.UpToDate != devices {
		return fmt.Errorf("%d/%d devices up to date, want %d/%d", rs.UpToDate, rs.Devices, devices, devices)
	}
	return nil
}

// Converged checks that the fleet moved past template version old ("" =
// any), finished rolling it out and has devices devices up to date.
func Converged(rs fleet.RolloutStatus, old string, devices int) error {
	if old != "" && rs.TemplateVersion == old {
		return fmt.Errorf("the template version is still %s", old)
	}
	if !Finished(rs) {
		return fmt.Errorf("the rollout has not finished: %s", Summary(rs))
	}
	return UpToDate(rs, devices)
}

// PerBatch reports whether rs shows a rollout between batches: the first
// batch's devices are all updated while the final batch has not completed
// and not every device is up to date.
func PerBatch(rs fleet.RolloutStatus) bool {
	n := len(rs.Batches)
	if n < 2 {
		return false
	}
	first, last := rs.Batches[0], rs.Batches[n-1]
	return first.Matching > 0 && first.Updated == first.Matching &&
		last.State != fleet.BatchComplete && rs.UpToDate < rs.Devices
}

// Suspended checks that a new template version (not old) stopped at a batch
// that missed its success threshold and that Booty can resume it.
func Suspended(rs fleet.RolloutStatus, old string) error {
	switch {
	case rs.TemplateVersion == old:
		return fmt.Errorf("the template version is still %s", old)
	case rs.State != fleet.RolloutSuspended:
		return fmt.Errorf("the rollout is %s, want %s: %s", rs.State, fleet.RolloutSuspended, Summary(rs))
	case rs.LastBatch == nil:
		return errors.New("the suspended rollout has no batch completion report")
	case rs.LastBatch.SuccessPercentage >= 100:
		return fmt.Errorf("%s reached %d%%; it did not miss the threshold", rs.LastBatch.BatchName, rs.LastBatch.SuccessPercentage)
	case !rs.CanResume:
		return fmt.Errorf("the rollout cannot be resumed through Booty: %s", rs.ResumeReason)
	}
	return nil
}

// CheckPlan checks the batches Booty derives from the fixture: the canary
// batch, then flightctl's final implicit batch, both at threshold.
func CheckPlan(rs fleet.RolloutStatus, threshold string) error {
	want := []fleet.BatchProgress{
		{Name: "batch 1", Selector: CanarySelector, SuccessThreshold: threshold},
		{Name: "final implicit batch", Selector: "(remaining devices)", SuccessThreshold: threshold},
	}
	if len(rs.Batches) != len(want) {
		return fmt.Errorf("%d batches, want %d: %s", len(rs.Batches), len(want), Summary(rs))
	}
	var errs []error
	for i, w := range want {
		b := rs.Batches[i]
		if b.Name != w.Name || b.Selector != w.Selector || b.SuccessThreshold != w.SuccessThreshold {
			errs = append(errs, fmt.Errorf("batch %d is %q selecting %q at %s, want %q selecting %q at %s",
				i, b.Name, b.Selector, b.SuccessThreshold, w.Name, w.Selector, w.SuccessThreshold))
		}
	}
	return errors.Join(errs...)
}

// Summary is a one-line view of rs for logs and errors.
func Summary(rs fleet.RolloutStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s version %s deploying %s, %d/%d up to date", rs.State,
		orDash(rs.TemplateVersion), orDash(rs.DeployingTemplateVersion), rs.UpToDate, rs.Devices)
	for _, bp := range rs.Batches {
		fmt.Fprintf(&b, "; %s %s %d/%d", bp.Name, bp.State, bp.Updated, bp.Matching)
	}
	if r := rs.LastBatch; r != nil {
		fmt.Fprintf(&b, "; last %s %d%%", r.BatchName, r.SuccessPercentage)
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// --- template versions --------------------------------------------------

// VersionRow is one row of `bootyctl fleet fleets versions <fleet>`.
type VersionRow struct {
	Name, Age, Image string
}

// ParseVersions parses the NAME AGE IMAGE table, newest first
// (cmd/bootyctl/fleet_fleets.go). Ages have no spaces ("5m", "2h").
func ParseVersions(out string) ([]VersionRow, error) {
	var rows []VersionRow
	header := false
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
			continue
		case !header:
			if strings.Join(f, " ") != "NAME AGE IMAGE" {
				return nil, fmt.Errorf("versions: header %q, want NAME AGE IMAGE", line)
			}
			header = true
		case len(f) != 3:
			return nil, fmt.Errorf("versions: row %q does not have 3 columns", line)
		default:
			rows = append(rows, VersionRow{Name: f[0], Age: f[1], Image: f[2]})
		}
	}
	if !header {
		return nil, errors.New("versions: empty output")
	}
	return rows, nil
}

// RollbackTarget is the newest template version with image that is not
// current, the argument of `fleets rollback --to`.
func RollbackTarget(rows []VersionRow, image, current string) (string, error) {
	for _, r := range rows {
		if r.Image == image && r.Name != current {
			return r.Name, nil
		}
	}
	return "", fmt.Errorf("no template version other than %s has image %s", orDash(current), image)
}

// --- cluster ------------------------------------------------------------

// PodsReady checks a `kubectl get pods -o json` list: at least one pod,
// and every pod Succeeded or Ready. A failed pod of a Job is a retried
// attempt and is skipped; the Job's own health is Argo CD's to judge.
func PodsReady(raw []byte) error {
	var pl struct {
		Items []struct {
			Metadata struct {
				Name            string `json:"name"`
				OwnerReferences []struct {
					Kind string `json:"kind"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Status struct {
				Phase      string `json:"phase"`
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &pl); err != nil {
		return fmt.Errorf("pod list: %w", err)
	}
	if len(pl.Items) == 0 {
		return errors.New("no pods")
	}
	var notReady []string
	for _, p := range pl.Items {
		if p.Status.Phase == "Failed" && len(p.Metadata.OwnerReferences) > 0 && p.Metadata.OwnerReferences[0].Kind == "Job" {
			continue
		}
		ready := p.Status.Phase == "Succeeded"
		for _, c := range p.Status.Conditions {
			ready = ready || (c.Type == "Ready" && c.Status == "True")
		}
		if !ready {
			notReady = append(notReady, p.Metadata.Name+" ("+p.Status.Phase+")")
		}
	}
	if len(notReady) > 0 {
		return fmt.Errorf("pods not Ready: %s", strings.Join(notReady, ", "))
	}
	return nil
}

var evictedRe = regexp.MustCompile(`^pod/\S+ evicted$`)

// CountEvicted counts the "pod/<name> evicted" lines of `kubectl drain`.
func CountEvicted(out string) int {
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if evictedRe.MatchString(strings.TrimSpace(l)) {
			n++
		}
	}
	return n
}

// WaveBMinMemBytes is the MemAvailable wave B needs once node2 is off,
// before ws1 and ws2 start (spec §4.7): their memory, 8.5 GiB. node1, the
// lab Booty and the lab's containers keep running, so MemAvailable already
// excludes them. Any headroom on top would fail hosts that preflight
// accepts: 22 GiB before `up`, less node1's 12 GiB and about 1 GiB for the
// lab Booty and the containers, leaves about 9 GiB here.
var WaveBMinMemBytes = uint64(labenv.WS1.MemoryMiB+labenv.WS2.MemoryMiB) << 20

// CheckWaveBMemory fails, naming the shortfall, when avail is below
// WaveBMinMemBytes.
func CheckWaveBMemory(avail uint64) error {
	if avail < WaveBMinMemBytes {
		return fmt.Errorf("MemAvailable is %.1f GiB with node2 off; starting ws1 and ws2 needs %.1f GiB (spec §4.7)",
			float64(avail)/(1<<30), float64(WaveBMinMemBytes)/(1<<30))
	}
	return nil
}
