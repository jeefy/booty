package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// The flightctl v1beta1 resources Booty reads. Only the fields Booty
// filters or summarises on are typed; the rest is kept as raw JSON so the
// UI and CLI see what flightctl returned.

// Meta is flightctl's ObjectMeta.
type Meta struct {
	Name              string            `json:"name"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	Owner             string            `json:"owner,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
}

// Condition is a flightctl status condition.
type Condition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
	LastTransitionTime *time.Time `json:"lastTransitionTime,omitempty"`
}

// StatusInfo is a {status, info} pair (device summary, updated, ...).
type StatusInfo struct {
	Status string `json:"status"`
	Info   string `json:"info,omitempty"`
}

// EnrollmentRequest is a device asking to join.
type EnrollmentRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       struct {
		CSR          string            `json:"csr"`
		Labels       map[string]string `json:"labels,omitempty"`
		DeviceStatus json.RawMessage   `json:"deviceStatus,omitempty"`
	} `json:"spec"`
	Status *EnrollmentRequestStatus `json:"status,omitempty"`
}

// EnrollmentRequestStatus holds the approval outcome.
type EnrollmentRequestStatus struct {
	Certificate string          `json:"certificate,omitempty"`
	Conditions  []Condition     `json:"conditions"`
	Approval    *ApprovalStatus `json:"approval,omitempty"`
}

// ApprovalStatus is EnrollmentRequestApprovalStatus.
type ApprovalStatus struct {
	Approved   bool              `json:"approved"`
	Labels     map[string]string `json:"labels,omitempty"`
	ApprovedBy string            `json:"approvedBy,omitempty"`
	ApprovedAt *time.Time        `json:"approvedAt,omitempty"`
}

// State is "Pending", "Approved" or "Denied".
func (e EnrollmentRequest) State() string {
	if e.Status != nil {
		if e.Status.Approval != nil {
			if e.Status.Approval.Approved {
				return "Approved"
			}
			return "Denied"
		}
		for _, c := range e.Status.Conditions {
			if c.Type == "Approved" && c.Status == "True" {
				return "Approved"
			}
			if c.Type == "Denied" && c.Status == "True" {
				return "Denied"
			}
		}
	}
	return "Pending"
}

// Device is a managed device.
type Device struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   Meta            `json:"metadata"`
	Spec       json.RawMessage `json:"spec,omitempty"`
	Status     *DeviceStatus   `json:"status,omitempty"`
}

// DeviceStatus types the summary fields; Raw keeps everything.
type DeviceStatus struct {
	Conditions          []Condition `json:"conditions"`
	Summary             StatusInfo  `json:"summary"`
	Updated             StatusInfo  `json:"updated"`
	ApplicationsSummary StatusInfo  `json:"applicationsSummary"`
	LastSeen            *time.Time  `json:"lastSeen,omitempty"`
	OS                  struct {
		Image       string `json:"image,omitempty"`
		ImageDigest string `json:"imageDigest,omitempty"`
	} `json:"os"`
	Lifecycle  StatusInfo      `json:"lifecycle"`
	SystemInfo json.RawMessage `json:"systemInfo,omitempty"`
	// Rest of the status, untouched (applications, resources, integrity...).
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the raw status next to the typed fields.
func (s *DeviceStatus) UnmarshalJSON(b []byte) error {
	type plain DeviceStatus
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*s = DeviceStatus(p)
	s.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// MarshalJSON emits the raw status when there is one.
func (s DeviceStatus) MarshalJSON() ([]byte, error) {
	if len(s.Raw) > 0 {
		return s.Raw, nil
	}
	type plain DeviceStatus
	return json.Marshal(plain(s))
}

// Event is a flightctl Event.
type Event struct {
	Metadata       Meta `json:"metadata"`
	InvolvedObject struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"involvedObject"`
	Reason  string          `json:"reason"`
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Actor   string          `json:"actor,omitempty"`
	Source  json.RawMessage `json:"source,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
}

type list[T any] struct {
	Items    []T `json:"items"`
	Metadata struct {
		Continue string `json:"continue,omitempty"`
	} `json:"metadata"`
}

// maxPages bounds the pages a list follows (1000 items each).
const maxPages = 20

func listAll[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	if q == nil {
		q = url.Values{}
	}
	if q.Get("limit") == "" {
		q.Set("limit", "1000")
	}
	out := []T{}
	for range maxPages {
		var l list[T]
		if err := c.Get(ctx, path+"?"+q.Encode(), &l); err != nil {
			return nil, err
		}
		out = append(out, l.Items...)
		if l.Metadata.Continue == "" {
			return out, nil
		}
		q.Set("continue", l.Metadata.Continue)
	}
	return out, nil
}

// ErrInvalidQuery is a filter value that would break the selector.
var ErrInvalidQuery = errors.New("invalid query")

// ValidName rejects names that are not a single path segment.
func ValidName(name string) error {
	if name == "" || len(name) > 253 || strings.ContainsAny(name, "/?#% \t\n") || name == "." || name == ".." {
		return fmt.Errorf("invalid name %q", name)
	}
	return nil
}

func one(kind, name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	return "/api/v1/" + kind + "/" + url.PathEscape(name), nil
}

// ListEnrollmentRequests returns the requests, newest first. state filters
// on Pending/Approved/Denied ("" = all).
func (c *Client) ListEnrollmentRequests(ctx context.Context, state string) ([]EnrollmentRequest, error) {
	items, err := listAll[EnrollmentRequest](ctx, c, "/api/v1/enrollmentrequests", nil)
	if err != nil {
		return nil, err
	}
	out := items[:0]
	for _, e := range items {
		if state == "" || strings.EqualFold(e.State(), state) {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return newer(out[i].Metadata, out[j].Metadata) })
	return out, nil
}

func newer(a, b Meta) bool {
	if a.CreationTimestamp == nil || b.CreationTimestamp == nil {
		return a.Name < b.Name
	}
	return a.CreationTimestamp.After(*b.CreationTimestamp)
}

// GetEnrollmentRequest returns one request.
func (c *Client) GetEnrollmentRequest(ctx context.Context, name string) (*EnrollmentRequest, error) {
	p, err := one("enrollmentrequests", name)
	if err != nil {
		return nil, err
	}
	var e EnrollmentRequest
	return &e, c.Get(ctx, p, &e)
}

// Approval is the body of PUT /enrollmentrequests/{name}/approval.
type Approval struct {
	Approved bool              `json:"approved"`
	Labels   map[string]string `json:"labels,omitempty"`
	// ReplaceLabels drops the labels the agent asked for.
	ReplaceLabels bool `json:"replaceLabels,omitempty"`
}

// ApproveEnrollmentRequest sends an approval. Flight Control 1.4.1 acts
// only on Approved: true; DenyEnrollmentRequest denies.
func (c *Client) ApproveEnrollmentRequest(ctx context.Context, name string, a Approval) (*ApprovalStatus, error) {
	p, err := one("enrollmentrequests", name)
	if err != nil {
		return nil, err
	}
	var st ApprovalStatus
	return &st, c.Do(ctx, http.MethodPut, p+"/approval", "", a, &st)
}

// DenyEnrollmentRequest sets the condition Denied=True (reason
// DeniedByBooty) on a request through PUT .../status, which needs the
// org-admin role. The agent stops enrolling on it. The request goes back
// as Flight Control sent it, with only the Denied condition set or
// replaced, so fields Booty does not model survive and every condition
// keeps the fields the API requires.
func (c *Client) DenyEnrollmentRequest(ctx context.Context, name, message string, now time.Time) (*EnrollmentRequest, error) {
	p, err := one("enrollmentrequests", name)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := c.Get(ctx, p, &raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var er map[string]any
	if err := dec.Decode(&er); err != nil {
		return nil, fmt.Errorf("enrollment request %s: %w", name, err)
	}
	if er == nil {
		return nil, fmt.Errorf("enrollment request %s: empty body", name)
	}
	st, _ := er["status"].(map[string]any)
	if st == nil {
		st = map[string]any{}
		er["status"] = st
	}
	conds := []any{}
	old, _ := st["conditions"].([]any)
	for _, cd := range old {
		if m, _ := cd.(map[string]any); m["type"] == "Denied" {
			continue
		}
		conds = append(conds, cd)
	}
	st["conditions"] = append(conds, map[string]any{
		"type": "Denied", "status": "True", "reason": "DeniedByBooty", "message": message,
		"lastTransitionTime": now.UTC().Format(time.RFC3339),
	})
	var out EnrollmentRequest
	return &out, c.Do(ctx, http.MethodPut, p+"/status", "", er, &out)
}

// DeviceQuery filters ListDevices.
type DeviceQuery struct {
	LabelSelector string
	FieldSelector string
}

// ListDevices returns devices sorted by name.
func (c *Client) ListDevices(ctx context.Context, dq DeviceQuery) ([]Device, error) {
	q := url.Values{}
	if dq.LabelSelector != "" {
		q.Set("labelSelector", dq.LabelSelector)
	}
	if dq.FieldSelector != "" {
		q.Set("fieldSelector", dq.FieldSelector)
	}
	items, err := listAll[Device](ctx, c, "/api/v1/devices", q)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Metadata.Name < items[j].Metadata.Name })
	return items, nil
}

// GetDevice returns one device.
func (c *Client) GetDevice(ctx context.Context, name string) (*Device, error) {
	p, err := one("devices", name)
	if err != nil {
		return nil, err
	}
	var d Device
	return &d, c.Get(ctx, p, &d)
}

// SetDeviceLabels replaces the device's labels (JSON Patch).
func (c *Client) SetDeviceLabels(ctx context.Context, name string, labels map[string]string) (*Device, error) {
	p, err := one("devices", name)
	if err != nil {
		return nil, err
	}
	if labels == nil {
		labels = map[string]string{}
	}
	patch := []map[string]any{{"op": "add", "path": "/metadata/labels", "value": labels}}
	var d Device
	return &d, c.Do(ctx, http.MethodPatch, p, "application/json-patch+json", patch, &d)
}

// EventQuery filters ListEvents.
type EventQuery struct {
	Kind   string // involvedObject.kind (Device, Fleet, EnrollmentRequest, ...)
	Name   string // involvedObject.name
	Reason string
	Since  time.Time
	Limit  int
}

// ListEvents returns events, newest first.
func (c *Client) ListEvents(ctx context.Context, eq EventQuery) ([]Event, error) {
	var sel []string
	for _, kv := range [][2]string{{"involvedObject.kind", eq.Kind}, {"involvedObject.name", eq.Name}, {"reason", eq.Reason}} {
		if kv[1] == "" {
			continue
		}
		if strings.ContainsAny(kv[1], ",=!<> ") {
			return nil, fmt.Errorf("%w: %s %q", ErrInvalidQuery, kv[0], kv[1])
		}
		sel = append(sel, kv[0]+"="+kv[1])
	}
	if !eq.Since.IsZero() {
		sel = append(sel, "metadata.creationTimestamp>="+eq.Since.UTC().Format(time.RFC3339))
	}
	q := url.Values{"order": {"desc"}}
	if len(sel) > 0 {
		q.Set("fieldSelector", strings.Join(sel, ","))
	}
	limit := eq.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q.Set("limit", fmt.Sprint(limit))
	var l list[Event]
	if err := c.Get(ctx, "/api/v1/events?"+q.Encode(), &l); err != nil {
		return nil, err
	}
	if l.Items == nil {
		l.Items = []Event{}
	}
	return l.Items, nil
}

// IsNotFound reports a 404 from flightctl.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}
