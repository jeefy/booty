package auth

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditEntry is one mutation (or refused mutation) through the API.
type AuditEntry struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user"`
	Role   Role      `json:"role"`
	Method string    `json:"method"`
	Route  string    `json:"route"`
	// Target is what the request acted on: a handler-provided name
	// (SetAuditTarget) or the request's mac/name/node query.
	Target string `json:"target,omitempty"`
	Status int    `json:"status"`
	// Result is ok (2xx/3xx), denied (401/403) or error.
	Result string `json:"result"`
	Remote string `json:"remote,omitempty"`
	Auth   string `json:"auth"`
	// Session fields (remote console): Event is console.start or
	// console.stop; Reason is the user's stated reason; Bytes are stdin
	// (in) and stdout/stderr (out) payload bytes; End says why it stopped.
	// TTY says whether the session has a terminal; Command is what a
	// session without one runs (a terminal session gets a login shell).
	Event           string  `json:"event,omitempty"`
	Session         string  `json:"session,omitempty"`
	Reason          string  `json:"reason,omitempty"`
	TTY             *bool   `json:"tty,omitempty"`
	Command         string  `json:"command,omitempty"`
	BytesIn         int64   `json:"bytesIn,omitempty"`
	BytesOut        int64   `json:"bytesOut,omitempty"`
	DurationSeconds float64 `json:"durationSeconds,omitempty"`
	End             string  `json:"end,omitempty"`
}

// AuditLog keeps the newest entries in memory and appends every entry to
// a JSON-lines file (when a path is set), which seeds the ring at start.
type AuditLog struct {
	mu      sync.Mutex
	entries []AuditEntry
	max     int
	path    string
}

// DefaultAuditEntries is how many entries the ring keeps.
const DefaultAuditEntries = 2000

// maxAuditFileBytes rotates the file to <path>.1 (one generation kept).
const maxAuditFileBytes = 8 << 20

// NewAuditLog opens (or creates) the log at path; "" keeps it in memory.
func NewAuditLog(path string, max int) *AuditLog {
	if max <= 0 {
		max = DefaultAuditEntries
	}
	l := &AuditLog{max: max, path: path}
	if path == "" {
		return l
	}
	f, err := os.Open(path)
	if err != nil {
		return l
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e AuditEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			l.push(e)
		}
	}
	return l
}

func (l *AuditLog) push(e AuditEntry) {
	l.entries = append(l.entries, e)
	if len(l.entries) > l.max {
		l.entries = append([]AuditEntry(nil), l.entries[len(l.entries)-l.max:]...)
	}
}

// Record logs e to the server log, the ring and the file.
func (l *AuditLog) Record(e AuditEntry) {
	attrs := []any{"user", e.User, "role", e.Role.String(), "method", e.Method, "route", e.Route, "target", e.Target, "status", e.Status, "result", e.Result, "remote", e.Remote, "auth", e.Auth}
	if e.Event != "" {
		attrs = append(attrs, "event", e.Event, "session", e.Session, "reason", e.Reason)
		if e.TTY != nil {
			attrs = append(attrs, "tty", *e.TTY)
		}
		attrs = append(attrs, "command", e.Command, "bytesIn", e.BytesIn, "bytesOut", e.BytesOut, "end", e.End)
	}
	slog.Info("Audit", attrs...)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.push(e)
	if l.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		slog.Warn("Audit log directory", "error", err)
		return
	}
	if st, err := os.Stat(l.path); err == nil && st.Size() > maxAuditFileBytes {
		_ = os.Rename(l.path, l.path+".1")
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		slog.Warn("Audit log file", "error", err)
		return
	}
	defer func() { _ = f.Close() }()
	data, _ := json.Marshal(e)
	if _, err := f.Write(append(data, '\n')); err != nil {
		slog.Warn("Writing audit log", "error", err)
	}
}

// AuditQuery filters Entries. Zero fields match everything.
type AuditQuery struct {
	User   string
	Route  string // prefix
	Result string
	Since  time.Time
	Limit  int
}

// Entries returns matching entries, newest first.
func (l *AuditLog) Entries(q AuditQuery) []AuditEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []AuditEntry{}
	for i := len(l.entries) - 1; i >= 0; i-- {
		e := l.entries[i]
		if q.User != "" && e.User != q.User {
			continue
		}
		if q.Route != "" && (len(e.Route) < len(q.Route) || e.Route[:len(q.Route)] != q.Route) {
			continue
		}
		if q.Result != "" && e.Result != q.Result {
			continue
		}
		if !q.Since.IsZero() && e.Time.Before(q.Since) {
			continue
		}
		out = append(out, e)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}
