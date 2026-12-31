package main

import (
	"io"
	"strings"
	"testing"
)

func TestEscapeReader(t *testing.T) {
	r := &escapeReader{r: strings.NewReader("ls ~.\r~~x\r~.after"), lineStart: true}
	b, err := io.ReadAll(r)
	if err != nil || string(b) != "ls ~.\r~x\r" {
		t.Fatalf("got %q %v", b, err)
	}
}

func TestConsoleURL(t *testing.T) {
	u, err := consoleURL("https://booty.example/", "ws 1", "fix it", true, 80, 24)
	if err != nil || !strings.HasPrefix(u, "wss://booty.example/api/fleet/devices/ws%201/console?") || !strings.Contains(u, "reason=fix+it") || !strings.Contains(u, "cols=80") || strings.Contains(u, "token") {
		t.Fatalf("%s %v", u, err)
	}
	if _, err := consoleURL("ftp://x", "a", "r", false, 0, 0); err == nil {
		t.Fatal("ftp accepted")
	}
}

func TestConsoleStatusExitCode(t *testing.T) {
	var s consoleStatus
	s.Status = "Failure"
	if s.exitCode() != 1 {
		t.Fatal("default")
	}
	s.Details.Causes = append(s.Details.Causes, struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}{"ExitCode", "3"})
	if s.exitCode() != 3 {
		t.Fatal("exit code")
	}
}
