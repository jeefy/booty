package service

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// StreamEvent is one server-sent event: Event is "object" (an
// ObjectDelta), "event" (an Event), "ready" (first full pass sent) or
// "error" (a message; the stream goes on).
type StreamEvent struct {
	Event string
	Data  any
}

// ObjectDelta is a change of one ZFS object since the previous pass.
type ObjectDelta struct {
	// Type is ADDED, MODIFIED or DELETED.
	Type      string `json:"type"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Object    Object `json:"object,omitempty"`
}

// initialEvents is how many existing Events the first pass replays.
const initialEvents = 50

// Watch polls the ZFS objects and Events every interval and emits what
// changed (status deltas: progress, health, capacity, phases) until ctx
// ends or emit fails. The first pass emits every object as ADDED.
func (s *Service) Watch(ctx context.Context, interval time.Duration, emit func(StreamEvent) error) error {
	seen := map[string]string{}
	seenEv := map[string]string{}
	first := true
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.watchPass(ctx, seen, seenEv, first, emit); err != nil {
			return err
		}
		if first {
			if err := emit(StreamEvent{Event: "ready", Data: map[string]any{"time": time.Now().UTC().Format(time.RFC3339)}}); err != nil {
				return err
			}
			first = false
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (s *Service) watchPass(ctx context.Context, seen, seenEv map[string]string, first bool, emit func(StreamEvent) error) error {
	for _, k := range Kinds {
		items, err := s.Kube.List(ctx, k, "")
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if err := emit(StreamEvent{Event: "error", Data: map[string]string{"kind": k.Kind, "error": err.Error()}}); err != nil {
				return err
			}
			continue
		}
		cur := map[string]bool{}
		for _, o := range items {
			stripManaged(o)
			md := meta(o)
			key := k.Kind + "/" + nsName(o)
			cur[key] = true
			rv := str(md, "resourceVersion")
			old, ok := seen[key]
			if ok && old == rv {
				continue
			}
			seen[key] = rv
			typ := "MODIFIED"
			if !ok {
				typ = "ADDED"
			}
			if err := emit(StreamEvent{Event: "object", Data: ObjectDelta{Type: typ, Kind: k.Kind,
				Namespace: str(md, "namespace"), Name: str(md, "name"), Object: o}}); err != nil {
				return err
			}
		}
		for key := range seen {
			if !strings.HasPrefix(key, k.Kind+"/") || cur[key] {
				continue
			}
			delete(seen, key)
			ns, name, _ := strings.Cut(strings.TrimPrefix(key, k.Kind+"/"), "/")
			if err := emit(StreamEvent{Event: "object", Data: ObjectDelta{Type: "DELETED", Kind: k.Kind, Namespace: ns, Name: name}}); err != nil {
				return err
			}
		}
	}
	evs, err := s.Events(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return emit(StreamEvent{Event: "error", Data: map[string]string{"kind": "Event", "error": err.Error()}})
	}
	if first && len(evs) > initialEvents {
		for _, e := range evs[:len(evs)-initialEvents] {
			seenEv[e.UID] = evVersion(e)
		}
		evs = evs[len(evs)-initialEvents:]
	}
	for _, e := range evs {
		if seenEv[e.UID] == evVersion(e) {
			continue
		}
		seenEv[e.UID] = evVersion(e)
		if err := emit(StreamEvent{Event: "event", Data: e}); err != nil {
			return err
		}
	}
	return nil
}

func evVersion(e Event) string { return strconv.Itoa(int(e.Count)) + "@" + e.LastTimestamp }

// Sample is one Prometheus sample.
type Sample struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	Value  float64           `json:"value"`
}

// MetricsPrefix selects the agent's own metrics.
const MetricsPrefix = "booty_zfs_"

// maxSamples bounds what /api/zfs/metrics returns per node.
const maxSamples = 20000

// Metrics scrapes the agent on node and returns its booty_zfs_* samples.
func (s *Service) Metrics(ctx context.Context, node string) ([]Sample, error) {
	if node == "" {
		return nil, fmt.Errorf("%w: node is required", ErrInvalid)
	}
	resp, err := s.Kube.Agent(ctx, node, "/metrics", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent on %s: /metrics answered %s", node, resp.Status)
	}
	return ParseMetrics(io.LimitReader(resp.Body, 32<<20), MetricsPrefix, maxSamples)
}

// ParseMetrics reads the Prometheus text format and returns the samples
// whose name starts with prefix (at most max).
func ParseMetrics(r io.Reader, prefix string, max int) ([]Sample, error) {
	var out []Sample
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || !strings.HasPrefix(line, prefix) {
			continue
		}
		s, err := parseSample(line)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		if len(out) >= max {
			break
		}
	}
	return out, sc.Err()
}

func parseSample(line string) (Sample, error) {
	var s Sample
	i := strings.IndexAny(line, "{ ")
	if i < 0 {
		return s, fmt.Errorf("metrics: malformed line %q", line)
	}
	s.Name = line[:i]
	rest := line[i:]
	if rest[0] == '{' {
		labels, n, err := parseLabels(rest)
		if err != nil {
			return s, fmt.Errorf("metrics: %q: %w", line, err)
		}
		s.Labels, rest = labels, rest[n:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return s, fmt.Errorf("metrics: no value in %q", line)
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return s, fmt.Errorf("metrics: value in %q: %w", line, err)
	}
	s.Value = v
	return s, nil
}

// parseLabels parses {a="b",c="d"} at the start of s and returns the
// labels and the bytes consumed.
func parseLabels(s string) (map[string]string, int, error) {
	labels := map[string]string{}
	i := 1
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return nil, 0, fmt.Errorf("unterminated labels")
		}
		if s[i] == '}' {
			return labels, i + 1, nil
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 || i+eq+1 >= len(s) || s[i+eq+1] != '"' {
			return nil, 0, fmt.Errorf("malformed label")
		}
		name := s[i : i+eq]
		i += eq + 2
		var b strings.Builder
		for ; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				default:
					b.WriteByte(s[i])
				}
				continue
			}
			b.WriteByte(s[i])
		}
		if i >= len(s) {
			return nil, 0, fmt.Errorf("unterminated label value")
		}
		labels[name] = b.String()
		i++
	}
}

// Snapshot endpoints the agent serves (Z4), by Booty's name.
var snapshotEndpoints = map[string]string{
	"list":   "/api/v1/snapshots",
	"browse": "/api/v1/snapshots/browse",
	"file":   "/api/v1/snapshots/file",
	"diff":   "/api/v1/snapshots/diff",
}

// snapshotParams are the query parameters forwarded to the agent.
var snapshotParams = []string{"dataset", "snapshot", "path", "from", "to"}

// Snapshot proxies a snapshot list/browse/file/diff request to the agent
// on node (default: the node of the dataset's ZFSDataset). The caller
// copies and closes the response.
func (s *Service) Snapshot(ctx context.Context, endpoint, node string, q url.Values) (*http.Response, error) {
	path, ok := snapshotEndpoints[endpoint]
	if !ok {
		return nil, fmt.Errorf("%w: unknown snapshot endpoint %q", ErrInvalid, endpoint)
	}
	ds := q.Get("dataset")
	if ds == "" {
		return nil, fmt.Errorf("%w: dataset is required", ErrInvalid)
	}
	if node == "" {
		n, err := s.NodeOfDataset(ctx, ds)
		if err != nil {
			return nil, err
		}
		node = n
	}
	fq := url.Values{}
	for _, k := range snapshotParams {
		if v := q.Get(k); v != "" {
			fq.Set(k, v)
		}
	}
	return s.Kube.Agent(ctx, node, path, fq)
}

// NodeOfDataset finds the node of dataset ds: its ZFSDataset, else the
// closest ancestor's, else the node of its pool's ZFSPool.
func (s *Service) NodeOfDataset(ctx context.Context, ds string) (string, error) {
	items, err := s.Kube.List(ctx, mustKind("ZFSDataset"), "")
	if err != nil {
		return "", err
	}
	type cand struct{ path, node string }
	var cs []cand
	for _, o := range items {
		var d zfsv1.ZFSDataset
		if decode(o, &d) == nil && d.Spec.NodeName != "" {
			cs = append(cs, cand{d.Spec.Path, d.Spec.NodeName})
		}
	}
	sort.Slice(cs, func(i, j int) bool { return len(cs[i].path) > len(cs[j].path) })
	best, nodes := -1, map[string]bool{}
	for _, c := range cs {
		if best >= 0 && len(c.path) < best {
			break
		}
		if c.path == ds || strings.HasPrefix(ds, c.path+"/") {
			best = len(c.path)
			nodes[c.node] = true
		}
	}
	if n, err := single(ds, nodes); n != "" || err != nil {
		return n, err
	}
	pool, _, _ := strings.Cut(ds, "/")
	pools, err := s.Kube.List(ctx, mustKind("ZFSPool"), "")
	if err != nil {
		return "", err
	}
	for _, o := range pools {
		var p zfsv1.ZFSPool
		if decode(o, &p) == nil && p.Spec.PoolName == pool && p.Spec.NodeName != "" {
			nodes[p.Spec.NodeName] = true
		}
	}
	if n, err := single(ds, nodes); n != "" || err != nil {
		return n, err
	}
	return "", fmt.Errorf("dataset %s: %w (no ZFSDataset or ZFSPool names its node; pass node)", ds, ErrNotFound)
}

// single returns the only node in nodes, an ambiguity error for several,
// and "" for none.
func single(ds string, nodes map[string]bool) (string, error) {
	if len(nodes) > 1 {
		names := make([]string, 0, len(nodes))
		for n := range nodes {
			names = append(names, n)
		}
		sort.Strings(names)
		return "", fmt.Errorf("%w: dataset %s exists on nodes %s; pass node", ErrInvalid, ds, strings.Join(names, ", "))
	}
	for n := range nodes {
		return n, nil
	}
	return "", nil
}
