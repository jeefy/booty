package report

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// XFail is one expected failure from e2e/lab/xfail.yaml. Defect is the
// defect ID from spec Appendix A (B5, A1, …).
type XFail struct {
	ID     string `yaml:"id"`
	Defect string `yaml:"defect"`
	Reason string `yaml:"reason"`
	Issue  string `yaml:"issue,omitempty"`
}

// LoadXFail reads a YAML list of XFail entries keyed by ID. A file with no
// entries (only comments, or `[]`) yields an empty map. Unknown keys, a
// duplicate ID, or an empty id, defect or reason are errors.
func LoadXFail(path string) (map[string]XFail, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []XFail
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&list); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make(map[string]XFail, len(list))
	var errs []error
	for i, x := range list {
		switch {
		case strings.TrimSpace(x.ID) == "":
			errs = append(errs, fmt.Errorf("%s: entry %d: empty id", path, i+1))
			continue
		case strings.TrimSpace(x.Defect) == "":
			errs = append(errs, fmt.Errorf("%s: %s: empty defect", path, x.ID))
		case strings.TrimSpace(x.Reason) == "":
			errs = append(errs, fmt.Errorf("%s: %s: empty reason", path, x.ID))
		}
		if _, dup := out[x.ID]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate id %s", path, x.ID))
		}
		out[x.ID] = x
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// Classify turns an item's outcome into a Status. A failed item is
// ExpectedFail when it has an xfail entry and Fail otherwise; a skipped item
// is Skip; a passing item with an xfail entry is UnexpectedPass.
func Classify(failed, skipped bool, xf *XFail) Status {
	switch {
	case failed && xf != nil:
		return ExpectedFail
	case failed:
		return Fail
	case skipped:
		return Skip
	case xf != nil:
		return UnexpectedPass
	default:
		return Pass
	}
}
