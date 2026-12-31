package auth

import (
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
)

// CSRFSubprotocolPrefix carries the CSRF token of a cookie-authenticated
// WebSocket upgrade: browsers cannot set headers on a WebSocket, so the
// web UI offers "booty.csrf.<token>" in Sec-WebSocket-Protocol next to the
// real protocol. The server never selects it.
const CSRFSubprotocolPrefix = "booty.csrf."

// IsWebSocketUpgrade reports whether r asks for a WebSocket.
func IsWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		headerHasToken(r.Header, "Connection", "upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// Subprotocols are the offered Sec-WebSocket-Protocol values.
func Subprotocols(r *http.Request) []string {
	var out []string
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func csrfFromSubprotocol(r *http.Request) string {
	for _, p := range Subprotocols(r) {
		if t, ok := strings.CutPrefix(p, CSRFSubprotocolPrefix); ok {
			return t
		}
	}
	return ""
}

// SameOrigin checks the Origin of a WebSocket upgrade or a logout. An
// absent Origin is allowed: browsers send one on every POST and on every
// WebSocket upgrade, so only non-browser clients omit it (a cookie-session
// upgrade still needs the CSRF token). Otherwise the host must be the
// request's or --authPublicURL's. The scheme is not compared so a
// TLS-terminating proxy without --authPublicURL still works.
func (a *Authenticator) SameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if a != nil && a.cfg.PublicURL != "" {
		if p, err := url.Parse(a.cfg.PublicURL); err == nil && strings.EqualFold(p.Host, u.Host) {
			return true
		}
	}
	return false
}

func constantEq(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
