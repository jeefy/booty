package shadow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/jeefy/booty/pkg/hardware"
)

// Response is one HTTP answer as the render comparison sees it.
type Response struct {
	Status      int
	ContentType string
	Body        []byte
}

// MACs returns the MACs hardware.json is keyed by (a JSON object of MAC to
// host, pkg/hardware/mac.go reload), normalized with hardware.NormalizeMAC,
// deduplicated and sorted. Keys NormalizeMAC rejects are skipped; both
// binaries log a warning about them.
func MACs(hardwareJSON []byte) ([]string, error) {
	var hosts map[string]json.RawMessage
	if err := json.Unmarshal(hardwareJSON, &hosts); err != nil {
		return nil, fmt.Errorf("hardware.json: %w", err)
	}
	var out []string
	for k := range hosts {
		if mac, err := hardware.NormalizeMAC(k); err == nil && !slices.Contains(out, mac) {
			out = append(out, mac)
		}
	}
	slices.Sort(out)
	return out, nil
}

// RenderRequests are the requests check 2 compares (spec §6.3): per MAC
// /booty.ipxe, /ignition.json (the boot path, not the preview) and
// /update-check, then /version.txt, /version.json and /info. GETs of
// /ignition.json may change hardware.json, so both runs get the same
// sequence.
func RenderRequests(macs []string) []string {
	var out []string
	for _, m := range macs {
		q := "?mac=" + m
		out = append(out, "/booty.ipxe"+q, "/ignition.json"+q, "/update-check"+q)
	}
	return append(out, "/version.txt", "/version.json", "/info")
}

// CompareRender describes how pr's answer to req differs from base's, or
// returns "" when they match. JSON bodies are compared as values after
// dropping the fields the renders entry for req's path ignores; other
// bodies byte for byte.
func (a *Allow) CompareRender(req string, base, pr Response) string {
	switch {
	case base.Status != pr.Status:
		return fmt.Sprintf("%s: status %d, v1.1.0 %d", req, pr.Status, base.Status)
	case base.ContentType != pr.ContentType:
		return fmt.Sprintf("%s: content-type %q, v1.1.0 %q", req, pr.ContentType, base.ContentType)
	}
	var bv, pv any
	if strings.HasPrefix(base.ContentType, "application/json") &&
		json.Unmarshal(base.Body, &bv) == nil && json.Unmarshal(pr.Body, &pv) == nil {
		for _, f := range a.ignoredFields(req) {
			segs := strings.Split(f, ".")
			dropField(bv, segs)
			dropField(pv, segs)
		}
		if d, differ := firstDiff(bv, pv, ""); differ {
			return fmt.Sprintf("%s: JSON differs at %s", req, d)
		}
		return ""
	}
	if !bytes.Equal(base.Body, pr.Body) {
		return fmt.Sprintf("%s: body differs (%d bytes, v1.1.0 %d)", req, len(pr.Body), len(base.Body))
	}
	return ""
}

// dropField removes the field at segs from v; "*" matches every key of an
// object and every index of an array. An array element is set to null.
func dropField(v any, segs []string) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if segs[0] != "*" && segs[0] != k {
				continue
			}
			if len(segs) == 1 {
				delete(t, k)
			} else {
				dropField(child, segs[1:])
			}
		}
	case []any:
		for i := range t {
			if segs[0] != "*" && segs[0] != strconv.Itoa(i) {
				continue
			}
			if len(segs) == 1 {
				t[i] = nil
			} else {
				dropField(t[i], segs[1:])
			}
		}
	}
}

// firstDiff returns the dot path of the first difference between a and b.
func firstDiff(a, b any, at string) (string, bool) {
	join := func(k string) string {
		if at == "" {
			return k
		}
		return at + "." + k
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return orRoot(at), true
		}
		keys := slices.Collect(maps.Keys(av))
		for k := range bv {
			if _, ok := av[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			x, okA := av[k]
			y, okB := bv[k]
			if !okA || !okB {
				return join(k), true
			}
			if d, differ := firstDiff(x, y, join(k)); differ {
				return d, true
			}
		}
		return "", false
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return orRoot(at), true
		}
		for i := range av {
			if d, differ := firstDiff(av[i], bv[i], join(strconv.Itoa(i))); differ {
				return d, true
			}
		}
		return "", false
	}
	if reflect.DeepEqual(a, b) {
		return "", false
	}
	return orRoot(at), true
}

func orRoot(at string) string {
	if at == "" {
		return "."
	}
	return at
}
