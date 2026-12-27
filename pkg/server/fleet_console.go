package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
	"github.com/spf13/viper"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/fleet"
)

// Remote console: GET /api/fleet/devices/<name>/console upgrades to a
// WebSocket speaking flightctl's protocol (v5.channel.k8s.io: binary
// messages, first byte = channel) and relays it to flightctl's
// /ws/v1/devices/<name>/console with Booty's service identity.
//
// Access: operator (routeRole); the auth middleware checks the Origin and,
// for cookie sessions, the booty.csrf.<token> subprotocol. Query:
// reason (required), tty, cols, rows, term. Every session is audited at
// start and stop with the reason and byte counts, and closed after
// --fleetConsoleIdleTimeout without traffic or --fleetConsoleMaxDuration.

const (
	consoleMaxReason  = 200
	consoleMaxMessage = 1 << 20
	// Close codes sent to the client (4000-4999 are application codes).
	consoleCloseIdle = 4000
	consoleCloseMax  = 4001
)

// isFleetConsolePath matches /api/fleet/devices/<name>/console.
func isFleetConsolePath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/api/fleet/devices/")
	if !ok {
		return false
	}
	name, tail, ok := strings.Cut(strings.TrimSuffix(rest, "/"), "/")
	return ok && name != "" && tail == "console"
}

func (s *Server) consoleTimeouts() (idle, maxDur time.Duration) {
	idle, maxDur = s.consoleIdle, s.consoleMax
	if idle <= 0 {
		idle = viper.GetDuration(config.FleetConsoleIdleTimeout)
	}
	if maxDur <= 0 {
		maxDur = viper.GetDuration(config.FleetConsoleMaxDuration)
	}
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	if maxDur <= 0 {
		maxDur = 2 * time.Hour
	}
	return idle, maxDur
}

// consoleReason validates the mandatory session reason.
func consoleReason(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return "", errors.New("a session reason is required (?reason=)")
	case len(v) > consoleMaxReason:
		return "", errors.New("the session reason is longer than 200 characters")
	case strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0:
		return "", errors.New("the session reason contains control characters")
	}
	return v, nil
}

func consoleMetadata(r *http.Request) fleet.ConsoleMetadata {
	q := r.URL.Query()
	m := fleet.ConsoleMetadata{TTY: q.Get("tty") != "false" && q.Get("tty") != "0"}
	if t := q.Get("term"); t != "" && len(t) <= 64 && strings.IndexFunc(t, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '.' && r != '_'
	}) < 0 {
		m.Term = t
	} else if m.TTY {
		m.Term = "xterm-256color"
	}
	cols, _ := strconv.ParseUint(q.Get("cols"), 10, 16)
	rows, _ := strconv.ParseUint(q.Get("rows"), 10, 16)
	if cols > 0 && rows > 0 {
		m.InitialDimensions = &fleet.TerminalSize{Width: uint16(cols), Height: uint16(rows)}
	}
	if !m.TTY {
		// With a terminal the agent runs `sudo --login`. Without one it
		// runs `sudo --non-interactive -- <command>`, and with no command
		// sudo only prints its usage (F17). A login shell reads stdin.
		m.Command = &struct {
			Command string   `json:"command,omitempty"`
			Args    []string `json:"args,omitempty"`
		}{Command: "/bin/sh", Args: []string{"-l"}}
	}
	return m
}

func offers(r *http.Request, proto string) bool {
	for _, p := range auth.Subprotocols(r) {
		if p == proto {
			return true
		}
	}
	return false
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) handleFleetConsole(w http.ResponseWriter, r *http.Request, name string) {
	target := "fleet/devices/" + name + "/console"
	auth.SetAuditTarget(r, target)
	if !auth.IsWebSocketUpgrade(r) {
		writeError(w, http.StatusBadRequest, "the console is a WebSocket endpoint")
		return
	}
	if err := fleet.ValidName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !offers(r, fleet.ConsoleProtocol) {
		writeError(w, http.StatusBadRequest, "offer the "+fleet.ConsoleProtocol+" subprotocol")
		return
	}
	reason, err := consoleReason(r.URL.Query().Get("reason"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	withSlot(w, &s.consoles, maxConsoleSessions, "console sessions", func() {
		s.runFleetConsole(w, r, name, target, reason)
	})
}

func (s *Server) runFleetConsole(w http.ResponseWriter, r *http.Request, name, target, reason string) {
	c, err := s.fleetAPI(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	id := auth.FromContext(r.Context())
	if id == nil {
		id = auth.Anonymous()
	}
	meta := consoleMetadata(r)
	tty := meta.TTY
	entry := auth.AuditEntry{
		User: id.Username, Role: id.Role, Method: r.Method, Route: r.URL.Path, Target: target,
		Remote: r.RemoteAddr, Auth: id.Method, Session: newSessionID(), Reason: reason, TTY: &tty,
	}
	if meta.Command != nil {
		entry.Command = strings.Join(append([]string{meta.Command.Command}, meta.Command.Args...), " ")
	}
	record := func(e auth.AuditEntry) {
		e.Time = s.now().UTC()
		if s.auth != nil && s.auth.Audit != nil {
			s.auth.Audit.Record(e)
		}
	}

	// Dial flightctl first so failures are plain HTTP errors. flightctl
	// waits up to a minute for the agent to pick a protocol.
	dctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
	up, err := c.DialConsole(dctx, name, meta)
	cancel()
	if err != nil {
		e := entry
		e.Event, e.Status, e.Result, e.End = "console.start", http.StatusBadGateway, "error", err.Error()
		var ae *fleet.APIError
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
			e.Status = ae.Status
		}
		record(e)
		fleetError(w, err)
		return
	}
	defer func() { _ = up.Close() }()

	upg := websocket.Upgrader{
		Subprotocols: []string{fleet.ConsoleProtocol},
		// The auth middleware already enforced the same-origin rule.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	down, err := upg.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade answered the client
	}
	defer func() { _ = down.Close() }()
	down.SetReadLimit(consoleMaxMessage)
	up.SetReadLimit(consoleMaxMessage)

	start := s.now()
	e := entry
	e.Event, e.Status, e.Result = "console.start", http.StatusSwitchingProtocols, "ok"
	record(e)

	idle, maxDur := s.consoleTimeouts()
	var in, out atomic.Int64
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan string, 3)
	var once sync.Once
	finish := func(why string) { once.Do(func() { done <- why }) }

	// client -> device: stdin, resize and close only.
	go func() {
		for {
			t, msg, err := down.ReadMessage()
			if err != nil {
				finish("client closed")
				return
			}
			if t != websocket.BinaryMessage || len(msg) == 0 {
				continue
			}
			switch msg[0] {
			case fleet.ConsoleStdin:
				in.Add(int64(len(msg) - 1))
			case fleet.ConsoleResize, fleet.ConsoleClose:
			default:
				continue
			}
			last.Store(time.Now().UnixNano())
			if err := up.WriteMessage(websocket.BinaryMessage, msg); err != nil {
				finish("device closed")
				return
			}
		}
	}()
	// device -> client.
	go func() {
		for {
			t, msg, err := up.ReadMessage()
			if err != nil {
				finish("device closed")
				return
			}
			if t != websocket.BinaryMessage || len(msg) == 0 {
				continue
			}
			if msg[0] == fleet.ConsoleStdout || msg[0] == fleet.ConsoleStderr {
				out.Add(int64(len(msg) - 1))
			}
			last.Store(time.Now().UnixNano())
			if err := down.WriteMessage(websocket.BinaryMessage, msg); err != nil {
				finish("client closed")
				return
			}
		}
	}()

	tick := min(max(idle/10, 50*time.Millisecond), 10*time.Second)
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	deadline := time.NewTimer(maxDur)
	defer deadline.Stop()
	var why string
loop:
	for {
		select {
		case why = <-done:
			break loop
		case <-deadline.C:
			why = "max duration"
			break loop
		case <-ticker.C:
			if time.Since(time.Unix(0, last.Load())) >= idle {
				why = "idle timeout"
				break loop
			}
		}
	}
	code, text := websocket.CloseNormalClosure, ""
	switch why {
	case "idle timeout":
		code, text = consoleCloseIdle, "idle timeout ("+idle.String()+")"
	case "max duration":
		code, text = consoleCloseMax, "maximum session duration ("+maxDur.String()+")"
	}
	dl := time.Now().Add(2 * time.Second)
	_ = up.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), dl)
	_ = down.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), dl)

	e = entry
	e.Event, e.Status, e.Result, e.End = "console.stop", http.StatusSwitchingProtocols, "ok", why
	e.BytesIn, e.BytesOut = in.Load(), out.Load()
	e.DurationSeconds = s.now().Sub(start).Round(time.Millisecond).Seconds()
	record(e)
}
