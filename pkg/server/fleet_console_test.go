package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/fleet/fleettest"
)

type consoleEnv struct {
	*authEnv
	fk *fleettest.Server
	s  *Server
}

func newConsoleEnv(t *testing.T, idle, maxDur time.Duration) *consoleEnv {
	t.Helper()
	fk := fleettest.New()
	t.Cleanup(fk.Close)
	c, err := fleet.New(fk.Config())
	if err != nil {
		t.Fatal(err)
	}
	ce := &consoleEnv{fk: fk}
	old := serverCreated
	serverCreated = func(s *Server) {
		s.fleetOverride, s.consoleIdle, s.consoleMax = c, idle, maxDur
		ce.s = s
	}
	t.Cleanup(func() { serverCreated = old })
	ce.authEnv = newAuthEnv(t)
	fk.AddDevice("ws1", nil, "Online", time.Now())
	return ce
}

func (e *consoleEnv) dial(t *testing.T, path string, hdr http.Header, protos ...string) (*websocket.Conn, int) {
	t.Helper()
	if protos == nil {
		protos = []string{fleet.ConsoleProtocol}
	}
	d := websocket.Dialer{Subprotocols: protos, HandshakeTimeout: 5 * time.Second}
	conn, res, err := d.Dial("ws"+strings.TrimPrefix(e.srv.URL, "http")+path, hdr)
	if err != nil {
		if res == nil {
			t.Fatalf("dial %s: %v", path, err)
		}
		return nil, res.StatusCode
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, res.StatusCode
}

func bearerHdr(tok string) http.Header { return http.Header{"Authorization": {"Bearer " + tok}} }

func readFrame(t *testing.T, c *websocket.Conn) (byte, string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, m, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return m[0], string(m[1:])
}

func (e *consoleEnv) consoleAudit(event string) []auth.AuditEntry {
	var out []auth.AuditEntry
	for _, en := range e.s.auth.Audit.Entries(auth.AuditQuery{Route: "/api/fleet/devices/"}) {
		if en.Event == event {
			out = append(out, en)
		}
	}
	return out
}

func waitAudit(t *testing.T, e *consoleEnv, event string) auth.AuditEntry {
	t.Helper()
	for range 100 {
		if a := e.consoleAudit(event); len(a) > 0 {
			return a[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s audit entry", event)
	return auth.AuditEntry{}
}

func TestFleetConsoleRoundTripAndAudit(t *testing.T) {
	e := newConsoleEnv(t, time.Minute, time.Hour)
	op := bearerHdr(e.tokens[auth.RoleOperator])
	conn, st := e.dial(t, "/api/fleet/devices/ws1/console?reason=check+disk&cols=100&rows=30&term=xterm", op)
	if conn == nil || conn.Subprotocol() != fleet.ConsoleProtocol {
		t.Fatalf("dial = %d", st)
	}
	if ch, s := readFrame(t, conn); ch != fleet.ConsoleStdout || s != "fake$ " {
		t.Fatalf("prompt %d %q", ch, s)
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleResize}, `{"Width":120,"Height":40}`...))
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleStdin}, "exit\r"...))
	if ch, s := readFrame(t, conn); ch != fleet.ConsoleStdout || s != "exit\r" {
		t.Fatalf("echo %d %q", ch, s)
	}
	if ch, s := readFrame(t, conn); ch != fleet.ConsoleError || !strings.Contains(s, "Success") {
		t.Fatalf("status %d %q", ch, s)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("close: %v", err)
	}

	sess := e.fk.ConsoleSessions()
	if len(sess) != 1 || !sess[0].Metadata.TTY || sess[0].Metadata.Term != "xterm" ||
		sess[0].Metadata.InitialDimensions == nil || sess[0].Metadata.InitialDimensions.Width != 100 ||
		len(sess[0].Resizes) != 1 || sess[0].Resizes[0].Height != 40 {
		t.Fatalf("upstream sessions %+v", sess)
	}
	start := waitAudit(t, e, "console.start")
	stop := waitAudit(t, e, "console.stop")
	if start.User != "ops@x" || start.Reason != "check disk" || start.Result != "ok" || start.Session == "" || start.Target != "fleet/devices/ws1/console" {
		t.Fatalf("start %+v", start)
	}
	if stop.Session != start.Session || stop.BytesIn != 5 || stop.BytesOut != int64(len("fake$ exit\r")) || stop.End != "device closed" || stop.Reason != "check disk" {
		t.Fatalf("stop %+v", stop)
	}
	// The middleware adds no generic entry for the 101.
	for _, en := range e.s.auth.Audit.Entries(auth.AuditQuery{Route: "/api/fleet/devices/ws1/console"}) {
		if en.Event == "" {
			t.Fatalf("unexpected entry %+v", en)
		}
	}
}

func TestConsoleMetadataNoTTYRunsShell(t *testing.T) {
	m := consoleMetadata(httptest.NewRequest(http.MethodGet, "/api/fleet/devices/ws1/console?tty=false", nil))
	if m.TTY || m.Command == nil || m.Command.Command != "/bin/sh" || !slices.Equal(m.Command.Args, []string{"-l"}) {
		t.Errorf("tty=false metadata %+v (command %+v), want no TTY and the command /bin/sh -l: with no command the agent runs a bare sudo, which prints its usage", m, m.Command)
	}
	if m := consoleMetadata(httptest.NewRequest(http.MethodGet, "/api/fleet/devices/ws1/console?tty=true", nil)); !m.TTY || m.Command != nil {
		t.Errorf("tty=true metadata %+v, want a TTY and no command (the agent runs sudo --login)", m)
	}

	// Through the relay: Flight Control gets the command, and the
	// console.start and console.stop entries an admin reads (JSON) record
	// tty and the command.
	for _, tc := range []struct {
		tty, want string
		wantTTY   bool
	}{
		{"false", `"tty":false,"command":"/bin/sh -l"`, false},
		{"0", `"tty":false,"command":"/bin/sh -l"`, false},
		{"1", `"tty":true`, true},
	} {
		e := newConsoleEnv(t, time.Minute, time.Hour)
		conn, st := e.dial(t, "/api/fleet/devices/ws1/console?reason=script&tty="+tc.tty, bearerHdr(e.tokens[auth.RoleOperator]))
		if conn == nil {
			t.Fatalf("tty=%s: dial = %d", tc.tty, st)
		}
		start := waitAudit(t, e, "console.start")
		var sess []fleettest.ConsoleSession
		for range 100 {
			if sess = e.fk.ConsoleSessions(); len(sess) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if len(sess) != 1 || sess[0].Metadata.TTY != tc.wantTTY || (sess[0].Metadata.Command != nil) == tc.wantTTY ||
			!tc.wantTTY && (sess[0].Metadata.Command.Command != "/bin/sh" || !slices.Equal(sess[0].Metadata.Command.Args, []string{"-l"})) {
			t.Errorf("tty=%s: upstream sessions %+v, want one with TTY %v and, without a TTY, the command /bin/sh -l", tc.tty, sess, tc.wantTTY)
		}
		_ = conn.Close()
		stop := waitAudit(t, e, "console.stop")
		for _, en := range []auth.AuditEntry{start, stop} {
			b, err := json.Marshal(en)
			if err != nil || !strings.Contains(string(b), tc.want) || (tc.wantTTY && strings.Contains(string(b), `"command"`)) {
				t.Errorf("tty=%s: %s %s (%v), want %s", tc.tty, en.Event, b, err, tc.want)
			}
		}
	}
}

func TestFleetConsoleRejections(t *testing.T) {
	e := newConsoleEnv(t, time.Minute, time.Hour)
	op := bearerHdr(e.tokens[auth.RoleOperator])
	path := "/api/fleet/devices/ws1/console?reason=x"
	if _, st := e.dial(t, path, nil); st != 401 {
		t.Errorf("anonymous = %d", st)
	}
	if _, st := e.dial(t, path, bearerHdr(e.tokens[auth.RoleViewer])); st != 403 {
		t.Errorf("viewer = %d", st)
	}
	cross := bearerHdr(e.tokens[auth.RoleOperator])
	cross.Set("Origin", "https://evil.example")
	if _, st := e.dial(t, path, cross); st != 403 {
		t.Errorf("cross-origin = %d", st)
	}
	same := bearerHdr(e.tokens[auth.RoleOperator])
	same.Set("Origin", e.srv.URL)
	if c, st := e.dial(t, path, same); c == nil {
		t.Errorf("same-origin = %d", st)
	} else {
		_ = c.Close()
	}
	if _, st := e.dial(t, "/api/fleet/devices/ws1/console", op); st != 400 {
		t.Errorf("no reason = %d", st)
	}
	if _, st := e.dial(t, "/api/fleet/devices/ws1/console?reason=%20%20", op); st != 400 {
		t.Errorf("blank reason = %d", st)
	}
	if _, st := e.dial(t, path, op, "base64.channel.k8s.io"); st != 400 {
		t.Errorf("wrong protocol = %d", st)
	}
	if _, st := e.dial(t, "/api/fleet/devices/nope/console?reason=x", op); st != 404 {
		t.Errorf("unknown device = %d", st)
	}
	if st, _ := e.do(t, "GET", path, e.tokens[auth.RoleOperator], nil); st != 400 {
		t.Errorf("plain GET = %d", st)
	}
	denied := e.s.auth.Audit.Entries(auth.AuditQuery{Route: "/api/fleet/devices/ws1/console", Result: "denied"})
	if len(denied) != 3 {
		t.Errorf("denied entries = %d", len(denied))
	}
	failed := e.consoleAudit("console.start")
	var notFound bool
	for _, en := range failed {
		if en.Status == 404 && en.Result == "error" && en.Reason == "x" {
			notFound = true
		}
	}
	if !notFound {
		t.Errorf("failed start not audited: %+v", failed)
	}
}

func TestFleetConsoleTimeouts(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		e := newConsoleEnv(t, 300*time.Millisecond, time.Hour)
		conn, _ := e.dial(t, "/api/fleet/devices/ws1/console?reason=idle", bearerHdr(e.tokens[auth.RoleOperator]))
		readFrame(t, conn)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, err := conn.ReadMessage()
		if !websocket.IsCloseError(err, consoleCloseIdle) {
			t.Fatalf("want idle close, got %v", err)
		}
		if stop := waitAudit(t, e, "console.stop"); stop.End != "idle timeout" {
			t.Fatalf("stop %+v", stop)
		}
	})
	t.Run("max duration", func(t *testing.T) {
		e := newConsoleEnv(t, time.Hour, 400*time.Millisecond)
		conn, _ := e.dial(t, "/api/fleet/devices/ws1/console?reason=max", bearerHdr(e.tokens[auth.RoleOperator]))
		readFrame(t, conn)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
					if conn.WriteMessage(websocket.BinaryMessage, []byte{fleet.ConsoleStdin, 'a'}) != nil {
						return
					}
				}
			}
		}()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, _, err := conn.ReadMessage()
			if err == nil {
				continue
			}
			if !websocket.IsCloseError(err, consoleCloseMax) {
				t.Fatalf("want max-duration close, got %v", err)
			}
			break
		}
		if s := waitAudit(t, e, "console.stop"); s.End != "max duration" || s.BytesIn == 0 {
			t.Fatalf("stop %+v", s)
		}
	})
}
