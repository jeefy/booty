package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// Browse limits.
const (
	// DefaultMaxFileBytes caps a single-file download.
	DefaultMaxFileBytes = 64 << 20
	// MaxListEntries caps one directory listing.
	MaxListEntries = 5000
	// MaxDiffEntries caps one zfs diff answer.
	MaxDiffEntries = 10000
)

var (
	datasetRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]*$`)
	snapNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)
)

// BrowseHandler serves read-only snapshot browsing and zfs diff:
//
//	GET /api/v1/snapshots?dataset=D                      snapshots of D
//	GET /api/v1/snapshots/browse?dataset=D&snapshot=S&path=P   directory listing
//	GET /api/v1/snapshots/file?dataset=D&snapshot=S&path=P     file download
//	GET /api/v1/snapshots/diff?dataset=D&from=S[&to=T]          zfs diff
//
// Files are read below <host root><mountpoint>/.zfs/snapshot/S through an
// os.Root, so neither ".." nor symlinks can leave the snapshot. Downloads
// above maxFile bytes are refused (413). Callers wrap it in
// RequireBrowseToken; Booty proxies these endpoints (Z6).
func (a *Agent) BrowseHandler(maxFile int64) http.Handler {
	if maxFile <= 0 {
		maxFile = DefaultMaxFileBytes
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/snapshots", a.handleSnapshots)
	mux.HandleFunc("GET /api/v1/snapshots/browse", a.handleBrowse)
	mux.HandleFunc("GET /api/v1/snapshots/file", func(w http.ResponseWriter, r *http.Request) { a.handleFile(w, r, maxFile) })
	mux.HandleFunc("GET /api/v1/snapshots/diff", a.handleDiff)
	return mux
}

// BrowseTokenHeader carries the shared browse token. Booty reaches the
// agent through the API server pod proxy, which strips Authorization.
const BrowseTokenHeader = "X-Booty-Agent-Token"

// DefaultBrowseTokenFile is where the DaemonSet mounts the token Secret.
const DefaultBrowseTokenFile = "/var/run/booty-zfs-agent/token"

// RequireBrowseToken refuses requests whose BrowseTokenHeader does not
// match the token in tokenFile (re-read per request, so a rotated or newly
// created Secret is picked up). Without a token the endpoints answer 503:
// they read every snapshot on the node as root, so they never run open.
func RequireBrowseToken(tokenFile string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want, err := os.ReadFile(tokenFile)
		want = []byte(strings.TrimSpace(string(want)))
		if err != nil || len(want) == 0 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "snapshot browsing is disabled: no browse token provisioned"})
			return
		}
		got := []byte(r.Header.Get(BrowseTokenHeader))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid " + BrowseTokenHeader})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var he *httpError
	switch {
	case errors.As(err, &he):
		code = he.code
	case errors.Is(err, fs.ErrNotExist):
		code = http.StatusNotFound
	case errors.Is(err, fs.ErrPermission):
		code = http.StatusForbidden
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func validDataset(ds string) error {
	if !datasetRe.MatchString(ds) || strings.Contains(ds, "//") || strings.HasSuffix(ds, "/") {
		return badRequest("invalid dataset %q", ds)
	}
	for _, c := range strings.Split(ds, "/") {
		if c == "." || c == ".." {
			return badRequest("invalid dataset %q", ds)
		}
	}
	return nil
}

func validSnapName(s string) error {
	if !snapNameRe.MatchString(s) || s == "." || s == ".." {
		return badRequest("invalid snapshot name %q", s)
	}
	return nil
}

// snapshotExists checks ds@snap is a snapshot directly of ds.
func (a *Agent) snapshotExists(ctx context.Context, ds, snap string) error {
	snaps, err := zexec.ListSnapshots(ctx, a.Runner, ds, "")
	if err != nil {
		return &httpError{http.StatusNotFound, "dataset " + ds + " not found"}
	}
	for _, s := range snaps {
		if s.Short() == snap {
			return nil
		}
	}
	return &httpError{http.StatusNotFound, "snapshot " + ds + "@" + snap + " not found"}
}

// snapshotRoot opens the snapshot's directory as an os.Root.
func (a *Agent) snapshotRoot(ctx context.Context, q map[string][]string) (*os.Root, error) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	ds, snap := get("dataset"), get("snapshot")
	if err := validDataset(ds); err != nil {
		return nil, err
	}
	if err := validSnapName(snap); err != nil {
		return nil, err
	}
	out, err := a.Runner.Run(ctx, "zfs", "get", "-H", "-p", "-o", "value", "type,mountpoint,mounted", ds)
	if err != nil {
		return nil, &httpError{http.StatusNotFound, "dataset " + ds + " not found"}
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(f) != 3 || f[0] != "filesystem" {
		return nil, badRequest("%s is not a filesystem", ds)
	}
	if f[2] != "yes" || !strings.HasPrefix(f[1], "/") {
		return nil, &httpError{http.StatusConflict, ds + " is not mounted"}
	}
	if err := a.snapshotExists(ctx, ds, snap); err != nil {
		return nil, err
	}
	dir := a.Host.p(path.Join(f[1], ".zfs", "snapshot", snap))
	return os.OpenRoot(dir)
}

// relPath turns a user path into an os.Root-relative one.
func relPath(p string) string {
	r := strings.TrimPrefix(path.Clean("/"+p), "/")
	if r == "" {
		return "."
	}
	return r
}

// SnapshotEntry is one item of a snapshot directory listing.
type SnapshotEntry struct {
	Name    string    `json:"name"`
	Type    string    `json:"type"` // file, dir, symlink, other
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"modTime"`
	Target  string    `json:"target,omitempty"`
}

func entryType(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "file"
	case m.IsDir():
		return "dir"
	case m&fs.ModeSymlink != 0:
		return "symlink"
	}
	return "other"
}

func (a *Agent) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	ds := r.URL.Query().Get("dataset")
	if err := validDataset(ds); err != nil {
		writeErr(w, err)
		return
	}
	snaps, err := zexec.ListSnapshots(r.Context(), a.Runner, ds, "")
	if err != nil {
		writeErr(w, &httpError{http.StatusNotFound, "dataset " + ds + " not found"})
		return
	}
	type item struct {
		Name     string    `json:"name"`
		GUID     string    `json:"guid"`
		Creation time.Time `json:"creation"`
	}
	out := []item{}
	for _, s := range snaps {
		out = append(out, item{s.Short(), s.GUID, s.Creation})
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset": ds, "snapshots": out})
}

func (a *Agent) handleBrowse(w http.ResponseWriter, r *http.Request) {
	root, err := a.snapshotRoot(r.Context(), r.URL.Query())
	if err != nil {
		writeErr(w, err)
		return
	}
	defer func() { _ = root.Close() }()
	rel := relPath(r.URL.Query().Get("path"))
	d, err := root.Open(rel)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer func() { _ = d.Close() }()
	st, err := d.Stat()
	if err != nil {
		writeErr(w, err)
		return
	}
	if !st.IsDir() {
		writeErr(w, badRequest("%s is not a directory", rel))
		return
	}
	ents, err := d.ReadDir(MaxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, err)
		return
	}
	truncated := len(ents) > MaxListEntries
	if truncated {
		ents = ents[:MaxListEntries]
	}
	out := make([]SnapshotEntry, 0, len(ents))
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		se := SnapshotEntry{Name: e.Name(), Type: entryType(info.Mode()), Size: info.Size(), Mode: info.Mode().String(), ModTime: info.ModTime().UTC()}
		if se.Type == "symlink" {
			se.Target, _ = root.Readlink(path.Join(rel, e.Name()))
		}
		out = append(out, se)
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": "/" + strings.TrimPrefix(rel, "."), "entries": out, "truncated": truncated})
}

func (a *Agent) handleFile(w http.ResponseWriter, r *http.Request, maxFile int64) {
	root, err := a.snapshotRoot(r.Context(), r.URL.Query())
	if err != nil {
		writeErr(w, err)
		return
	}
	defer func() { _ = root.Close() }()
	rel := relPath(r.URL.Query().Get("path"))
	f, err := root.Open(rel)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, err)
		return
	}
	if !st.Mode().IsRegular() {
		writeErr(w, badRequest("%s is not a regular file", rel))
		return
	}
	if st.Size() > maxFile {
		writeErr(w, &httpError{http.StatusRequestEntityTooLarge, fmt.Sprintf("%s is %d bytes; the download limit is %d", rel, st.Size(), maxFile)})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(rel)))
	_, _ = io.Copy(w, io.LimitReader(f, maxFile))
}

func (a *Agent) handleDiff(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ds, from, to := q.Get("dataset"), q.Get("from"), q.Get("to")
	if err := validDataset(ds); err != nil {
		writeErr(w, err)
		return
	}
	if err := validSnapName(from); err != nil {
		writeErr(w, err)
		return
	}
	if err := a.snapshotExists(r.Context(), ds, from); err != nil {
		writeErr(w, err)
		return
	}
	args := []string{"diff", "-FHt", ds + "@" + from}
	if to != "" {
		if err := validSnapName(to); err != nil {
			writeErr(w, err)
			return
		}
		if err := a.snapshotExists(r.Context(), ds, to); err != nil {
			writeErr(w, err)
			return
		}
		args = append(args, ds+"@"+to)
	} else {
		args = append(args, ds)
	}
	out, err := a.Runner.Run(r.Context(), "zfs", args...)
	if err != nil {
		writeErr(w, fmt.Errorf("zfs diff: %w", err))
		return
	}
	entries, err := zexec.ParseDiff(out)
	if err != nil {
		writeErr(w, err)
		return
	}
	truncated := len(entries) > MaxDiffEntries
	if truncated {
		entries = entries[:MaxDiffEntries]
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset": ds, "from": from, "to": to, "entries": entries, "truncated": truncated})
}
