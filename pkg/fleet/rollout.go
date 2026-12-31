package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Rollout state lives in fleet annotations the flightctl fleet
// controller owns (api/core/v1beta1/consts.go). The user API strips
// annotations from writes, so Booty can read but not set them.
const (
	AnnotationTemplateVersion          = "fleet-controller/templateVersion"
	AnnotationDeployingTemplateVersion = "fleet-controller/deployingTemplateVersion"
	AnnotationBatchNumber              = "fleet-controller/batchNumber"
	AnnotationRolloutApproved          = "fleet-controller/rolloutApproved"
	AnnotationRolloutApprovalMethod    = "fleet-controller/rolloutApprovalMethod"
	AnnotationLastBatchReport          = "fleet-controller/lastBatchCompletionReport"
	// Device annotations.
	AnnotationDeviceTemplateVersion         = "fleet-controller/templateVersion"
	AnnotationDeviceRenderedTemplateVersion = "fleet-controller/renderedTemplateVersion"
	AnnotationDeviceSelectedForRollout      = "fleet-controller/selectedForRollout"

	// ConditionRolloutInProgress is the fleet's rollout condition; its
	// reason is Inactive, Active, Suspended or Waiting.
	ConditionRolloutInProgress = "RolloutInProgress"

	// DefaultSuccessThreshold applies when neither the policy nor the
	// batch sets one (flightctl's DefaultSuccessThreshold).
	DefaultSuccessThreshold = 90
)

// Rollout states (the RolloutInProgress reasons, plus "None" when the
// fleet has no batch sequence).
const (
	RolloutNone      = "None"
	RolloutInactive  = "Inactive"
	RolloutActive    = "Active"
	RolloutSuspended = "Suspended"
	RolloutWaiting   = "Waiting"
)

// Batch states.
const (
	BatchPending   = "Pending"
	BatchActive    = "Active"
	BatchSuspended = "Suspended"
	BatchComplete  = "Complete"
)

// BatchReport is RolloutBatchCompletionReport.
type BatchReport struct {
	BatchName         string `json:"batchName"`
	SuccessPercentage int64  `json:"successPercentage"`
	Total             int64  `json:"total"`
	Successful        int64  `json:"successful"`
	Failed            int64  `json:"failed"`
	TimedOut          int64  `json:"timedOut"`
}

// BatchProgress is one batch of the rollout.
type BatchProgress struct {
	// Index is 0-based; len(sequence) is flightctl's implicit final
	// batch (every remaining device).
	Index            int    `json:"index"`
	Name             string `json:"name"`
	Selector         string `json:"selector"`
	Limit            string `json:"limit,omitempty"`
	SuccessThreshold string `json:"successThreshold"`
	State            string `json:"state"`
	// Matching: fleet devices the batch selector matches (a device a
	// previous batch took is counted there too; the limit caps how many
	// the batch takes).
	Matching int `json:"matching"`
	// Selected: devices flightctl marked for the current batch.
	Selected int `json:"selected"`
	// Updated: matching devices that rendered the fleet's template
	// version and report UpToDate.
	Updated int `json:"updated"`
}

// RolloutStatus is Booty's view of a fleet rollout.
type RolloutStatus struct {
	State           string `json:"state"`
	Message         string `json:"message,omitempty"`
	TemplateVersion string `json:"templateVersion,omitempty"`
	// DeployingTemplateVersion is the version the batch sequence is
	// rolling out.
	DeployingTemplateVersion string `json:"deployingTemplateVersion,omitempty"`
	// CurrentBatch is -1 for flightctl's preliminary batch.
	CurrentBatch   *int            `json:"currentBatch,omitempty"`
	BatchName      string          `json:"batchName,omitempty"`
	Approved       bool            `json:"approved"`
	ApprovalMethod string          `json:"approvalMethod,omitempty"`
	LastBatch      *BatchReport    `json:"lastBatchReport,omitempty"`
	Batches        []BatchProgress `json:"batches"`
	Devices        int             `json:"devices"`
	UpToDate       int             `json:"upToDate"`
	// CanResume: Booty can continue a suspended rollout (see Resume).
	CanResume    bool   `json:"canResume"`
	ResumeReason string `json:"resumeReason,omitempty"`
}

func batchName(i, n int) string {
	switch {
	case i < 0:
		return "preliminary batch"
	case i < n:
		return fmt.Sprintf("batch %d", i+1)
	case i == n:
		return "final implicit batch"
	}
	return fmt.Sprintf("unexpected batch %d", i+1)
}

// effectiveThreshold is the threshold a batch must meet before the
// following batch is approved.
func effectiveThreshold(p *RolloutPolicy, b *Batch) string {
	if b != nil && b.SuccessThreshold != "" {
		return b.SuccessThreshold
	}
	if p != nil && p.SuccessThreshold != "" {
		return p.SuccessThreshold
	}
	return strconv.Itoa(DefaultSuccessThreshold) + "%"
}

// Rollout computes the rollout status of f from its annotations,
// conditions and devices (the fleet's own devices).
func Rollout(f Fleet, devices []Device) RolloutStatus {
	a := f.Metadata.Annotations
	rs := RolloutStatus{
		State: RolloutNone, TemplateVersion: a[AnnotationTemplateVersion],
		DeployingTemplateVersion: a[AnnotationDeployingTemplateVersion],
		Approved:                 a[AnnotationRolloutApproved] == "true",
		ApprovalMethod:           a[AnnotationRolloutApprovalMethod],
		Batches:                  []BatchProgress{},
	}
	if c := f.Condition(ConditionRolloutInProgress); c != nil {
		rs.State, rs.Message = c.Reason, c.Message
		if rs.State == "" {
			rs.State = RolloutInactive
		}
	}
	if v, ok := a[AnnotationLastBatchReport]; ok {
		var r BatchReport
		if json.Unmarshal([]byte(v), &r) == nil {
			rs.LastBatch = &r
		}
	}
	upToDate := func(d Device) bool {
		return d.Metadata.Annotations[AnnotationDeviceRenderedTemplateVersion] == rs.TemplateVersion &&
			rs.TemplateVersion != "" && d.Status != nil && d.Status.Updated.Status == "UpToDate"
	}
	rs.Devices = len(devices)
	for _, d := range devices {
		if upToDate(d) {
			rs.UpToDate++
		}
	}
	p := f.Spec.RolloutPolicy
	if p == nil || p.DeviceSelection == nil {
		if rs.State == RolloutNone && rs.TemplateVersion != "" {
			rs.Message = "no batch sequence: every device gets a new template version at once"
		}
		rs.ResumeReason = "the fleet has no batch sequence"
		return rs
	}
	if rs.State == RolloutNone {
		rs.State = RolloutInactive
	}
	seq := p.DeviceSelection.Sequence
	cur := -1
	if v, ok := a[AnnotationBatchNumber]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			cur = n
		}
	}
	if _, ok := a[AnnotationBatchNumber]; ok || rs.State != RolloutInactive {
		c := cur
		rs.CurrentBatch, rs.BatchName = &c, batchName(cur, len(seq))
	}
	finished := rs.State == RolloutInactive && rs.DeployingTemplateVersion != "" &&
		rs.DeployingTemplateVersion == rs.TemplateVersion
	for i := 0; i <= len(seq); i++ {
		var b *Batch
		bp := BatchProgress{Index: i, Name: batchName(i, len(seq))}
		if i < len(seq) {
			b = &seq[i]
			bp.Selector = b.Selector.String()
			if b.Limit != nil {
				bp.Limit = string(*b.Limit)
			}
		} else {
			bp.Selector = "(remaining devices)"
		}
		bp.SuccessThreshold = effectiveThreshold(p, b)
		switch {
		case finished || i < cur:
			bp.State = BatchComplete
		case i == cur && (rs.State == RolloutSuspended || rs.State == RolloutWaiting):
			bp.State = BatchSuspended
		case i == cur && rs.State == RolloutActive:
			bp.State = BatchActive
		default:
			bp.State = BatchPending
		}
		for _, d := range devices {
			if b != nil && !b.Selector.Matches(d.Metadata.Labels) {
				continue
			}
			bp.Matching++
			if i == cur && d.Metadata.Annotations[AnnotationDeviceSelectedForRollout] != "" {
				bp.Selected++
			}
			if upToDate(d) {
				bp.Updated++
			}
		}
		rs.Batches = append(rs.Batches, bp)
	}
	_, rs.ResumeReason = resumeThreshold(f, rs)
	rs.CanResume = rs.ResumeReason == ""
	return rs
}

// ErrNotResumable: Booty cannot continue this rollout.
var ErrNotResumable = errors.New("rollout cannot be resumed")

// resumeThreshold is the highest fleet-level successThreshold that lets
// the suspended batch proceed, or why there is none.
func resumeThreshold(f Fleet, rs RolloutStatus) (int, string) {
	if rs.State != RolloutSuspended {
		return 0, "the rollout is not suspended"
	}
	if rs.LastBatch == nil {
		return 0, "flightctl has no completion report for the last batch"
	}
	seq := f.Spec.RolloutPolicy.DeviceSelection.Sequence
	if rs.CurrentBatch != nil && *rs.CurrentBatch >= 0 && *rs.CurrentBatch < len(seq) &&
		seq[*rs.CurrentBatch].SuccessThreshold != "" {
		return 0, fmt.Sprintf("%s sets its own successThreshold; changing it would restart the batch sequence (edit the rollout policy instead)", rs.BatchName)
	}
	return int(rs.LastBatch.SuccessPercentage), ""
}

// Resume returns f with rolloutPolicy.successThreshold lowered so the
// suspended batch is approved on the next reconcile. threshold is the
// requested value ("" = the last batch's success percentage); it may not
// exceed what the last batch achieved.
//
// flightctl has no resume call: a BatchSequence rollout suspends when a
// batch ends below the success threshold and the next batch is approved
// automatically once the threshold is met. The fleet-level threshold is
// not part of the batch-sequence digest, so changing it continues the
// current rollout instead of restarting it; it stays lowered for later
// batches until it is edited back.
func Resume(f Fleet, devices []Device, threshold string) (Fleet, error) {
	rs := Rollout(f, devices)
	max, why := resumeThreshold(f, rs)
	if why != "" {
		return f, fmt.Errorf("%w: %s", ErrNotResumable, why)
	}
	n := max
	if threshold != "" {
		v, err := ParsePercentage(threshold)
		if err != nil {
			return f, fmt.Errorf("%w: %w", ErrInvalidFleet, err)
		}
		if v > max {
			return f, fmt.Errorf("%w: %s is above the last batch's %d%% success", ErrNotResumable, threshold, max)
		}
		n = v
	}
	out := deepCopy(f)
	out.Spec.RolloutPolicy.SuccessThreshold = strconv.Itoa(n) + "%"
	return out, nil
}

// Rollback returns f with its device template set back to tv's. flightctl
// has no rollback call; the change creates a new template version that
// rolls out under the fleet's rollout policy like any other edit.
func Rollback(f Fleet, tv TemplateVersion) (Fleet, error) {
	if tv.Spec.Fleet != "" && tv.Spec.Fleet != f.Metadata.Name {
		return f, fmt.Errorf("%w: template version %s belongs to fleet %s", ErrInvalidFleet, tv.Metadata.Name, tv.Spec.Fleet)
	}
	if tv.Metadata.Name == f.Metadata.Annotations[AnnotationTemplateVersion] {
		return f, fmt.Errorf("%w: %s is the current template version", ErrInvalidFleet, tv.Metadata.Name)
	}
	if len(tv.Status) == 0 {
		return f, fmt.Errorf("%w: template version %s has no frozen spec", ErrInvalidFleet, tv.Metadata.Name)
	}
	out := deepCopy(f)
	out.Spec.Template.Spec = tv.DeviceSpec()
	return out, nil
}

func deepCopy(f Fleet) Fleet {
	b, _ := json.Marshal(f)
	var out Fleet
	_ = json.Unmarshal(b, &out)
	return out
}
