package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jeefy/booty/pkg/fleet"
)

// `bootyctl fleet console`: an interactive shell on a device through
// Booty's audited /api/fleet/devices/<name>/console WebSocket. The bearer
// token travels in the Authorization header, never in the URL.

func newFleetConsoleCmd(opts *cliOptions) *cobra.Command {
	var reason string
	var noTTY bool
	cmd := &cobra.Command{
		Use:   "console <device> --reason <why>",
		Short: "Open an audited remote shell on a device (operator; ~. disconnects)",
		Long: `Open a remote shell on a Flight Control device through Booty.

The session is recorded in Booty's audit log with your user, the reason,
its duration and the bytes sent and received. Booty closes it after
--fleetConsoleIdleTimeout without traffic or --fleetConsoleMaxDuration.
Type ~. at the start of a line to disconnect.

With --notty, or when stdin is not a terminal, the session has no remote
terminal: the device runs /bin/sh -l, which reads commands from stdin.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(reason) == "" {
				return errors.New("--reason is required (it is recorded in the audit log)")
			}
			code, err := runConsole(cmd.Context(), opts, args[0], reason, !noTTY, os.Stdin, os.Stdout, os.Stderr)
			if err != nil {
				return err
			}
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why you open the session (required, audited)")
	cmd.Flags().BoolVar(&noTTY, "notty", false, "Do not allocate a remote pseudo-terminal")
	return cmd
}

// consoleURL is the WebSocket URL of a device console.
func consoleURL(base, device, reason string, tty bool, cols, rows int) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", base)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("server URL %q must be http or https", base)
	}
	u = u.JoinPath("api", "fleet", "devices", device, "console")
	q := url.Values{"reason": {reason}, "tty": {strconv.FormatBool(tty)}}
	if t := os.Getenv("TERM"); t != "" && tty {
		q.Set("term", t)
	}
	if cols > 0 && rows > 0 {
		q.Set("cols", strconv.Itoa(cols))
		q.Set("rows", strconv.Itoa(rows))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// consoleStatus is the Kubernetes Status sent on the error channel.
type consoleStatus struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Reason  string `json:"reason"`
	Details struct {
		Causes []struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"causes"`
	} `json:"details"`
}

// exitCode maps a Status to a process exit code.
func (s consoleStatus) exitCode() int {
	if s.Status == "Success" {
		return 0
	}
	for _, c := range s.Details.Causes {
		if c.Reason == "ExitCode" {
			if n, err := strconv.Atoi(c.Message); err == nil {
				return n
			}
		}
	}
	return 1
}

// escapeReader passes stdin through and ends on "~." at a line start.
type escapeReader struct {
	r         io.Reader
	lineStart bool
	tilde     bool
}

func (e *escapeReader) Read(p []byte) (int, error) {
	buf := make([]byte, len(p))
	n, err := e.r.Read(buf)
	out := 0
	for _, b := range buf[:n] {
		if e.tilde {
			e.tilde = false
			if b == '.' {
				return out, io.EOF
			}
			p[out] = '~'
			out++
			if b == '~' {
				e.lineStart = false
				continue
			}
		} else if b == '~' && e.lineStart {
			e.tilde = true
			continue
		}
		p[out] = b
		out++
		e.lineStart = b == '\r' || b == '\n'
	}
	return out, err
}

// runConsole runs the session and returns the remote exit code.
func runConsole(ctx context.Context, opts *cliOptions, device, reason string, tty bool, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	server := strings.TrimRight(strings.TrimSpace(opts.serverURL), "/")
	fd := -1
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd = int(f.Fd())
	}
	tty = tty && fd >= 0
	cols, rows := 0, 0
	if tty {
		cols, rows, _ = term.GetSize(fd)
	}
	u, err := consoleURL(server, device, reason, tty, cols, rows)
	if err != nil {
		return 0, err
	}
	tok, err := bearerFor(ctx, server)
	if err != nil {
		return 0, err
	}
	hdr := http.Header{}
	if tok != "" {
		hdr.Set("Authorization", "Bearer "+tok)
	}
	d := websocket.Dialer{Subprotocols: []string{fleet.ConsoleProtocol}, HandshakeTimeout: 90 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, res, err := d.DialContext(ctx, u, hdr)
	if err != nil {
		if res != nil {
			defer func() { _ = res.Body.Close() }()
			b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			var e struct {
				Error string `json:"error"`
			}
			msg := strings.TrimSpace(string(b))
			if json.Unmarshal(b, &e) == nil && e.Error != "" {
				msg = e.Error
			}
			return 0, fmt.Errorf("console %s: %s: %s", device, res.Status, msg)
		}
		return 0, fmt.Errorf("console %s: %w", device, err)
	}
	defer func() { _ = conn.Close() }()

	if tty {
		old, err := term.MakeRaw(fd)
		if err != nil {
			return 0, fmt.Errorf("raw mode: %w", err)
		}
		defer func() { _ = term.Restore(fd, old) }()
		_, _ = fmt.Fprintf(stderr, "Connected to %s (~. to disconnect)\r\n", device)
	}

	var wmu sync.Mutex
	send := func(ch byte, data []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return conn.WriteMessage(websocket.BinaryMessage, append([]byte{ch}, data...))
	}
	sendSize := func(c, r int) {
		b, _ := json.Marshal(fleet.TerminalSize{Width: uint16(c), Height: uint16(r)})
		_ = send(fleet.ConsoleResize, b)
	}
	if tty {
		stop := watchResize(fd, sendSize)
		defer stop()
	}

	done := make(chan struct{})
	go func() {
		in := io.Reader(stdin)
		if tty {
			in = &escapeReader{r: stdin, lineStart: true}
		}
		buf := make([]byte, 32<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if send(fleet.ConsoleStdin, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) && tty {
					// ~. : leave the session.
					wmu.Lock()
					_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
					wmu.Unlock()
					close(done)
					return
				}
				_ = send(fleet.ConsoleClose, []byte{fleet.ConsoleStdin})
				return
			}
		}
	}()

	code := 0
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			select {
			case <-done:
				return code, nil
			default:
			}
			if errors.As(err, &ce) {
				if ce.Code != websocket.CloseNormalClosure && ce.Text != "" {
					_, _ = fmt.Fprintf(stderr, "\r\nsession closed by Booty: %s\r\n", ce.Text)
					if code == 0 {
						code = 255
					}
				}
				return code, nil
			}
			return code, fmt.Errorf("console %s: %w", device, err)
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case fleet.ConsoleStdout:
			_, _ = stdout.Write(msg[1:])
		case fleet.ConsoleStderr:
			_, _ = stderr.Write(msg[1:])
		case fleet.ConsoleError:
			var st consoleStatus
			if json.Unmarshal(msg[1:], &st) == nil {
				code = st.exitCode()
				if code != 0 && st.Message != "" {
					_, _ = fmt.Fprintf(stderr, "\r\n%s\r\n", st.Message)
				}
			}
		}
	}
}
