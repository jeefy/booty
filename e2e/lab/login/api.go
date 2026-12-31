package login

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/hardware"
)

// maxBody caps the response bodies API reads.
const maxBody = 4 << 20

// API calls Booty's HTTP API, with Token as bearer when it is set. Its
// errors never contain the token.
type API struct {
	Client *http.Client
	Base   string
	Token  string
}

// Response is a read Booty API response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Do sends body as JSON (when it is not nil) and reads the response.
func (a API) Do(ctx context.Context, method, path string, body any) (Response, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return Response{}, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Base+path, rd)
	if err != nil {
		return Response{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	res, err := a.Client.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return Response{}, fmt.Errorf("%s %s: read body: %w", method, path, err)
	}
	if len(data) > maxBody {
		return Response{}, fmt.Errorf("%s %s: body exceeds %d bytes", method, path, maxBody)
	}
	return Response{Status: res.StatusCode, Header: res.Header, Body: data}, nil
}

// Decode decodes the body strictly into v. The error does not quote the
// body, which may hold a token.
func (r Response) Decode(v any) error {
	dec := json.NewDecoder(bytes.NewReader(r.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("HTTP %d body does not decode into %T", r.Status, v)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("HTTP %d body has data after its JSON value", r.Status)
	}
	return nil
}

// ErrorMessage is the "error" field of a Booty error body, or "".
func (r Response) ErrorMessage() string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(r.Body, &e) != nil {
		return ""
	}
	return e.Error
}

// String describes the response for an error message: the status and
// Booty's error message, never a success body.
func (r Response) String() string {
	if msg := r.ErrorMessage(); msg != "" {
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Sprintf("HTTP %d: %s", r.Status, msg)
	}
	return fmt.Sprintf("HTTP %d (%d-byte body)", r.Status, len(r.Body))
}

// Expect returns an error unless the response has status want.
func (r Response) Expect(want int) error {
	if r.Status != want {
		return fmt.Errorf("got %s, want HTTP %d", r, want)
	}
	return nil
}

// AuditPage is GET /auth/audit's body (pkg/server/authz.go).
type AuditPage struct {
	Entries []auth.AuditEntry `json:"entries"`
}

// RegisterResponse is POST /register's body (pkg/server/api.go).
type RegisterResponse struct {
	Status string        `json:"status"`
	Host   hardware.Host `json:"host"`
}

// EnrollRequest is POST /fleet/enroll's body (pkg/server/platform.go,
// fleetEnrollRequest).
type EnrollRequest struct {
	Token    string `json:"token"`
	MAC      string `json:"mac"`
	Hostname string `json:"hostname"`
	Arch     string `json:"arch,omitempty"`
}

// EnrollResponse mirrors fleetEnrollResponse (pkg/server/platform.go).
type EnrollResponse struct {
	MAC        string `json:"mac"`
	Hostname   string `json:"hostname"`
	JoinToken  string `json:"joinToken"`
	Endpoint   string `json:"endpoint"`
	K0sVersion string `json:"k0sVersion"`
	K0sURL     string `json:"k0sURL"`
	K0sSHA256  string `json:"k0sSHA256,omitempty"`
	BootyURL   string `json:"bootyURL"`
}
