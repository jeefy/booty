package auth

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
)

type ctxKey int

const (
	identityKey ctxKey = iota
	auditKey
)

// FromContext returns the identity the middleware attached, or nil on a
// public route.
func FromContext(ctx context.Context) *Identity {
	id, _ := ctx.Value(identityKey).(*Identity)
	return id
}

// WithIdentity attaches id to ctx (middleware, tests).
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, identityKey, id)
}

// Actor is the name recorded as requested-by/auditActor for r: the
// authenticated username, "anonymous" with --auth=none.
func Actor(r *http.Request) string {
	if id := FromContext(r.Context()); id != nil && id.Username != "" {
		return id.Username
	}
	return "anonymous"
}

type auditTarget struct{ target string }

// SetAuditTarget names what a mutation acts on (e.g. "ZFSPool/tank") in
// its audit entry.
func SetAuditTarget(r *http.Request, target string) {
	if t, ok := r.Context().Value(auditKey).(*auditTarget); ok {
		t.target = target
	}
}

// Mutating reports whether method changes state.
func Mutating(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack lets WebSocket handlers take over the connection (recorded as
// 101 Switching Protocols).
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer cannot hijack")
	}
	c, rw, err := h.Hijack()
	if err == nil && w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return c, rw, err
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	data, _ := json.Marshal(map[string]string{"error": msg})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// Policy returns the role a request needs; Public skips authentication.
type Policy func(r *http.Request) Role

// Middleware enforces policy on next: 401 without (valid) credentials,
// 403 below the required role or on a cookie-authenticated mutation
// without the CSRF header. Every mutation on a non-public route is
// audited, including refused ones.
func (a *Authenticator) Middleware(policy Policy, target func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		need := policy(r)
		if need == Public {
			next.ServeHTTP(w, r)
			return
		}
		// A WebSocket upgrade opens an interactive channel: it gets the
		// CSRF and Origin checks of a mutation and its refusals are
		// audited; the handler audits the session itself.
		upgrade := IsWebSocketUpgrade(r)
		mut := Mutating(r.Method) || upgrade
		id, err := a.Identify(r)
		var t *auditTarget
		if mut {
			t = &auditTarget{target: target(r)}
			sw := &statusWriter{ResponseWriter: w}
			w = sw
			defer func() {
				user, role, method := "", RoleNone, "anonymous"
				if id != nil {
					user, role, method = id.Username, id.Role, id.Method
				}
				st := sw.status
				if st == 0 {
					st = http.StatusOK
				}
				if upgrade && st == http.StatusSwitchingProtocols {
					return
				}
				res := "ok"
				switch {
				case st == http.StatusUnauthorized || st == http.StatusForbidden:
					res = "denied"
				case st >= 400:
					res = "error"
				}
				a.Audit.Record(AuditEntry{Time: a.now().UTC(), User: user, Role: role, Method: r.Method, Route: r.URL.Path, Target: t.target, Status: st, Result: res, Remote: r.RemoteAddr, Auth: method})
			}()
		}
		if need == Optional && errors.Is(err, ErrUnauthenticated) {
			id, err = nil, nil
			ctx := r.Context()
			if t != nil {
				ctx = context.WithValue(ctx, auditKey, t)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if err != nil {
			if !errors.Is(err, ErrUnauthenticated) {
				slog.Debug("Authentication failed", "path", r.URL.Path, "error", err)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="booty"`)
			writeErr(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if id.Role < need {
			writeErr(w, http.StatusForbidden, "requires role "+need.String()+" (you are "+id.Role.String()+")")
			return
		}
		if upgrade && !a.SameOrigin(r) {
			writeErr(w, http.StatusForbidden, "cross-origin WebSocket refused")
			return
		}
		if mut && !a.CheckCSRF(r, id) {
			writeErr(w, http.StatusForbidden, "missing or invalid "+CSRFHeader+" header")
			return
		}
		ctx := WithIdentity(r.Context(), id)
		if t != nil {
			ctx = context.WithValue(ctx, auditKey, t)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// QueryTarget is the default audit target: the request's mac, name,
// node, dataset or path query (first present).
func QueryTarget(r *http.Request) string {
	q := r.URL.Query()
	for _, k := range []string{"mac", "name", "node", "dataset"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			return k + "=" + v
		}
	}
	return ""
}
