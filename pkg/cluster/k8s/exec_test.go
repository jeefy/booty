package k8s_test

import (
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455 accept key
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/kubeadm"
)

// wsServer answers pods/exec with canned channel messages.
func wsServer(t *testing.T, gotQuery *string, msgs ...[]byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotQuery = r.URL.Path + "?" + r.URL.RawQuery
		if r.Header.Get("Upgrade") != "websocket" || !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "v4.channel.k8s.io") {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Protocol: v4.channel.k8s.io\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(h[:]) + "\r\n\r\n")
		// A ping first: the client must answer it and keep reading.
		_, _ = buf.Write([]byte{0x89, 0})
		for _, m := range msgs {
			hdr := []byte{0x82}
			if len(m) < 126 {
				hdr = append(hdr, byte(len(m)))
			} else {
				hdr = append(hdr, 126, byte(len(m)>>8), byte(len(m)))
			}
			_, _ = buf.Write(append(hdr, m...))
		}
		_ = buf.Flush()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		b := make([]byte, 64)
		_, _ = conn.Read(b) // the pong
	}))
}

func TestExecSuccess(t *testing.T) {
	var q string
	srv := wsServer(t, &q, append([]byte{1}, "hello\n"...), append([]byte{2}, "warn"...), append([]byte{3}, `{"status":"Success"}`...))
	defer srv.Close()
	c := k8s.FromConfig(kubeadm.KubeConfig{APIServer: srv.URL})
	res, err := c.Exec(context.Background(), "ns", "p", "app", []string{"sh", "-c", "echo hello"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "hello\n" || res.Stderr != "warn" {
		t.Errorf("%+v", res)
	}
	if !strings.Contains(q, "/api/v1/namespaces/ns/pods/p/exec?") || !strings.Contains(q, "command=sh&command=-c") || !strings.Contains(q, "container=app") {
		t.Errorf("query %s", q)
	}
}

func TestExecFailure(t *testing.T) {
	var q string
	st := `{"status":"Failure","message":"command terminated with non-zero exit code","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"3"}]}}`
	srv := wsServer(t, &q, append([]byte{2}, "boom"...), append([]byte{3}, st...))
	defer srv.Close()
	c := k8s.FromConfig(kubeadm.KubeConfig{APIServer: srv.URL})
	_, err := c.Exec(context.Background(), "ns", "p", "", []string{"false"})
	var ee *k8s.ExecError
	if !errors.As(err, &ee) || ee.ExitCode != 3 || ee.Stderr != "boom" {
		t.Fatalf("err %v", err)
	}
}

func TestExecForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"reason":"Forbidden","message":"no"}`))
	}))
	defer srv.Close()
	c := k8s.FromConfig(kubeadm.KubeConfig{APIServer: srv.URL})
	if _, err := c.Exec(context.Background(), "ns", "p", "", []string{"true"}); !k8s.IsForbidden(err) {
		t.Fatalf("err %v", err)
	}
}

func TestExecLostConnectionIsError(t *testing.T) {
	var q string
	srv := wsServer(t, &q, append([]byte{1}, "partial"...))
	defer srv.Close()
	c := k8s.FromConfig(kubeadm.KubeConfig{APIServer: srv.URL})
	if _, err := c.Exec(context.Background(), "ns", "p", "", []string{"sleep", "60"}); err == nil {
		t.Fatal("a stream that ends without an exit status must be an error")
	}
}
