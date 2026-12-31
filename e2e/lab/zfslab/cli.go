package zfslab

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Finding is one guardrail line of a bootyctl preview.
type Finding struct {
	Severity string
	Code     string
	Message  string
}

// Preview is the text bootyctl prints for a change preview (printPreview,
// cmd/bootyctl/zfs.go:166-193), as `zfs preview`, `zfs apply --dry-run`
// and `zfs job create` show it.
type Preview struct {
	// Header is the first line, "<Kind> <name>[ on <node>]".
	Header string
	// Commands are the lines under "Commands:", without the indent.
	Commands    []string
	Findings    []Finding
	Blocked     bool
	ConfirmName string
}

// Blocks returns the findings with severity Block.
func (p Preview) Blocks() []Finding {
	var out []Finding
	for _, f := range p.Findings {
		if f.Severity == "Block" {
			out = append(out, f)
		}
	}
	return out
}

var findingRe = regexp.MustCompile(`^  \[(\w+)\] ([^:]+): (.*)$`)

// ParsePreview parses printPreview output. Lines outside the Commands and
// Guardrails blocks (the GitOps block, "created ZFSJob ...") are ignored.
func ParsePreview(out string) (Preview, error) {
	var p Preview
	section := ""
	for _, line := range strings.Split(out, "\n") {
		switch {
		case p.Header == "":
			if line != "" {
				p.Header = line
			}
		case line == "":
			section = ""
		case line == "Commands:":
			section = "commands"
		case line == "Guardrails:":
			section = "guardrails"
		case line == "BLOCKED by guardrails.":
			p.Blocked = true
		case strings.HasPrefix(line, "Confirm with: --confirm "):
			name, err := strconv.Unquote(strings.TrimPrefix(line, "Confirm with: --confirm "))
			if err != nil {
				return Preview{}, fmt.Errorf("confirm line %q: %w", line, err)
			}
			p.ConfirmName = name
		case section == "commands" && strings.HasPrefix(line, "  "):
			p.Commands = append(p.Commands, strings.TrimPrefix(line, "  "))
		case section == "guardrails":
			m := findingRe.FindStringSubmatch(line)
			if m == nil {
				return Preview{}, fmt.Errorf("guardrail line %q", line)
			}
			p.Findings = append(p.Findings, Finding{Severity: m[1], Code: m[2], Message: m[3]})
		}
	}
	if p.Header == "" {
		return Preview{}, errors.New("empty preview")
	}
	if p.Commands == nil {
		return Preview{}, errors.New("preview has no Commands block")
	}
	return p, nil
}

var (
	appliedRe    = regexp.MustCompile(`(?m)^applied (ZFS\w+) (\S+)$`)
	jobCreatedRe = regexp.MustCompile(`(?m)^created ZFSJob ([a-z0-9.-]+)/([a-z0-9.-]+)( \(dry run\))?$`)
)

// ParseApplied parses the "applied <Kind> <name>" line of `bootyctl zfs
// apply` (cmd/bootyctl/zfs.go:271).
func ParseApplied(out string) (kind, name string, err error) {
	m := appliedRe.FindStringSubmatch(out)
	if m == nil {
		return "", "", fmt.Errorf("no \"applied <Kind> <name>\" line in %q", out)
	}
	return m[1], m[2], nil
}

// ParseJobCreated parses the last "created ZFSJob <ns>/<name>[ (dry run)]"
// line of `bootyctl zfs job create` (cmd/bootyctl/zfs.go:315).
func ParseJobCreated(out string) (namespace, name string, dryRun bool, err error) {
	all := jobCreatedRe.FindAllStringSubmatch(out, -1)
	if len(all) == 0 {
		return "", "", false, fmt.Errorf("no \"created ZFSJob <ns>/<name>\" line in %q", out)
	}
	m := all[len(all)-1]
	return m[1], m[2], m[3] != "", nil
}

// Prop is one row of `zfs get -H -o property,value,source`.
type Prop struct {
	Value  string
	Source string
}

// ParseZFSGet parses `zfs get -H -o property,value,source ...` output for
// a single dataset, keyed by property name.
func ParseZFSGet(out string) (map[string]Prop, error) {
	props := map[string]Prop{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			return nil, fmt.Errorf("zfs get: want 3 tab-separated fields, got %q", line)
		}
		props[f[0]] = Prop{Value: f[1], Source: f[2]}
	}
	if len(props) == 0 {
		return nil, errors.New("zfs get: no properties")
	}
	return props, nil
}
