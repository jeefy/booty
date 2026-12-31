package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Fleet types follow flightctl's v1beta1 OpenAPI schema (api/core/v1beta1
// /openapi.yaml at the chart's v1.4.1): FleetSpec has selector,
// rolloutPolicy and template; the device template spec is kept as raw
// JSON so config/applications/systemd survive a round trip.

// Fleet is a flightctl Fleet.
type Fleet struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   Meta         `json:"metadata"`
	Spec       FleetSpec    `json:"spec"`
	Status     *FleetStatus `json:"status,omitempty"`
}

// LabelSelector is flightctl's LabelSelector.
type LabelSelector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []MatchExpression `json:"matchExpressions,omitempty"`
}

// MatchExpression is one selector requirement (In, NotIn, Exists,
// DoesNotExist).
type MatchExpression struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

// FleetSpec is flightctl's FleetSpec.
type FleetSpec struct {
	Selector      *LabelSelector `json:"selector,omitempty"`
	RolloutPolicy *RolloutPolicy `json:"rolloutPolicy,omitempty"`
	Template      FleetTemplate  `json:"template"`
}

// FleetTemplate is the device template. Spec is a DeviceSpec.
type FleetTemplate struct {
	Metadata *TemplateMeta  `json:"metadata,omitempty"`
	Spec     map[string]any `json:"spec"`
}

// TemplateMeta is the part of ObjectMeta a template carries.
type TemplateMeta struct {
	Labels map[string]string `json:"labels,omitempty"`
}

// OSImage is spec.template.spec.os.image ("" when unset).
func (t FleetTemplate) OSImage() string {
	os, _ := t.Spec["os"].(map[string]any)
	s, _ := os["image"].(string)
	return s
}

// SetOSImage sets spec.template.spec.os.image ("" removes os).
func (t *FleetTemplate) SetOSImage(image string) {
	if t.Spec == nil {
		t.Spec = map[string]any{}
	}
	if image == "" {
		delete(t.Spec, "os")
		return
	}
	os, _ := t.Spec["os"].(map[string]any)
	if os == nil {
		os = map[string]any{}
	}
	os["image"] = image
	t.Spec["os"] = os
}

// RolloutPolicy is flightctl's RolloutPolicy.
type RolloutPolicy struct {
	DisruptionBudget     *DisruptionBudget `json:"disruptionBudget,omitempty"`
	DeviceSelection      *DeviceSelection  `json:"deviceSelection,omitempty"`
	SuccessThreshold     string            `json:"successThreshold,omitempty"`
	DefaultUpdateTimeout string            `json:"defaultUpdateTimeout,omitempty"`
	// DeltaGeneration is passed through untouched.
	DeltaGeneration json.RawMessage `json:"deltaGeneration,omitempty"`
}

// DeviceSelection is RolloutDeviceSelection; BatchSequence is the only
// strategy flightctl has.
type DeviceSelection struct {
	Strategy string  `json:"strategy"`
	Sequence []Batch `json:"sequence,omitempty"`
}

// StrategyBatchSequence is the BatchSequence strategy.
const StrategyBatchSequence = "BatchSequence"

// Batch is one element of a batch sequence.
type Batch struct {
	Selector         *LabelSelector `json:"selector,omitempty"`
	SuccessThreshold string         `json:"successThreshold,omitempty"`
	Limit            *BatchLimit    `json:"limit,omitempty"`
}

// BatchLimit is a device count ("5", sent as a number) or a percentage
// ("20%").
type BatchLimit string

// MarshalJSON sends counts as numbers and percentages as strings.
func (l BatchLimit) MarshalJSON() ([]byte, error) {
	if n, err := strconv.Atoi(string(l)); err == nil {
		return json.Marshal(n)
	}
	return json.Marshal(string(l))
}

// UnmarshalJSON accepts a number or a string.
func (l *BatchLimit) UnmarshalJSON(b []byte) error {
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*l = BatchLimit(n.String())
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("batch limit must be a number or a percentage: %w", err)
	}
	*l = BatchLimit(s)
	return nil
}

// DisruptionBudget is flightctl's DisruptionBudget.
type DisruptionBudget struct {
	GroupBy        []string `json:"groupBy,omitempty"`
	MinAvailable   *int     `json:"minAvailable,omitempty"`
	MaxUnavailable *int     `json:"maxUnavailable,omitempty"`
}

// FleetStatus is flightctl's FleetStatus.
type FleetStatus struct {
	Rollout *struct {
		CurrentBatch *int `json:"currentBatch,omitempty"`
	} `json:"rollout,omitempty"`
	Conditions      []Condition     `json:"conditions"`
	DevicesSummary  *DevicesSummary `json:"devicesSummary,omitempty"`
	DeltaGeneration json.RawMessage `json:"deltaGeneration,omitempty"`
}

// DevicesSummary counts the fleet's devices by status.
type DevicesSummary struct {
	Total             int64            `json:"total"`
	ApplicationStatus map[string]int64 `json:"applicationStatus"`
	SummaryStatus     map[string]int64 `json:"summaryStatus"`
	UpdateStatus      map[string]int64 `json:"updateStatus"`
}

// Condition returns the condition of type t, if any.
func (f Fleet) Condition(t string) *Condition {
	if f.Status == nil {
		return nil
	}
	for i := range f.Status.Conditions {
		if f.Status.Conditions[i].Type == t {
			return &f.Status.Conditions[i]
		}
	}
	return nil
}

// ManagedBy is the ResourceSync that owns the fleet ("" if none).
// flightctl sets metadata.owner to "ResourceSync/<name>" and refuses
// spec/label changes from the API on such fleets.
func (f Fleet) ManagedBy() string {
	name, ok := strings.CutPrefix(f.Metadata.Owner, "ResourceSync/")
	if !ok {
		return ""
	}
	return name
}

// TemplateVersion is a frozen copy of a fleet's device template.
type TemplateVersion struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       struct {
		Fleet string `json:"fleet"`
	} `json:"spec"`
	// Status is a DeviceSpec plus updatedAt and conditions.
	Status map[string]any `json:"status,omitempty"`
}

// DeviceSpec is the template spec the version froze (status minus
// updatedAt and conditions).
func (tv TemplateVersion) DeviceSpec() map[string]any {
	out := map[string]any{}
	for k, v := range tv.Status {
		if k == "updatedAt" || k == "conditions" {
			continue
		}
		out[k] = v
	}
	return out
}

// ResourceSync syncs fleet definitions from a Repository.
type ResourceSync struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       struct {
		Type           string `json:"type,omitempty"`
		Repository     string `json:"repository"`
		TargetRevision string `json:"targetRevision"`
		Path           string `json:"path"`
	} `json:"spec"`
	Status *struct {
		ObservedCommit     string      `json:"observedCommit,omitempty"`
		ObservedGeneration int64       `json:"observedGeneration,omitempty"`
		Conditions         []Condition `json:"conditions"`
	} `json:"status,omitempty"`
}

// Repository is a flightctl Repository (git, http or oci).
type Repository struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       struct {
		Type string `json:"type"`
		URL  string `json:"url,omitempty"`
		// Registry is set for oci repositories.
		Registry string `json:"registry,omitempty"`
	} `json:"spec"`
	Status *struct {
		Conditions []Condition `json:"conditions"`
	} `json:"status,omitempty"`
}

// ListFleets returns fleets sorted by name.
func (c *Client) ListFleets(ctx context.Context) ([]Fleet, error) {
	items, err := listAll[Fleet](ctx, c, "/api/v1/fleets", nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Metadata.Name < items[j].Metadata.Name })
	return items, nil
}

// GetFleet returns one fleet with its devices summary.
func (c *Client) GetFleet(ctx context.Context, name string) (*Fleet, error) {
	p, err := one("fleets", name)
	if err != nil {
		return nil, err
	}
	var f Fleet
	return &f, c.Get(ctx, p+"?addDevicesSummary=true", &f)
}

// writable is the part of a fleet flightctl accepts on create/replace
// (status, owner and annotations are managed fields it discards).
func writable(f Fleet) Fleet {
	return Fleet{
		APIVersion: "flightctl.io/v1beta1", Kind: "Fleet",
		Metadata: Meta{Name: f.Metadata.Name, Labels: f.Metadata.Labels, ResourceVersion: f.Metadata.ResourceVersion},
		Spec:     f.Spec,
	}
}

// CreateFleet creates a fleet.
func (c *Client) CreateFleet(ctx context.Context, f Fleet) (*Fleet, error) {
	if err := ValidName(f.Metadata.Name); err != nil {
		return nil, err
	}
	var out Fleet
	return &out, c.Do(ctx, http.MethodPost, "/api/v1/fleets", "", writable(f), &out)
}

// ReplaceFleet replaces a fleet's labels and spec. A non-empty
// metadata.resourceVersion makes flightctl reject a stale write (409).
func (c *Client) ReplaceFleet(ctx context.Context, f Fleet) (*Fleet, error) {
	p, err := one("fleets", f.Metadata.Name)
	if err != nil {
		return nil, err
	}
	var out Fleet
	return &out, c.Do(ctx, http.MethodPut, p, "", writable(f), &out)
}

// DeleteFleet deletes a fleet (its devices stay, unowned).
func (c *Client) DeleteFleet(ctx context.Context, name string) error {
	p, err := one("fleets", name)
	if err != nil {
		return err
	}
	return c.Do(ctx, http.MethodDelete, p, "", nil, nil)
}

// ListTemplateVersions returns a fleet's template versions, newest first.
func (c *Client) ListTemplateVersions(ctx context.Context, fleetName string) ([]TemplateVersion, error) {
	p, err := one("fleets", fleetName)
	if err != nil {
		return nil, err
	}
	items, err := listAll[TemplateVersion](ctx, c, p+"/templateversions", nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return newerTV(items[i], items[j]) })
	return items, nil
}

func newerTV(a, b TemplateVersion) bool {
	if a.Metadata.CreationTimestamp != nil && b.Metadata.CreationTimestamp != nil &&
		!a.Metadata.CreationTimestamp.Equal(*b.Metadata.CreationTimestamp) {
		return a.Metadata.CreationTimestamp.After(*b.Metadata.CreationTimestamp)
	}
	// Names are v<generation>[-<hash>].
	ga, gb := tvGeneration(a.Metadata.Name), tvGeneration(b.Metadata.Name)
	if ga != gb {
		return ga > gb
	}
	return a.Metadata.Name > b.Metadata.Name
}

func tvGeneration(name string) int64 {
	s, _, _ := strings.Cut(strings.TrimPrefix(name, "v"), "-")
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// GetTemplateVersion returns one template version.
func (c *Client) GetTemplateVersion(ctx context.Context, fleetName, name string) (*TemplateVersion, error) {
	p, err := one("fleets", fleetName)
	if err != nil {
		return nil, err
	}
	if err := ValidName(name); err != nil {
		return nil, err
	}
	var tv TemplateVersion
	return &tv, c.Get(ctx, p+"/templateversions/"+name, &tv)
}

// ListResourceSyncs returns the resource syncs sorted by name.
func (c *Client) ListResourceSyncs(ctx context.Context) ([]ResourceSync, error) {
	items, err := listAll[ResourceSync](ctx, c, "/api/v1/resourcesyncs", nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Metadata.Name < items[j].Metadata.Name })
	return items, nil
}

// GetResourceSync returns one resource sync.
func (c *Client) GetResourceSync(ctx context.Context, name string) (*ResourceSync, error) {
	p, err := one("resourcesyncs", name)
	if err != nil {
		return nil, err
	}
	var rs ResourceSync
	return &rs, c.Get(ctx, p, &rs)
}

// ListRepositories returns the repositories sorted by name.
func (c *Client) ListRepositories(ctx context.Context) ([]Repository, error) {
	items, err := listAll[Repository](ctx, c, "/api/v1/repositories", nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Metadata.Name < items[j].Metadata.Name })
	return items, nil
}

// --- validation ---------------------------------------------------------

// ErrInvalidFleet wraps fleet validation errors.
var ErrInvalidFleet = errors.New("invalid fleet")

var (
	durationRe   = regexp.MustCompile(`^(?:[1-9]\d*)?\d[smh]$`)
	labelKeyRe   = regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_/.]*)?[A-Za-z0-9]$`)
	selectorOps  = map[string]bool{"In": true, "NotIn": true, "Exists": true, "DoesNotExist": true}
	resourceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

// ParsePercentage parses "N%" (0..100).
func ParsePercentage(p string) (int, error) {
	s, ok := strings.CutSuffix(p, "%")
	if !ok || s == "" {
		return 0, fmt.Errorf("%q is not a percentage (N%%)", p)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 100 {
		return 0, fmt.Errorf("%q must be between 0%% and 100%%", p)
	}
	return n, nil
}

func validateSelector(where string, s *LabelSelector) []error {
	if s == nil {
		return nil
	}
	var errs []error
	for _, e := range s.MatchExpressions {
		if !labelKeyRe.MatchString(e.Key) {
			errs = append(errs, fmt.Errorf("%s: invalid key %q", where, e.Key))
		}
		if !selectorOps[e.Operator] {
			errs = append(errs, fmt.Errorf("%s: operator %q must be In, NotIn, Exists or DoesNotExist", where, e.Operator))
		}
		if (e.Operator == "In" || e.Operator == "NotIn") && len(e.Values) == 0 {
			errs = append(errs, fmt.Errorf("%s: %s %s needs values", where, e.Key, e.Operator))
		}
		if (e.Operator == "Exists" || e.Operator == "DoesNotExist") && len(e.Values) > 0 {
			errs = append(errs, fmt.Errorf("%s: %s %s takes no values", where, e.Key, e.Operator))
		}
	}
	for k := range s.MatchLabels {
		if !labelKeyRe.MatchString(k) {
			errs = append(errs, fmt.Errorf("%s: invalid label key %q", where, k))
		}
	}
	return errs
}

// ValidateRolloutPolicy mirrors flightctl's RolloutPolicy.Validate.
func ValidateRolloutPolicy(r *RolloutPolicy) []error {
	if r == nil {
		return nil
	}
	var errs []error
	if r.DeviceSelection == nil && r.DisruptionBudget == nil && len(r.DeltaGeneration) == 0 {
		errs = append(errs, errors.New("rolloutPolicy needs deviceSelection, disruptionBudget or deltaGeneration"))
	}
	if ds := r.DeviceSelection; ds != nil {
		if ds.Strategy != StrategyBatchSequence {
			errs = append(errs, fmt.Errorf("deviceSelection.strategy must be %s", StrategyBatchSequence))
		}
		if len(ds.Sequence) == 0 {
			errs = append(errs, errors.New("deviceSelection.sequence needs at least one batch"))
		}
		for i, b := range ds.Sequence {
			where := fmt.Sprintf("batch %d", i+1)
			errs = append(errs, validateSelector(where+" selector", b.Selector)...)
			if b.SuccessThreshold != "" {
				if _, err := ParsePercentage(b.SuccessThreshold); err != nil {
					errs = append(errs, fmt.Errorf("%s successThreshold: %w", where, err))
				}
			}
			if b.Limit != nil {
				l := string(*b.Limit)
				if strings.HasSuffix(l, "%") {
					if _, err := ParsePercentage(l); err != nil {
						errs = append(errs, fmt.Errorf("%s limit: %w", where, err))
					}
				} else if n, err := strconv.Atoi(l); err != nil || n < 1 {
					errs = append(errs, fmt.Errorf("%s limit %q must be a positive count or a percentage", where, l))
				}
			}
		}
	}
	if d := r.DisruptionBudget; d != nil {
		if d.MinAvailable == nil && d.MaxUnavailable == nil {
			errs = append(errs, errors.New("disruptionBudget needs minAvailable or maxUnavailable"))
		}
		if d.MinAvailable != nil && *d.MinAvailable < 1 {
			errs = append(errs, errors.New("disruptionBudget.minAvailable must be at least 1"))
		}
		if d.MaxUnavailable != nil && *d.MaxUnavailable < 1 {
			errs = append(errs, errors.New("disruptionBudget.maxUnavailable must be at least 1"))
		}
		seen := map[string]bool{}
		for _, k := range d.GroupBy {
			if seen[k] {
				errs = append(errs, fmt.Errorf("disruptionBudget.groupBy %q is repeated", k))
			}
			seen[k] = true
			if !labelKeyRe.MatchString(k) {
				errs = append(errs, fmt.Errorf("disruptionBudget.groupBy: invalid label key %q", k))
			}
		}
	}
	if r.SuccessThreshold != "" {
		if _, err := ParsePercentage(r.SuccessThreshold); err != nil {
			errs = append(errs, fmt.Errorf("successThreshold: %w", err))
		}
	}
	if r.DefaultUpdateTimeout != "" && !durationRe.MatchString(r.DefaultUpdateTimeout) {
		errs = append(errs, fmt.Errorf("defaultUpdateTimeout %q must look like 30s, 10m or 2h", r.DefaultUpdateTimeout))
	}
	return errs
}

// ValidateFleet checks what Booty can check before flightctl sees the
// fleet (flightctl validates the rest of the device template itself).
func ValidateFleet(f Fleet) error {
	var errs []error
	if !resourceName.MatchString(f.Metadata.Name) {
		errs = append(errs, fmt.Errorf("name %q must be a lower-case RFC 1123 name", f.Metadata.Name))
	}
	errs = append(errs, validateSelector("selector", f.Spec.Selector)...)
	errs = append(errs, ValidateRolloutPolicy(f.Spec.RolloutPolicy)...)
	if f.Spec.Template.Spec == nil {
		errs = append(errs, errors.New("spec.template.spec is required"))
	}
	errs = append(errs, validateTemplateRefs(f.Spec.Template.Spec)...)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalidFleet, errors.Join(errs...))
}

// --- selectors ----------------------------------------------------------

// Matches reports whether labels satisfy s (nil matches everything, as
// a batch without a selector takes any of the fleet's devices).
func (s *LabelSelector) Matches(labels map[string]string) bool {
	if s == nil {
		return true
	}
	for k, v := range s.MatchLabels {
		if cur, ok := labels[k]; !ok || cur != v {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		v, ok := labels[e.Key]
		in := false
		for _, x := range e.Values {
			in = in || x == v
		}
		switch e.Operator {
		case "In":
			if !ok || !in {
				return false
			}
		case "NotIn":
			if ok && in {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		}
	}
	return true
}

// String renders s as a label selector query ("" for nil/empty).
func (s *LabelSelector) String() string {
	if s == nil {
		return ""
	}
	var parts []string
	keys := make([]string, 0, len(s.MatchLabels))
	for k := range s.MatchLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+s.MatchLabels[k])
	}
	for _, e := range s.MatchExpressions {
		switch e.Operator {
		case "In", "NotIn":
			parts = append(parts, fmt.Sprintf("%s %s (%s)", e.Key, strings.ToLower(e.Operator), strings.Join(e.Values, ",")))
		case "Exists":
			parts = append(parts, e.Key)
		case "DoesNotExist":
			parts = append(parts, "!"+e.Key)
		}
	}
	return strings.Join(parts, ",")
}

// Manifest is f as a Git-committable document: apiVersion, kind, name,
// labels and spec (no status or managed metadata).
func Manifest(f Fleet) map[string]any {
	b, _ := json.Marshal(writable(f))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if md, ok := m["metadata"].(map[string]any); ok {
		delete(md, "resourceVersion")
	}
	return m
}
