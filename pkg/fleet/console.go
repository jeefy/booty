package fleet

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"
)

// DialConsole opens the device console WebSocket on flightctl with Booty's
// service token (Authorization header) and the v5 stream protocol.
// flightctl answers the upgrade only after the agent has picked a protocol
// (up to a minute).
func (c *Client) DialConsole(ctx context.Context, name string, meta ConsoleMetadata) (*websocket.Conn, error) {
	u, err := c.ConsoleURL(name, meta)
	if err != nil {
		return nil, err
	}
	tok, cached, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	d := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 0, // bounded by ctx
		Subprotocols:     []string{ConsoleProtocol},
	}
	if tr, ok := c.api.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		d.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	h := http.Header{"Authorization": {"Bearer " + tok}}
	conn, resp, err := d.DialContext(ctx, u, h)
	if err != nil {
		if resp != nil {
			defer func() { _ = resp.Body.Close() }()
			if cached && refused(resp.StatusCode) {
				// The next dial fetches a new token (see Do).
				c.forget(tok)
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, &APIError{Method: http.MethodGet, Path: "/ws/v1/devices/" + name + "/console", Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
		}
		return nil, fmt.Errorf("console %s: %w", name, err)
	}
	if conn.Subprotocol() != ConsoleProtocol {
		_ = conn.Close()
		return nil, fmt.Errorf("console %s: flightctl selected protocol %q, want %s", name, conn.Subprotocol(), ConsoleProtocol)
	}
	return conn, nil
}
