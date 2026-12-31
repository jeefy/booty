package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
)

// Device annotations set by the flightctl controllers (api/core/v1beta1).
const (
	AnnotationRenderedTemplateVersion = "fleet-controller/renderedTemplateVersion"
	AnnotationRenderedVersion         = "device-controller/renderedVersion"
	AnnotationConflictPaused          = "device-controller/conflictPaused"
)

// Decommission targets (DeviceDecommissionTargetType in flightctl v1beta1).
const (
	DecommissionUnenroll     = "Unenroll"
	DecommissionFactoryReset = "FactoryReset"
)

// ValidDecommissionTarget reports whether t is a flightctl decommission target.
func ValidDecommissionTarget(t string) bool {
	return t == DecommissionUnenroll || t == DecommissionFactoryReset
}

// ResumeDevice resumes one conflict-paused device
// (POST /api/v1/deviceactions/resume with a metadata.name field selector)
// and returns how many devices flightctl resumed (0 or 1).
func (c *Client) ResumeDevice(ctx context.Context, name string) (int, error) {
	if err := ValidName(name); err != nil {
		return 0, err
	}
	if strings.ContainsAny(name, ",=!<>") {
		return 0, fmt.Errorf("%w: device name %q", ErrInvalidQuery, name)
	}
	var out struct {
		ResumedDevices int `json:"resumedDevices"`
	}
	body := map[string]string{"fieldSelector": "metadata.name=" + name}
	if err := c.Do(ctx, http.MethodPost, "/api/v1/deviceactions/resume", "", body, &out); err != nil {
		return 0, err
	}
	return out.ResumedDevices, nil
}

// DecommissionDevice schedules the device's decommissioning
// (PUT /api/v1/devices/{name}/decommission). Target is Unenroll or
// FactoryReset; flightctl then deletes the device once the agent
// acknowledges.
func (c *Client) DecommissionDevice(ctx context.Context, name, target string) (*Device, error) {
	if !ValidDecommissionTarget(target) {
		return nil, fmt.Errorf("decommission target must be %s or %s", DecommissionUnenroll, DecommissionFactoryReset)
	}
	p, err := one("devices", name)
	if err != nil {
		return nil, err
	}
	var d Device
	return &d, c.Do(ctx, http.MethodPut, p+"/decommission", "", map[string]string{"target": target}, &d)
}

// RenderedDevice returns the device with the spec the agent receives
// (GET /api/v1/devices/{name}/rendered): fleet parameters filled in,
// config and secrets inlined.
func (c *Client) RenderedDevice(ctx context.Context, name string) (*Device, error) {
	p, err := one("devices", name)
	if err != nil {
		return nil, err
	}
	var d Device
	return &d, c.Get(ctx, p+"/rendered", &d)
}

// SpecChange is one difference between two specs.
type SpecChange struct {
	// Path is a JSON-pointer-like path (/os/image, /config/0/name).
	Path string `json:"path"`
	// Op is added (only in the rendered spec), removed (only in the
	// template) or changed.
	Op       string `json:"op"`
	Template any    `json:"template,omitempty"`
	Rendered any    `json:"rendered,omitempty"`
	// Parameterized marks a template value with {{ }} placeholders, so a
	// difference is expected.
	Parameterized bool `json:"parameterized,omitempty"`
}

// normalize round-trips v through JSON so typed values compare with
// decoded maps.
func normalize(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return v
	}
	return out
}

func hasPlaceholder(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(t, "{{")
	case map[string]any:
		for _, x := range t {
			if hasPlaceholder(x) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if hasPlaceholder(x) {
				return true
			}
		}
	}
	return false
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// DiffSpecs compares a fleet template spec with a device's rendered spec.
// Keys flightctl adds while rendering but that are not drift
// (consoles, decommission, updatePolicy defaults) are compared like any
// other; callers decide how to present them.
func DiffSpecs(template, rendered any) []SpecChange {
	out := []SpecChange{}
	diffAt("", normalize(template), normalize(rendered), &out)
	return out
}

func diffAt(path string, a, b any, out *[]SpecChange) {
	switch {
	case a == nil && b == nil:
		return
	case a == nil:
		*out = append(*out, SpecChange{Path: orRoot(path), Op: "added", Rendered: b})
		return
	case b == nil:
		*out = append(*out, SpecChange{Path: orRoot(path), Op: "removed", Template: a, Parameterized: hasPlaceholder(a)})
		return
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		ks := make([]string, 0, len(keys))
		for k := range keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			diffAt(path+"/"+escapePointer(k), am[k], bm[k], out)
		}
		return
	}
	al, aok := a.([]any)
	bl, bok := b.([]any)
	if aok && bok {
		n := max(len(al), len(bl))
		for i := range n {
			var x, y any
			if i < len(al) {
				x = al[i]
			}
			if i < len(bl) {
				y = bl[i]
			}
			diffAt(fmt.Sprintf("%s/%d", path, i), x, y, out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, SpecChange{Path: orRoot(path), Op: "changed", Template: a, Rendered: b, Parameterized: hasPlaceholder(a)})
	}
}

func orRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// ConsoleMetadata is flightctl's DeviceConsoleSessionMetadata, sent as
// the "metadata" query parameter of the console WebSocket.
type ConsoleMetadata struct {
	Term              string          `json:"term,omitempty"`
	InitialDimensions *TerminalSize   `json:"initialDimensions,omitempty"`
	Command           *ConsoleCommand `json:"command,omitempty"`
	TTY               bool            `json:"tty,omitempty"`
}

// ConsoleCommand is the command a console session without a terminal runs.
type ConsoleCommand struct {
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// TerminalSize is a terminal's size in cells (flightctl encodes it with
// Go field names, as Kubernetes does).
type TerminalSize struct {
	Width  uint16 `json:"Width"`
	Height uint16 `json:"Height"`
}

// ConsoleProtocol is the only stream protocol Booty offers: Kubernetes'
// remotecommand v5 over WebSocket. Every binary message starts with a
// channel byte: 0 stdin, 1 stdout, 2 stderr, 3 error (a Status JSON when
// the remote command ends), 4 resize ({"Width":w,"Height":h}), 255 close
// (followed by the channel being closed).
const ConsoleProtocol = "v5.channel.k8s.io"

// Console channel bytes.
const (
	ConsoleStdin  byte = 0
	ConsoleStdout byte = 1
	ConsoleStderr byte = 2
	ConsoleError  byte = 3
	ConsoleResize byte = 4
	ConsoleClose  byte = 255
)

// ConsoleURL is the device console WebSocket URL with the session metadata.
func (c *Client) ConsoleURL(name string, meta ConsoleMetadata) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimRight(c.cfg.APIURL, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	m, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	u.Path += "/ws/v1/devices/" + url.PathEscape(name) + "/console"
	u.RawQuery = url.Values{"metadata": {string(m)}}.Encode()
	return u.String(), nil
}
