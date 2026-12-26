package shadow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Allow is e2e/lab/shadow-allow.yaml: the intended differences between
// v1.1.0 and #104 that TestShadow accepts. Every entry carries a reason.
type Allow struct {
	DataDir []AllowDataDir `yaml:"dataDir"`
	Logs    []AllowLog     `yaml:"logs"`
	Renders []AllowRender  `yaml:"renders"`
}

// AllowDataDir allows one kind of data-dir change that only #104 makes.
type AllowDataDir struct {
	Path   string     `yaml:"path"` // path.Match pattern, relative and slash-separated
	Kind   ChangeKind `yaml:"kind"`
	Reason string     `yaml:"reason"`
}

// AllowLog allows a WARN or ERROR record that only #104 logs.
type AllowLog struct {
	Msg    string `yaml:"msg"` // regular expression on the record's msg
	Reason string `yaml:"reason"`

	re *regexp.Regexp
}

// AllowRender lists the JSON fields that may differ in the answer to Path.
type AllowRender struct {
	Path       string   `yaml:"path"`       // request path without the query string
	IgnoreJSON []string `yaml:"ignoreJSON"` // dot paths; "*" matches any key or index
	Reason     string   `yaml:"reason"`
}

// LoadAllow reads the allow-list strictly: unknown keys, empty reasons,
// bad patterns and entries for auth/ are errors.
func LoadAllow(file string) (*Allow, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var a Allow
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&a); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := a.compile(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &a, nil
}

func (a *Allow) compile() error {
	var errs []error
	for _, e := range a.DataDir {
		_, err := path.Match(e.Path, "")
		switch {
		case strings.TrimSpace(e.Reason) == "":
			errs = append(errs, fmt.Errorf("dataDir %s: empty reason", e.Path))
		case err != nil || e.Path == "" || strings.HasPrefix(e.Path, "/"):
			errs = append(errs, fmt.Errorf("dataDir %q: want a relative path.Match pattern", e.Path))
		case e.Path == "auth" || strings.HasPrefix(e.Path, "auth/"):
			errs = append(errs, fmt.Errorf("dataDir %s: auth/ is shadow/no-auth-platform-off's to judge (S1)", e.Path))
		case !slices.Contains([]ChangeKind{Added, Removed, Changed}, e.Kind):
			errs = append(errs, fmt.Errorf("dataDir %s: kind %q is not added, removed or changed", e.Path, e.Kind))
		}
	}
	for i := range a.Logs {
		e := &a.Logs[i]
		re, err := regexp.Compile(e.Msg)
		switch {
		case strings.TrimSpace(e.Reason) == "":
			errs = append(errs, fmt.Errorf("logs %q: empty reason", e.Msg))
		case err != nil:
			errs = append(errs, fmt.Errorf("logs %q: %w", e.Msg, err))
		}
		e.re = re
	}
	seen := map[string]bool{}
	for _, e := range a.Renders {
		switch {
		case strings.TrimSpace(e.Reason) == "":
			errs = append(errs, fmt.Errorf("renders %s: empty reason", e.Path))
		case !strings.HasPrefix(e.Path, "/") || strings.Contains(e.Path, "?"):
			errs = append(errs, fmt.Errorf("renders %q: want a request path without a query", e.Path))
		case len(e.IgnoreJSON) == 0:
			errs = append(errs, fmt.Errorf("renders %s: ignoreJSON is empty", e.Path))
		case seen[e.Path]:
			errs = append(errs, fmt.Errorf("renders %s: listed twice", e.Path))
		}
		seen[e.Path] = true
		for _, f := range e.IgnoreJSON {
			if slices.Contains(strings.Split(f, "."), "") {
				errs = append(errs, fmt.Errorf("renders %s: field %q has an empty segment", e.Path, f))
			}
		}
	}
	return errors.Join(errs...)
}

func (a *Allow) logAllowed(msg string) bool {
	for _, e := range a.Logs {
		if e.re != nil && e.re.MatchString(msg) {
			return true
		}
	}
	return false
}

// DataDirViolations returns the changes no dataDir entry allows.
func (a *Allow) DataDirViolations(changes []Change) []Change {
	var out []Change
	for _, c := range changes {
		allowed := slices.ContainsFunc(a.DataDir, func(e AllowDataDir) bool {
			ok, _ := path.Match(e.Path, c.Path)
			return ok && e.Kind == c.Kind
		})
		if !allowed {
			out = append(out, c)
		}
	}
	return out
}

// ignoredFields returns the JSON fields allowed to differ for req.
func (a *Allow) ignoredFields(req string) []string {
	p, _, _ := strings.Cut(req, "?")
	for _, e := range a.Renders {
		if e.Path == p {
			return e.IgnoreJSON
		}
	}
	return nil
}
