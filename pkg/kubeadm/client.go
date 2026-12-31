package kubeadm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrUnreachable wraps every transport-level failure of Client.Do (DNS,
// connect, TLS, timeout): the API server did not answer at all, as opposed
// to answering with a status the caller must interpret (StatusError).
var ErrUnreachable = errors.New("API server unreachable")

// StatusError is a non-2xx answer from the API server, with the reason and
// message of its Status body when it sent one. It matches
// ErrForbidden/ErrNotFound/ErrTooManyRequests through errors.Is so callers
// can branch on RBAC, missing objects and PodDisruptionBudget back-off
// without parsing messages.
type StatusError struct {
	Code    int
	Reason  string
	Message string
	// RetryAfter is the Retry-After header in seconds (0 when absent), which
	// the eviction API sets on a 429 caused by a PodDisruptionBudget.
	RetryAfter int
}

// Sentinel errors StatusError matches by status code.
var (
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("not found")
	ErrTooManyRequests = errors.New("too many requests")
)

func (e *StatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("API server returned %d %s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("API server returned %d", e.Code)
}

// Is lets errors.Is(err, ErrForbidden) and friends work on a StatusError.
func (e *StatusError) Is(target error) bool {
	switch target {
	case ErrForbidden:
		return e.Code == http.StatusForbidden || e.Code == http.StatusUnauthorized
	case ErrNotFound:
		return e.Code == http.StatusNotFound
	case ErrTooManyRequests:
		return e.Code == http.StatusTooManyRequests
	}
	return false
}

// Client is the plain net/http Kubernetes API client Booty shares between
// the token minter and the autopilot's cluster client: one TLS transport
// built lazily from a KubeConfig, the bearer token re-read per request
// (projected service account tokens rotate), 10 s timeouts, no client-go.
type Client struct {
	cfg KubeConfig

	once   sync.Once
	client *http.Client
	err    error

	probeMu   sync.Mutex
	probe     probeResult
	probeNow  func() time.Time
	probeTime time.Time
}

// probeResult is one answer of Reachable: whether the API server answered
// at all, and the error when it did not or did not answer 2xx.
type probeResult struct {
	reachable bool
	err       error
}

const (
	// probeTimeout bounds the Reachable probe: GET /version is served from
	// memory, so anything slower is as good as down for a status page.
	probeTimeout = 3 * time.Second
	// ProbeTTL is how long a Reachable answer is reused, so a UI polling
	// every 30 s costs the API server at most one request a minute.
	ProbeTTL = time.Minute
)

// NewClient returns a Client for cfg. Nothing is dialled until the first
// request; an empty APIServer makes every request fail with ErrNotInCluster.
func NewClient(cfg KubeConfig) *Client {
	return &Client{cfg: cfg}
}

// Config is the KubeConfig the client was built from.
func (c *Client) Config() KubeConfig { return c.cfg }

// APIServer is the URL the client talks to; empty outside a cluster.
func (c *Client) APIServer() string { return c.cfg.APIServer }

// CACert is the PEM CA the client verifies the API server with (CAData,
// else the contents of CAFile); nil when none is configured.
func (c *Client) CACert() []byte {
	if c.cfg.CAData != nil {
		return bytes.Clone(c.cfg.CAData)
	}
	if c.cfg.CAFile == "" {
		return nil
	}
	data, err := os.ReadFile(c.cfg.CAFile)
	if err != nil {
		slog.Debug("Reading API server CA failed", "file", c.cfg.CAFile, "error", err)
		return nil
	}
	return data
}

func (c *Client) httpClient() (*http.Client, error) {
	c.once.Do(func() {
		var pool *x509.CertPool
		ca := c.cfg.CAData
		if ca == nil && c.cfg.CAFile != "" {
			data, err := os.ReadFile(c.cfg.CAFile)
			if err != nil {
				c.err = fmt.Errorf("reading API server CA: %w", err)
				return
			}
			ca = data
		}
		if ca != nil {
			pool = x509.NewCertPool()
			if !pool.AppendCertsFromPEM(ca) {
				c.err = errors.New("API server CA holds no certificate")
				return
			}
		}
		tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		if c.cfg.ClientCertData != nil || c.cfg.ClientKeyData != nil {
			cert, err := tls.X509KeyPair(c.cfg.ClientCertData, c.cfg.ClientKeyData)
			if err != nil {
				c.err = fmt.Errorf("loading client certificate: %w", err)
				return
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		c.client = &http.Client{
			Timeout: requestTimeout,
			Transport: &http.Transport{
				Proxy:               nil,
				TLSClientConfig:     tlsCfg,
				TLSHandshakeTimeout: requestTimeout,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	})
	return c.client, c.err
}

func (c *Client) bearerToken() (string, error) {
	if c.cfg.TokenFile == "" {
		return c.cfg.Token, nil
	}
	token, err := os.ReadFile(c.cfg.TokenFile)
	if err != nil {
		return "", fmt.Errorf("reading service account token: %w", err)
	}
	return strings.TrimSpace(string(token)), nil
}

// Do sends method path (relative to the API server, query string included)
// with an optional JSON body and returns the response for the caller to
// read and close. contentType overrides application/json for the body
// (strategic-merge patches). Transport failures wrap ErrUnreachable; a
// status is never turned into an error here, see Drain and Decode.
func (c *Client) Do(ctx context.Context, method, path string, body []byte, contentType ...string) (*http.Response, error) {
	var h http.Header
	if body != nil {
		ct := "application/json"
		if len(contentType) > 0 && contentType[0] != "" {
			ct = contentType[0]
		}
		h = http.Header{"Content-Type": {ct}}
	}
	return c.DoHeader(ctx, method, path, body, h)
}

// DoHeader is Do with extra request headers (e.g. for pod proxy requests
// to services that authenticate Booty themselves).
func (c *Client) DoHeader(ctx context.Context, method, path string, body []byte, header http.Header) (*http.Response, error) {
	if c.cfg.APIServer == "" {
		return nil, ErrNotInCluster
	}
	client, err := c.httpClient()
	if err != nil {
		return nil, err
	}
	token, err := c.bearerToken()
	if err != nil {
		return nil, err
	}
	// The timeout must outlive this function: callers stream the body after
	// we return, and cancelling here would abort that read mid-way.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.APIServer, "/")+path, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req) //nolint:bodyclose // callers close via Drain/Decode/CloseBody
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s %s: %w: %w", method, path, ErrUnreachable, err)
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// Decode sends the request and unmarshals a 2xx JSON answer of at most
// limit bytes into v; any other status is a *StatusError.
func (c *Client) Decode(ctx context.Context, method, path string, body []byte, v any, limit int64) error {
	resp, err := c.Do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer CloseBody(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return StatusFromResponse(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(v); err != nil {
		return fmt.Errorf("decoding %s %s: %w", method, path, err)
	}
	return nil
}

// Reachable reports whether the API server answers right now, with GET
// /version (which every identity may call, authenticated or not) bounded
// by probeTimeout and the answer cached for ProbeTTL. reachable is true
// whenever the server answered, even with a non-2xx status: the error
// then says what it answered (a 401 means Booty's credentials are wrong,
// not that the cluster is down), and a transport failure wraps
// ErrUnreachable. Without an API server it is false with ErrNotInCluster
// and costs nothing.
func (c *Client) Reachable(ctx context.Context) (reachable bool, err error) {
	if c.cfg.APIServer == "" {
		return false, ErrNotInCluster
	}
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	now := c.now()
	if !c.probeTime.IsZero() && now.Sub(c.probeTime) < ProbeTTL {
		return c.probe.reachable, c.probe.err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c.probe = probeResult{}
	resp, err := c.Do(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		c.probe.err = err
	} else {
		c.probe = probeResult{reachable: true, err: Drain(resp)}
	}
	c.probeTime = now
	return c.probe.reachable, c.probe.err
}

func (c *Client) now() time.Time {
	if c.probeNow != nil {
		return c.probeNow()
	}
	return time.Now()
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Drain discards a 2xx body and closes it; any other status becomes a
// *StatusError.
func Drain(resp *http.Response) error {
	defer CloseBody(resp)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return StatusFromResponse(resp)
}

// StatusFromResponse reads the Status body of a failed answer into a
// StatusError. It does not close the body.
func StatusFromResponse(resp *http.Response) *StatusError {
	var status struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = json.Unmarshal(raw, &status)
	e := &StatusError{Code: resp.StatusCode, Reason: status.Reason, Message: status.Message}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		_, _ = fmt.Sscanf(ra, "%d", &e.RetryAfter)
	}
	return e
}

// CloseBody closes resp.Body, logging a failure at debug level.
func CloseBody(resp *http.Response) {
	if err := resp.Body.Close(); err != nil {
		slog.Debug("Closing API response failed", "error", err)
	}
}

// Upgrade opens a WebSocket connection to path (pods/exec), offering
// protocols as Sec-WebSocket-Protocol. It returns the raw upgraded
// connection and the protocol the server chose; the caller speaks the
// WebSocket framing. ctx bounds the whole connection, not only the
// handshake.
func (c *Client) Upgrade(ctx context.Context, path string, protocols []string) (io.ReadWriteCloser, string, error) {
	if c.cfg.APIServer == "" {
		return nil, "", ErrNotInCluster
	}
	client, err := c.httpClient()
	if err != nil {
		return nil, "", err
	}
	token, err := c.bearerToken()
	if err != nil {
		return nil, "", err
	}
	u := strings.TrimRight(c.cfg.APIServer, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return nil, "", err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key))
	req.Header.Set("Sec-WebSocket-Protocol", strings.Join(protocols, ", "))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// No client timeout: the upgraded stream lives as long as ctx.
	resp, err := (&http.Client{Transport: client.Transport}).Do(req) //nolint:bodyclose // returned to the caller
	if err != nil {
		return nil, "", fmt.Errorf("GET %s: %w: %w", path, ErrUnreachable, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer CloseBody(resp)
		return nil, "", StatusFromResponse(resp)
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		CloseBody(resp)
		return nil, "", fmt.Errorf("GET %s: upgraded body is not writable", path)
	}
	return rwc, resp.Header.Get("Sec-WebSocket-Protocol"), nil
}
