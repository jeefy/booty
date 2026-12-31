package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Vdev is one node of a pool's vdev tree from `zpool status -jp`.
type Vdev struct {
	Name string `json:"name"`
	// Type is root, mirror, raidz, draid, disk, file, ...
	Type string `json:"vdev_type"`
	// Class is normal, log, special, dedup, l2cache or spare.
	Class      string `json:"class"`
	State      string `json:"state"`
	Path       string `json:"path"`
	GUID       Num    `json:"guid"`
	AllocBytes Num    `json:"alloc_space"`
	TotalBytes Num    `json:"total_space"`
	ReadErrors Num    `json:"read_errors"`
	WriteErrs  Num    `json:"write_errors"`
	CksumErrs  Num    `json:"checksum_errors"`
	SlowIOs    Num    `json:"slow_ios"`
	// Children, sorted by name.
	Children []Vdev                     `json:"-"`
	RawKids  map[string]json.RawMessage `json:"vdevs"`
}

// Leaves returns the leaf devices under v (v itself if it is a leaf).
func (v Vdev) Leaves() []Vdev {
	if len(v.Children) == 0 {
		return []Vdev{v}
	}
	var out []Vdev
	for _, c := range v.Children {
		out = append(out, c.Leaves()...)
	}
	return out
}

// Scan is a pool's scrub/resilver state (`scan_stats`).
type Scan struct {
	// Function is SCRUB, RESILVER or ERRORSCRUB.
	Function string `json:"function"`
	// State is NONE, SCANNING, FINISHED or CANCELED.
	State         string `json:"state"`
	StartTime     Num    `json:"start_time"`
	EndTime       Num    `json:"end_time"`
	ToExamine     Num    `json:"to_examine"`
	Examined      Num    `json:"examined"`
	Issued        Num    `json:"issued"`
	Processed     Num    `json:"processed"`
	Errors        Num    `json:"errors"`
	PassStart     Num    `json:"pass_start"`
	ScrubPause    Num    `json:"scrub_pause"`
	ScrubPausedS  Num    `json:"scrub_spent_paused"`
	IssuedPerPass Num    `json:"issued_bytes_per_scan"`
}

// Active reports whether a scan is running.
func (s *Scan) Active() bool { return s != nil && s.State == "SCANNING" }

// Pct is issued/to_examine as a percentage, as `zpool status` reports it.
func (s *Scan) Pct() float64 {
	if s == nil || s.ToExamine.V <= 0 {
		return 0
	}
	if s.State == "FINISHED" {
		return 100
	}
	p := float64(s.Issued.V) / float64(s.ToExamine.V) * 100
	if p > 100 {
		p = 100
	}
	return p
}

// ETA estimates the remaining time from the issue rate of the current pass.
// ok is false when the scan is not active or no rate is known yet.
func (s *Scan) ETA(now time.Time) (time.Duration, bool) {
	if !s.Active() || s.ScrubPause.V != 0 {
		return 0, false
	}
	elapsed := now.Unix() - s.PassStart.V - s.ScrubPausedS.V
	issued := s.IssuedPerPass.V
	if issued <= 0 {
		issued = s.Issued.V
	}
	if elapsed <= 0 || issued <= 0 {
		return 0, false
	}
	rate := float64(issued) / float64(elapsed)
	left := float64(s.ToExamine.V - s.Issued.V)
	if left < 0 {
		left = 0
	}
	return time.Duration(left/rate) * time.Second, true
}

// PoolStatus is one pool from `zpool status -jp`.
type PoolStatus struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	GUID       Num    `json:"pool_guid"`
	ErrorCount Num    `json:"error_count"`
	Status     string `json:"status"`
	Action     string `json:"action"`
	Scan       *Scan  `json:"scan_stats"`
	// Root is the pool's root vdev (data vdevs as children).
	Root Vdev `json:"-"`
	// Logs, Special, Dedup, L2Cache and Spares are the auxiliary classes.
	Logs    []Vdev `json:"-"`
	Special []Vdev `json:"-"`
	Dedup   []Vdev `json:"-"`
	L2Cache []Vdev `json:"-"`
	Spares  []Vdev `json:"-"`

	RawVdevs   map[string]json.RawMessage `json:"vdevs"`
	RawLogs    map[string]json.RawMessage `json:"logs"`
	RawSpecial map[string]json.RawMessage `json:"special"`
	RawDedup   map[string]json.RawMessage `json:"dedup"`
	RawL2Cache map[string]json.RawMessage `json:"l2cache"`
	RawSpares  map[string]json.RawMessage `json:"spares"`
}

// ParseZpoolStatus parses `zpool status -jp` output. Pools are sorted by name.
func ParseZpoolStatus(b []byte) ([]PoolStatus, error) {
	var doc struct {
		OutputVersion OutputVersion          `json:"output_version"`
		Pools         map[string]*PoolStatus `json:"pools"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("zpool status: %w", err)
	}
	if err := checkVersion(doc.OutputVersion, "zpool status"); err != nil {
		return nil, err
	}
	out := make([]PoolStatus, 0, len(doc.Pools))
	for name, p := range doc.Pools {
		if p.Name == "" {
			p.Name = name
		}
		roots, err := vdevMap(p.RawVdevs)
		if err != nil {
			return nil, fmt.Errorf("pool %s: %w", name, err)
		}
		if len(roots) != 1 {
			return nil, fmt.Errorf("pool %s: want 1 root vdev, got %d", name, len(roots))
		}
		p.Root = roots[0]
		for _, aux := range []struct {
			raw map[string]json.RawMessage
			dst *[]Vdev
		}{{p.RawLogs, &p.Logs}, {p.RawSpecial, &p.Special}, {p.RawDedup, &p.Dedup}, {p.RawL2Cache, &p.L2Cache}, {p.RawSpares, &p.Spares}} {
			if *aux.dst, err = vdevMap(aux.raw); err != nil {
				return nil, fmt.Errorf("pool %s: %w", name, err)
			}
		}
		p.RawVdevs, p.RawLogs, p.RawSpecial, p.RawDedup, p.RawL2Cache, p.RawSpares = nil, nil, nil, nil, nil, nil
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func vdevMap(raw map[string]json.RawMessage) ([]Vdev, error) {
	out := make([]Vdev, 0, len(raw))
	for name, r := range raw {
		var v Vdev
		if err := json.Unmarshal(r, &v); err != nil {
			return nil, fmt.Errorf("vdev %s: %w", name, err)
		}
		if v.Name == "" {
			v.Name = name
		}
		kids, err := vdevMap(v.RawKids)
		if err != nil {
			return nil, err
		}
		if len(kids) > 0 {
			v.Children = kids
		}
		v.RawKids = nil
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// PoolList is one pool from `zpool list -jp`.
type PoolList struct {
	Name       string     `json:"name"`
	State      string     `json:"state"`
	GUID       Num        `json:"pool_guid"`
	Properties Properties `json:"properties"`
}

// Health is the health property (ONLINE, DEGRADED, ...).
func (p PoolList) Health() string { return p.Properties.String("health") }

// ParseZpoolList parses `zpool list -jp [-o ...]` output. Empty input (no
// pools: zpool list prints nothing) yields no pools.
func ParseZpoolList(b []byte) ([]PoolList, error) {
	if len(trimSpace(b)) == 0 {
		return nil, nil
	}
	var doc struct {
		OutputVersion OutputVersion       `json:"output_version"`
		Pools         map[string]PoolList `json:"pools"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("zpool list: %w", err)
	}
	if err := checkVersion(doc.OutputVersion, "zpool list"); err != nil {
		return nil, err
	}
	out := make([]PoolList, 0, len(doc.Pools))
	for name, p := range doc.Pools {
		if p.Name == "" {
			p.Name = name
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ZpoolStatus runs and parses `zpool status -jp`.
func ZpoolStatus(ctx context.Context, r Runner, pools ...string) ([]PoolStatus, error) {
	b, err := r.Run(ctx, "zpool", append([]string{"status", "-jp"}, pools...)...)
	if err != nil {
		return nil, err
	}
	return ParseZpoolStatus(b)
}

// ZpoolList runs and parses `zpool list -jp`.
func ZpoolList(ctx context.Context, r Runner, pools ...string) ([]PoolList, error) {
	b, err := r.Run(ctx, "zpool", append([]string{"list", "-jp"}, pools...)...)
	if err != nil {
		return nil, err
	}
	return ParseZpoolList(b)
}

// ParseZpoolImport returns the pool names of a `zpool import` listing, its
// "pool: <name>" lines, in listing order. zpool import has no JSON output.
func ParseZpoolImport(b []byte) []string {
	var names []string
	for _, line := range strings.Split(string(b), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "pool: "); ok {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// ZpoolImportable runs `zpool import -d dir`, which only lists the pools
// found on the devices in dir that are not imported, and returns their
// names. "no pools available to import" is an empty list, not an error;
// a listing is used even when zpool also exits non-zero.
func ZpoolImportable(ctx context.Context, r Runner, dir string) ([]string, error) {
	b, err := r.Run(ctx, "zpool", "import", "-d", dir)
	var ee *ExitError
	if errors.As(err, &ee) {
		switch {
		case len(ee.Stdout) > 0:
			b, err = ee.Stdout, nil
		case strings.Contains(ee.Stderr, "no pools available"):
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return ParseZpoolImport(b), nil
}
