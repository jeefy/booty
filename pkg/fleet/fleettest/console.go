package fleettest

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/gorilla/websocket"

	"github.com/jeefy/booty/pkg/fleet"
)

// ConsoleSession is one console connection the fake accepted.
type ConsoleSession struct {
	Device    string
	Protocols []string
	Metadata  fleet.ConsoleMetadata
	Resizes   []fleet.TerminalSize
	Stdin     []byte
	Closed    bool
}

// serveConsole fakes flightctl's /ws/v1/devices/{name}/console: the
// v5.channel.k8s.io protocol with a "shell" that echoes stdin on stdout,
// and on a line "exit" sends a Success status on the error channel and
// closes.
func (s *Server) serveConsole(w http.ResponseWriter, r *http.Request, name string) {
	s.Mu.Lock()
	_, ok := s.Devices[name]
	s.Mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	var meta fleet.ConsoleMetadata
	_ = json.Unmarshal([]byte(r.URL.Query().Get("metadata")), &meta)
	up := websocket.Upgrader{Subprotocols: []string{fleet.ConsoleProtocol}}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	s.Mu.Lock()
	s.Consoles = append(s.Consoles, ConsoleSession{Device: name, Protocols: websocket.Subprotocols(r), Metadata: meta})
	idx := len(s.Consoles) - 1
	s.Mu.Unlock()
	record := func(f func(*ConsoleSession)) {
		s.Mu.Lock()
		f(&s.Consoles[idx])
		s.Mu.Unlock()
	}
	defer record(func(c *ConsoleSession) { c.Closed = true })
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleStdout}, "fake$ "...))
	var line []byte
	for {
		t, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if t != websocket.BinaryMessage || len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case fleet.ConsoleStdin:
			data := msg[1:]
			record(func(c *ConsoleSession) { c.Stdin = append(c.Stdin, data...) })
			if err := conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleStdout}, data...)); err != nil {
				return
			}
			line = append(line, data...)
			if i := bytes.IndexAny(line, "\r\n"); i >= 0 {
				if string(bytes.TrimSpace(line[:i])) == "exit" {
					_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleError}, `{"status":"Success"}`...))
					_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					return
				}
				line = line[i+1:]
			}
		case fleet.ConsoleResize:
			var ts fleet.TerminalSize
			if json.Unmarshal(msg[1:], &ts) == nil {
				record(func(c *ConsoleSession) { c.Resizes = append(c.Resizes, ts) })
			}
		case fleet.ConsoleClose:
			return
		}
	}
}

// ConsoleSessions returns a copy of the recorded console sessions.
func (s *Server) ConsoleSessions() []ConsoleSession {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return append([]ConsoleSession(nil), s.Consoles...)
}
