package k8s

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
)

// execProtocol is the channel protocol for pods/exec over WebSocket: each
// binary message starts with a stream byte (1 stdout, 2 stderr, 3 error
// status).
const execProtocol = "v4.channel.k8s.io"

// execOutputLimit caps captured stdout/stderr per stream.
const execOutputLimit = 64 << 10

// ExecResult is what a command run with Exec printed.
type ExecResult struct {
	Stdout, Stderr string
	// ExitCode is the command's exit status (0 on success).
	ExitCode int
}

// ExecError is a command that ran in the container and failed.
type ExecError struct {
	ExitCode int
	Message  string
	Stderr   string
}

func (e *ExecError) Error() string {
	msg := e.Message
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return fmt.Sprintf("exit code %d: %s", e.ExitCode, msg)
}

// Exec runs argv in a pod's container through the pods/exec subresource
// (no stdin, no tty) and waits for it; ctx bounds the run. A non-zero exit
// is an *ExecError carrying the captured stderr.
func (c *Client) Exec(ctx context.Context, namespace, pod, container string, argv []string) (ExecResult, error) {
	q := url.Values{"stdout": {"true"}, "stderr": {"true"}}
	if container != "" {
		q.Set("container", container)
	}
	for _, a := range argv {
		q.Add("command", a)
	}
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(pod) + "/exec?" + q.Encode()
	conn, proto, err := c.api.Upgrade(ctx, path, []string{execProtocol})
	if err != nil {
		return ExecResult{}, err
	}
	defer func() { _ = conn.Close() }()
	if proto != execProtocol {
		return ExecResult{}, fmt.Errorf("exec %s/%s: server chose protocol %q", namespace, pod, proto)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	res, err := readExec(conn)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, err
}

// readExec reads channel messages until the error channel reports the
// command's status or the server closes the connection.
func readExec(conn io.ReadWriter) (ExecResult, error) {
	var res ExecResult
	var stdout, stderr bytes.Buffer
	br := bufio.NewReader(conn)
	finish := func() {
		res.Stdout, res.Stderr = stdout.String(), stderr.String()
	}
	for {
		op, msg, err := readMessage(br, conn)
		if errors.Is(err, io.EOF) || (err == nil && op == opClose) {
			// v4.channel.k8s.io always ends with a status on channel 3; a
			// close without one means the connection was lost mid-command.
			finish()
			return res, errors.New("exec: connection closed before the command reported its exit status")
		}
		if err != nil {
			finish()
			return res, err
		}
		if len(msg) == 0 {
			continue
		}
		data := msg[1:]
		switch msg[0] {
		case 1:
			limitedWrite(&stdout, data)
		case 2:
			limitedWrite(&stderr, data)
		case 3:
			finish()
			return res, execStatus(data, &res)
		}
	}
}

func limitedWrite(b *bytes.Buffer, p []byte) {
	if room := execOutputLimit - b.Len(); room > 0 {
		b.Write(p[:min(len(p), room)])
	}
}

// execStatus interprets the error channel's metav1.Status.
func execStatus(data []byte, res *ExecResult) error {
	var st struct {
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
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("exec status: %w", err)
	}
	if st.Status == "Success" {
		return nil
	}
	code := -1
	for _, c := range st.Details.Causes {
		if c.Reason == "ExitCode" {
			if n, err := strconv.Atoi(c.Message); err == nil {
				code = n
			}
		}
	}
	res.ExitCode = code
	return &ExecError{ExitCode: code, Message: st.Message, Stderr: res.Stderr}
}

// WebSocket opcodes.
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// maxMessage bounds one reassembled WebSocket message.
const maxMessage = 1 << 20

// readMessage reads one complete data or close message, answering pings.
func readMessage(r *bufio.Reader, w io.Writer) (byte, []byte, error) {
	var msg []byte
	var msgOp byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return 0, nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0F
		masked := h[1]&0x80 != 0
		n := uint64(h[1] & 0x7F)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return 0, nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxMessage || uint64(len(msg))+n > maxMessage {
			return 0, nil, fmt.Errorf("websocket message larger than %d bytes", maxMessage)
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case opPing:
			if err := writeFrame(w, opPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			_ = writeFrame(w, opClose, nil)
			return opClose, nil, nil
		case opText, opBinary:
			msgOp = op
			msg = payload
		case opContinuation:
			msg = append(msg, payload...)
		default:
			return 0, nil, fmt.Errorf("websocket: unknown opcode %d", op)
		}
		if fin {
			return msgOp, msg, nil
		}
	}
}

// writeFrame writes one masked (client-to-server) frame.
func writeFrame(w io.Writer, op byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	_, err := w.Write(append(hdr, masked...))
	return err
}
