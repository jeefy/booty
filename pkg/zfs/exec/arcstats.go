package exec

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ARCStatsPath is the kstat file the ZFS module exports. It is not
// namespaced, so a container sees the host's.
const ARCStatsPath = "/proc/spl/kstat/zfs/arcstats"

// ARCStats are the numeric rows of arcstats keyed by name (size, c, c_min,
// c_max, hits, misses, l2_hits, l2_size, ...).
type ARCStats map[string]uint64

// ParseARCStats parses the kstat text format: a header line, a
// "name type data" line, then one row per stat.
func ParseARCStats(b []byte) (ARCStats, error) {
	out := ARCStats{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	header := 0
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if header < 2 {
			header++
			continue
		}
		if len(f) != 3 {
			continue
		}
		v, err := strconv.ParseUint(f[2], 10, 64)
		if err != nil {
			// Type 4 is uint64; signed rows (type 3) can be negative.
			if n, nerr := strconv.ParseInt(f[2], 10, 64); nerr == nil && n < 0 {
				continue
			}
			return nil, fmt.Errorf("arcstats %s: %w", f[0], err)
		}
		out[f[0]] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("arcstats: no rows")
	}
	return out, nil
}

// ReadARCStats reads and parses path (ARCStatsPath when empty).
func ReadARCStats(path string) (ARCStats, error) {
	if path == "" {
		path = ARCStatsPath
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseARCStats(b)
}
