package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

// Dataset is one entry from `zfs list -jp`.
type Dataset struct {
	Name string `json:"name"`
	// Type is FILESYSTEM, VOLUME, SNAPSHOT or BOOKMARK.
	Type       string     `json:"type"`
	Pool       string     `json:"pool"`
	CreateTXG  Num        `json:"createtxg"`
	Properties Properties `json:"properties"`
}

// ParseZfsList parses `zfs list -jp [-t ...] [-o ...]` output. Datasets are
// sorted by name. Empty input yields no datasets.
func ParseZfsList(b []byte) ([]Dataset, error) {
	if len(trimSpace(b)) == 0 {
		return nil, nil
	}
	var doc struct {
		OutputVersion OutputVersion      `json:"output_version"`
		Datasets      map[string]Dataset `json:"datasets"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("zfs list: %w", err)
	}
	if err := checkVersion(doc.OutputVersion, "zfs list"); err != nil {
		return nil, err
	}
	out := make([]Dataset, 0, len(doc.Datasets))
	for name, d := range doc.Datasets {
		if d.Name == "" {
			d.Name = name
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ZfsList runs and parses `zfs list -jp` with extra args (e.g. "-t", "all").
func ZfsList(ctx context.Context, r Runner, args ...string) ([]Dataset, error) {
	b, err := r.Run(ctx, "zfs", append([]string{"list", "-jp"}, args...)...)
	if err != nil {
		return nil, err
	}
	return ParseZfsList(b)
}

func trimSpace(b []byte) []byte { return bytes.TrimSpace(b) }
