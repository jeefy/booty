package exec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// Num is an integer that `-p` output encodes as a JSON string ("123");
// "-" and "" decode as 0 with Valid false.
type Num struct {
	V     int64
	Valid bool
}

// UnmarshalJSON accepts a JSON number or a quoted integer.
func (n *Num) UnmarshalJSON(b []byte) error {
	b = bytes.Trim(b, `"`)
	s := string(b)
	if s == "" || s == "-" || s == "null" {
		*n = Num{}
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		u, uerr := strconv.ParseUint(s, 10, 64)
		if uerr != nil {
			return fmt.Errorf("not an integer: %q", s)
		}
		v = int64(u) // GUIDs exceed int64; keep the bits
	}
	*n = Num{V: v, Valid: true}
	return nil
}

// PropertySource is where a ZFS property value comes from.
type PropertySource struct {
	// Type is NONE, DEFAULT, LOCAL, INHERITED, TEMPORARY, RECEIVED.
	Type string `json:"type"`
	// Data is the dataset a value is inherited from, or "-".
	Data string `json:"data"`
}

// Property is one `-jp` property.
type Property struct {
	Value  string         `json:"value"`
	Source PropertySource `json:"source"`
}

// Properties are keyed by property name.
type Properties map[string]Property

// Int returns a numeric property; ok is false when missing or "-".
func (p Properties) Int(name string) (int64, bool) {
	prop, ok := p[name]
	if !ok {
		return 0, false
	}
	var n Num
	if err := json.Unmarshal([]byte(strconv.Quote(prop.Value)), &n); err != nil || !n.Valid {
		return 0, false
	}
	return n.V, true
}

// String returns a property value, or "" when missing.
func (p Properties) String(name string) string { return p[name].Value }

// OutputVersion is the header every OpenZFS JSON document carries.
type OutputVersion struct {
	Command  string `json:"command"`
	VerMajor int    `json:"vers_major"`
	VerMinor int    `json:"vers_minor"`
}

// checkVersion rejects JSON from an unknown major format version.
func checkVersion(v OutputVersion, cmd string) error {
	if v.Command != cmd {
		return fmt.Errorf("unexpected output_version.command %q, want %q", v.Command, cmd)
	}
	if v.VerMajor != 0 {
		return fmt.Errorf("%s: unsupported JSON format version %d.%d", cmd, v.VerMajor, v.VerMinor)
	}
	return nil
}
