// Package fleettest is an in-memory Flight Control API (and OIDC issuer)
// for tests.
package fleettest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
)

// Server fakes flightctl. Fields may be edited under Mu.
type Server struct {
	*httptest.Server
	Mu       sync.Mutex
	ERs      map[string]*fleet.EnrollmentRequest
	Devices  map[string]*fleet.Device
	Fleets   map[string]*fleet.Fleet
	Events   []fleet.Event
	CSRs     map[string]map[string]any
	Requests []string // "METHOD path?query"
	// Approvals records approval bodies by request name.
	Approvals map[string]fleet.Approval
	// DenyCSR makes the CSR endpoint answer 403.
	DenyCSR bool
}

// CAPEM is the server certificate, for fleet.Config.CAPEM/IssuerCAPEM.
func (s *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// Config returns a client config pointing at the fake.
func (s *Server) Config() fleet.Config {
	return fleet.Config{APIURL: s.URL, CAPEM: s.CAPEM(), Issuer: s.URL, IssuerCAPEM: s.CAPEM(), ClientID: "flightctl", ClientSecret: "s"}
}

// New starts the fake with no objects.
func New() *Server {
	s := &Server{
		ERs: map[string]*fleet.EnrollmentRequest{}, Devices: map[string]*fleet.Device{},
		Fleets: map[string]*fleet.Fleet{}, CSRs: map[string]map[string]any{}, Approvals: map[string]fleet.Approval{},
	}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	return s
}

// AddER adds a pending enrollment request.
func (s *Server) AddER(name string, labels map[string]string, created time.Time) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	e := &fleet.EnrollmentRequest{APIVersion: "v1beta1", Kind: "EnrollmentRequest"}
	e.Metadata.Name, e.Metadata.CreationTimestamp = name, &created
	e.Spec.CSR, e.Spec.Labels = "-----BEGIN CERTIFICATE REQUEST-----\n...", labels
	e.Status = &fleet.EnrollmentRequestStatus{Conditions: []fleet.Condition{}}
	s.ERs[name] = e
}

// AddDevice adds a device.
func (s *Server) AddDevice(name string, labels map[string]string, summary string, lastSeen time.Time) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	d := &fleet.Device{APIVersion: "v1beta1", Kind: "Device"}
	d.Metadata.Name, d.Metadata.Labels = name, labels
	raw, _ := json.Marshal(map[string]any{
		"summary": map[string]string{"status": summary}, "updated": map[string]string{"status": "UpToDate"},
		"applicationsSummary": map[string]string{"status": "Healthy"}, "lastSeen": lastSeen.UTC().Format(time.RFC3339),
		"conditions": []map[string]string{{"type": "Updating", "status": "False"}},
		"os":         map[string]string{"image": "ghcr.io/ublue-os/bluefin:stable"},
	})
	var st fleet.DeviceStatus
	_ = json.Unmarshal(raw, &st)
	d.Status = &st
	s.Devices[name] = d
}

// AddFleet adds a fleet with a label selector.
func (s *Server) AddFleet(name string, match map[string]string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f := &fleet.Fleet{APIVersion: "v1beta1", Kind: "Fleet"}
	f.Metadata.Name = name
	f.Spec.Selector = &struct {
		MatchLabels map[string]string `json:"matchLabels,omitempty"`
	}{MatchLabels: match}
	s.Fleets[name] = f
}

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	write(w, 404, map[string]any{"code": 404, "message": "not found"})
}

func items[T any](m map[string]*T) []T {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []T{}
	for _, k := range keys {
		out = append(out, *m[k])
	}
	return out
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch p {
	case "/.well-known/openid-configuration":
		write(w, 200, map[string]string{"issuer": s.URL, "token_endpoint": s.URL + "/token", "authorization_endpoint": s.URL + "/auth", "jwks_uri": s.URL + "/keys"})
		return
	case "/token":
		write(w, 200, map[string]any{"access_token": "at", "id_token": "idt", "token_type": "bearer", "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer idt" {
		write(w, 401, map[string]any{"message": "unauthorized"})
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Requests = append(s.Requests, r.Method+" "+r.URL.RequestURI())
	parts := strings.Split(strings.Trim(strings.TrimPrefix(p, "/api/v1"), "/"), "/")
	get := r.Method == http.MethodGet
	switch {
	case p == "/api/version":
		write(w, 200, map[string]string{"version": "v1.4.1"})
	case parts[0] == "enrollmentrequests" && len(parts) == 1 && get:
		write(w, 200, map[string]any{"items": items(s.ERs), "metadata": map[string]any{}})
	case parts[0] == "enrollmentrequests" && len(parts) == 2 && get:
		if e, ok := s.ERs[parts[1]]; ok {
			write(w, 200, e)
			return
		}
		notFound(w)
	case parts[0] == "enrollmentrequests" && len(parts) == 3 && parts[2] == "approval" && r.Method == http.MethodPut:
		e, ok := s.ERs[parts[1]]
		if !ok {
			notFound(w)
			return
		}
		var a fleet.Approval
		_ = json.NewDecoder(r.Body).Decode(&a)
		s.Approvals[parts[1]] = a
		now := time.Now().UTC()
		st := &fleet.ApprovalStatus{Approved: a.Approved, Labels: a.Labels, ApprovedBy: "booty", ApprovedAt: &now}
		e.Status.Approval = st
		write(w, 200, st)
	case parts[0] == "devices" && len(parts) == 1 && get:
		out := []fleet.Device{}
		for _, d := range items(s.Devices) {
			if sel := r.URL.Query().Get("labelSelector"); sel != "" {
				k, v, _ := strings.Cut(sel, "=")
				if d.Metadata.Labels[k] != v {
					continue
				}
			}
			out = append(out, d)
		}
		write(w, 200, map[string]any{"items": out, "metadata": map[string]any{}})
	case parts[0] == "devices" && len(parts) == 2 && get:
		if d, ok := s.Devices[parts[1]]; ok {
			write(w, 200, d)
			return
		}
		notFound(w)
	case parts[0] == "devices" && len(parts) == 2 && r.Method == http.MethodPatch:
		d, ok := s.Devices[parts[1]]
		if !ok {
			notFound(w)
			return
		}
		if r.Header.Get("Content-Type") != "application/json-patch+json" {
			write(w, 415, map[string]any{"message": "bad content type"})
			return
		}
		var patch []struct {
			Op, Path string
			Value    map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&patch)
		for _, op := range patch {
			if op.Path == "/metadata/labels" {
				d.Metadata.Labels = op.Value
			}
		}
		write(w, 200, d)
	case parts[0] == "fleets" && len(parts) == 1 && get:
		write(w, 200, map[string]any{"items": items(s.Fleets), "metadata": map[string]any{}})
	case parts[0] == "fleets" && len(parts) == 2 && get:
		if f, ok := s.Fleets[parts[1]]; ok {
			write(w, 200, f)
			return
		}
		notFound(w)
	case parts[0] == "events" && get:
		out := []fleet.Event{}
		sel := r.URL.Query().Get("fieldSelector")
		for _, e := range s.Events {
			keep := true
			for _, c := range strings.Split(sel, ",") {
				k, v, ok := strings.Cut(c, "=")
				if !ok || strings.HasSuffix(k, ">") {
					continue
				}
				switch k {
				case "involvedObject.kind":
					keep = keep && e.InvolvedObject.Kind == v
				case "involvedObject.name":
					keep = keep && e.InvolvedObject.Name == v
				case "reason":
					keep = keep && e.Reason == v
				}
			}
			if keep {
				out = append(out, e)
			}
		}
		write(w, 200, map[string]any{"items": out, "metadata": map[string]any{}})
	case parts[0] == "certificatesigningrequests" && len(parts) == 1 && r.Method == http.MethodPost:
		if s.DenyCSR {
			write(w, 403, map[string]any{"message": "forbidden"})
			return
		}
		b, _ := io.ReadAll(r.Body)
		var csr map[string]any
		_ = json.Unmarshal(b, &csr)
		name := csr["metadata"].(map[string]any)["name"].(string)
		spec := csr["spec"].(map[string]any)
		reqPEM, _ := base64.StdEncoding.DecodeString(spec["request"].(string))
		cert := sign(reqPEM)
		csr["status"] = map[string]any{"certificate": base64.StdEncoding.EncodeToString(cert), "conditions": []any{}}
		s.CSRs[name] = csr
		write(w, 201, csr)
	case parts[0] == "certificatesigningrequests" && len(parts) == 2 && get:
		if c, ok := s.CSRs[parts[1]]; ok {
			write(w, 200, c)
			return
		}
		notFound(w)
	case parts[0] == "enrollmentconfig" && get:
		write(w, 200, map[string]any{"enrollment-service": map[string]any{
			"service":                map[string]string{"server": "https://agent-api.fleet.home.lan", "certificate-authority-data": base64.StdEncoding.EncodeToString(s.CAPEM())},
			"authentication":         map[string]string{"client-certificate-data": "", "client-key-data": ""},
			"enrollment-ui-endpoint": "https://ui.fleet.home.lan",
		}})
	default:
		notFound(w)
	}
}

var (
	caOnce sync.Once
	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
)

func sign(reqPEM []byte) []byte {
	caOnce.Do(func() {
		caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake-ca"}, IsCA: true,
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
		caCert, _ = x509.ParseCertificate(der)
	})
	blk, _ := pem.Decode(reqPEM)
	if blk == nil {
		return nil
	}
	req, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		return nil
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: req.Subject,
		NotBefore: time.Now(), NotAfter: time.Now().Add(7 * 24 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, req.PublicKey, caKey)
	if err != nil {
		return nil
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
