package fleet_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jeefy/booty/pkg/fleet"
)

func TestResumeAndDecommission(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Devices["ws1"].Metadata.Annotations = map[string]string{fleet.AnnotationConflictPaused: "true"}

	n, err := c.ResumeDevice(ctx, "ws1")
	if err != nil || n != 1 {
		t.Fatalf("resume = %d, %v", n, err)
	}
	if n, _ := c.ResumeDevice(ctx, "ws1"); n != 0 {
		t.Fatalf("second resume = %d", n)
	}
	if _, err := c.ResumeDevice(ctx, "a,b"); err == nil {
		t.Fatal("selector injection accepted")
	}
	if fk.Requests[0] != "POST /api/v1/deviceactions/resume" {
		t.Fatalf("requests %v", fk.Requests)
	}

	if _, err := c.DecommissionDevice(ctx, "ws1", "Terminal"); err == nil {
		t.Fatal("bad target accepted")
	}
	if _, err := c.DecommissionDevice(ctx, "ws1", fleet.DecommissionFactoryReset); err != nil {
		t.Fatal(err)
	}
	if fk.Decommissions["ws1"] != "FactoryReset" {
		t.Fatalf("decommissions %v", fk.Decommissions)
	}
	if _, err := c.DecommissionDevice(ctx, "nope", fleet.DecommissionUnenroll); !fleet.IsNotFound(err) {
		t.Fatalf("missing device: %v", err)
	}
}

func TestRenderedAndDiff(t *testing.T) {
	c, fk := newClient(t)
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.Rendered["ws1"] = json.RawMessage(`{"os":{"image":"quay.io/bluefin:42"},"config":[{"name":"motd","inline":[{"path":"/etc/motd","content":"hi ws1"}]}],"consoles":[]}`)
	d, err := c.RenderedDevice(context.Background(), "ws1")
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	_ = json.Unmarshal(d.Spec, &spec)
	tmpl := map[string]any{
		"os":      map[string]any{"image": "quay.io/bluefin:41"},
		"config":  []any{map[string]any{"name": "motd", "inline": []any{map[string]any{"path": "/etc/motd", "content": "hi {{ .metadata.name }}"}}}},
		"systemd": map[string]any{"matchPatterns": []any{"x"}},
	}
	got := fleet.DiffSpecs(tmpl, spec)
	want := map[string]string{
		"/config/0/inline/0/content": "changed",
		"/consoles":                  "added",
		"/os/image":                  "changed",
		"/systemd":                   "removed",
	}
	if len(got) != len(want) {
		t.Fatalf("diff %+v", got)
	}
	for _, ch := range got {
		if want[ch.Path] != ch.Op {
			t.Fatalf("unexpected %+v", ch)
		}
		if ch.Path == "/config/0/inline/0/content" && !ch.Parameterized {
			t.Fatal("placeholder not flagged")
		}
		if ch.Path == "/os/image" && ch.Parameterized {
			t.Fatal("plain value flagged")
		}
	}
	if d := fleet.DiffSpecs(spec, spec); len(d) != 0 {
		t.Fatalf("self diff %+v", d)
	}
}

func TestConsoleURLAndDial(t *testing.T) {
	c, fk := newClient(t)
	fk.AddDevice("ws1", nil, "Online", time.Now())
	u, err := c.ConsoleURL("ws1", fleet.ConsoleMetadata{TTY: true, Term: "xterm-256color", InitialDimensions: &fleet.TerminalSize{Width: 80, Height: 24}})
	if err != nil || !strings.HasPrefix(u, "wss://") || !strings.Contains(u, "/ws/v1/devices/ws1/console?metadata=") || !strings.Contains(u, "%22Width%22%3A80") {
		t.Fatalf("url %s %v", u, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := c.DialConsole(ctx, "ws1", fleet.ConsoleMetadata{TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, m, err := conn.ReadMessage(); err != nil || m[0] != fleet.ConsoleStdout {
		t.Fatalf("prompt %q %v", m, err)
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{fleet.ConsoleStdin}, "hi"...))
	if _, m, err := conn.ReadMessage(); err != nil || string(m[1:]) != "hi" {
		t.Fatalf("echo %q %v", m, err)
	}
	if s := fk.ConsoleSessions(); len(s) != 1 || s[0].Protocols[0] != fleet.ConsoleProtocol || !s[0].Metadata.TTY {
		t.Fatalf("sessions %+v", s)
	}
	if _, err := c.DialConsole(ctx, "missing", fleet.ConsoleMetadata{}); !fleet.IsNotFound(err) {
		t.Fatalf("missing: %v", err)
	}
}
