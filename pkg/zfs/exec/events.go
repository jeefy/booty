package exec

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// ZEvent is one event from `zpool events -v` (the stream zed consumes).
type ZEvent struct {
	// Class is e.g. ereport.fs.zfs.checksum or sysevent.fs.zfs.scrub_finish.
	Class string
	Time  time.Time
	EID   int64
	Pool  string
	// VdevPath, VdevState and VdevLastState are set for vdev events.
	VdevPath      string
	VdevState     string
	VdevLastState string
	// Fields holds every top-level key with quotes and hex decoding left as
	// printed (nested nvlists such as detector are skipped).
	Fields map[string]string
}

// ParseZpoolEvents reads `zpool events -v [-f]` output and calls fn for
// every complete event. It returns fn's first error, or the reader's.
func ParseZpoolEvents(r io.Reader, fn func(ZEvent) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var cur *ZEvent
	depth := 0
	flush := func() error {
		if cur == nil {
			return nil
		}
		ev := *cur
		cur = nil
		ev.finish()
		return fn(ev)
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			// Header ("TIME CLASS") or an event's first line
			// ("Dec  1 2026 18:17:08.132588807 <class>").
			if strings.HasPrefix(line, "TIME ") {
				continue
			}
			if err := flush(); err != nil {
				return err
			}
			f := strings.Fields(line)
			cur = &ZEvent{Class: f[len(f)-1], Fields: map[string]string{}}
			depth = 0
			continue
		}
		if cur == nil {
			continue
		}
		t := strings.TrimSpace(line)
		switch {
		case strings.HasSuffix(t, "(embedded nvlist)"):
			depth++
			continue
		case strings.HasPrefix(t, "(end ") && strings.HasSuffix(t, ")"):
			if depth > 0 {
				depth--
			}
			continue
		case strings.HasPrefix(t, "(array embedded nvlist)"):
			continue
		}
		if depth > 0 {
			continue
		}
		k, v, ok := strings.Cut(t, " = ")
		if !ok {
			k, v = strings.TrimSuffix(t, " ="), ""
		}
		cur.Fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

func (e *ZEvent) finish() {
	if c := unquote(e.Fields["class"]); c != "" {
		e.Class = c
	}
	e.Pool = unquote(e.Fields["pool"])
	e.VdevPath = unquote(e.Fields["vdev_path"])
	e.VdevState = firstWordUnquoted(e.Fields["vdev_state"])
	e.VdevLastState = firstWordUnquoted(e.Fields["vdev_laststate"])
	if eid, err := parseHex(e.Fields["eid"]); err == nil {
		e.EID = eid
	}
	// time = 0x<sec> 0x<nsec>
	if f := strings.Fields(e.Fields["time"]); len(f) == 2 {
		s, err1 := parseHex(f[0])
		ns, err2 := parseHex(f[1])
		if err1 == nil && err2 == nil {
			e.Time = time.Unix(s, ns)
		}
	}
}

func unquote(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return s
}

// firstWordUnquoted turns `"OFFLINE" (0x2)` into OFFLINE.
func firstWordUnquoted(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return unquote(f[0])
	}
	return ""
}

func parseHex(s string) (int64, error) {
	u, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(s), "0x"), 16, 64)
	return int64(u), err
}

// Streamer starts a long-running host command and returns its stdout. The
// command is killed when ctx ends; Close waits for it.
type Streamer interface {
	Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error)
}

// FollowZpoolEvents runs `zpool events -v -f` and calls fn for every event
// until ctx ends or the command exits.
func FollowZpoolEvents(ctx context.Context, s Streamer, fn func(ZEvent) error) error {
	rc, err := s.Stream(ctx, "zpool", "events", "-v", "-f")
	if err != nil {
		return err
	}
	perr := ParseZpoolEvents(rc, fn)
	cerr := rc.Close()
	if perr != nil {
		return perr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cerr != nil {
		return fmt.Errorf("zpool events: %w", cerr)
	}
	return fmt.Errorf("zpool events: exited")
}
