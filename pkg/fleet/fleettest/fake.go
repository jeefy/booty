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
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/pkg/fleet"
)

// Server fakes flightctl. Fields may be edited under Mu.
type Server struct {
	*httptest.Server
	Mu      sync.Mutex
	ERs     map[string]*fleet.EnrollmentRequest
	Devices map[string]*fleet.Device
	Fleets  map[string]*fleet.Fleet
	// TVs holds template versions per fleet, oldest first.
	TVs      map[string][]fleet.TemplateVersion
	RSs      map[string]*fleet.ResourceSync
	Repos    map[string]*fleet.Repository
	Events   []fleet.Event
	CSRs     map[string]map[string]any
	Requests []string // "METHOD path?query"
	// Approvals records approval bodies by request name.
	Approvals map[string]fleet.Approval
	// DenyCSR makes the CSR endpoint answer 403.
	DenyCSR bool
	// FailToken makes the issuer's token endpoint answer 500.
	FailToken bool
	// EnrollmentCA is the enrollment config's certificate-authority-data
	// (nil: the server certificate).
	EnrollmentCA []byte
	// Rendered overrides a device's rendered spec (default: its spec).
	Rendered map[string]json.RawMessage
	// Decommissions records decommission targets by device.
	Decommissions map[string]string
	// Consoles records console sessions (see console.go).
	Consoles []ConsoleSession
	// Groups, when not nil, go into the tokens the issuer mints, and the
	// API checks every request against Flight Control 1.4.1's roles for
	// the token's groups (authz.go), answering 403 "Forbidden" as Flight
	// Control does. With nil Groups the issuer mints the token "idt", which
	// may do everything while Groups stays nil; a token minted while Groups
	// was nil (idt) is checked against the current Groups.
	Groups []string
	// Tokens counts the tokens the issuer has minted.
	Tokens int
	// tokenGroups holds the groups of each token minted with Groups set.
	tokenGroups map[string][]string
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
		Fleets: map[string]*fleet.Fleet{}, TVs: map[string][]fleet.TemplateVersion{},
		RSs: map[string]*fleet.ResourceSync{}, Repos: map[string]*fleet.Repository{}, CSRs: map[string]map[string]any{}, Approvals: map[string]fleet.Approval{},
		Rendered: map[string]json.RawMessage{}, Decommissions: map[string]string{}, tokenGroups: map[string][]string{},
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

// AddFleet adds a fleet with a label selector and an empty template
// (template version v1).
func (s *Server) AddFleet(name string, match map[string]string) {
	f := fleet.Fleet{APIVersion: "v1beta1", Kind: "Fleet"}
	f.Metadata.Name = name
	f.Spec.Selector = &fleet.LabelSelector{MatchLabels: match}
	f.Spec.Template.Spec = map[string]any{}
	s.PutFleet(f)
}

// PutFleet stores f as is (owner, annotations and status included) and
// records a template version for its current template unless the
// templateVersion annotation names one already stored.
func (s *Server) PutFleet(f fleet.Fleet) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if f.Metadata.Generation == 0 {
		f.Metadata.Generation = 1
	}
	if f.Metadata.ResourceVersion == "" {
		f.Metadata.ResourceVersion = "1"
	}
	if f.Metadata.Annotations == nil {
		f.Metadata.Annotations = map[string]string{}
	}
	if f.Status == nil {
		f.Status = &fleet.FleetStatus{Conditions: []fleet.Condition{}}
	}
	cp := f
	s.Fleets[f.Metadata.Name] = &cp
	if tv := f.Metadata.Annotations[fleet.AnnotationTemplateVersion]; tv != "" && s.tv(f.Metadata.Name, tv) != nil {
		return
	}
	s.newTV(&cp)
}

// SetDeviceOwner sets a device's owner and annotations.
func (s *Server) SetDeviceOwner(name, owner string, annotations map[string]string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	d := s.Devices[name]
	d.Metadata.Owner, d.Metadata.Annotations = owner, annotations
}

func (s *Server) tv(fleetName, name string) *fleet.TemplateVersion {
	for i, tv := range s.TVs[fleetName] {
		if tv.Metadata.Name == name {
			return &s.TVs[fleetName][i]
		}
	}
	return nil
}

// newTV freezes f's template as version v<generation>, like flightctl's
// fleet validation task, and points the templateVersion annotation at it.
func (s *Server) newTV(f *fleet.Fleet) {
	name := "v" + strconv.FormatInt(f.Metadata.Generation, 10)
	b, _ := json.Marshal(f.Spec.Template.Spec)
	st := map[string]any{}
	_ = json.Unmarshal(b, &st)
	st["conditions"] = []any{}
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(f.Metadata.Generation) * time.Minute)
	tv := fleet.TemplateVersion{APIVersion: "v1beta1", Kind: "TemplateVersion", Status: st}
	tv.Metadata.Name, tv.Metadata.CreationTimestamp, tv.Metadata.Owner = name, &created, "Fleet/"+f.Metadata.Name
	tv.Spec.Fleet = f.Metadata.Name
	s.TVs[f.Metadata.Name] = append(s.TVs[f.Metadata.Name], tv)
	f.Metadata.Annotations[fleet.AnnotationTemplateVersion] = name
}

// AddResourceSync adds a resource sync and its git repository.
func (s *Server) AddResourceSync(name, repo, url, path string, synced bool) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	r := &fleet.Repository{APIVersion: "v1beta1", Kind: "Repository"}
	r.Metadata.Name, r.Spec.Type, r.Spec.URL = repo, "git", url
	r.Status = &struct {
		Conditions []fleet.Condition `json:"conditions"`
	}{Conditions: []fleet.Condition{{Type: "Accessible", Status: "True"}}}
	s.Repos[repo] = r
	rs := &fleet.ResourceSync{APIVersion: "v1beta1", Kind: "ResourceSync"}
	rs.Metadata.Name = name
	rs.Spec.Repository, rs.Spec.TargetRevision, rs.Spec.Path = repo, "main", path
	st := map[bool]string{true: "True", false: "False"}[synced]
	rs.Status = &struct {
		ObservedCommit     string            `json:"observedCommit,omitempty"`
		ObservedGeneration int64             `json:"observedGeneration,omitempty"`
		Conditions         []fleet.Condition `json:"conditions"`
	}{ObservedCommit: "0123abc", Conditions: []fleet.Condition{{Type: "Synced", Status: st}}}
	s.RSs[name] = rs
}

// ownerConflict is flightctl's ErrUpdatingResourceWithOwnerNotAllowed.
const ownerConflict = "updating the resource is not allowed because it has an owner"

func (s *Server) writeFleet(w http.ResponseWriter, r *http.Request, name string) {
	var in fleet.Fleet
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		write(w, 400, map[string]any{"message": err.Error()})
		return
	}
	if r.Method == http.MethodPost {
		name = in.Metadata.Name
		if _, ok := s.Fleets[name]; ok {
			write(w, 409, map[string]any{"message": "object already exists"})
			return
		}
		f := &fleet.Fleet{APIVersion: "v1beta1", Kind: "Fleet", Spec: in.Spec}
		f.Metadata = fleet.Meta{Name: name, Labels: in.Metadata.Labels, Generation: 1, ResourceVersion: "1", Annotations: map[string]string{}}
		f.Status = &fleet.FleetStatus{Conditions: []fleet.Condition{}}
		s.Fleets[name] = f
		s.newTV(f)
		write(w, 201, f)
		return
	}
	if in.Metadata.Name != name {
		write(w, 400, map[string]any{"message": "resource name specified in metadata does not match name in path"})
		return
	}
	cur, ok := s.Fleets[name]
	if !ok {
		write(w, 404, map[string]any{"message": "not found"})
		return
	}
	if in.Metadata.ResourceVersion != "" && in.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
		write(w, 409, map[string]any{"message": "the object has been modified"})
		return
	}
	same := func(a, b any) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	}
	if cur.Metadata.Owner != "" && (!same(cur.Spec, in.Spec) || !same(cur.Metadata.Labels, in.Metadata.Labels)) {
		write(w, 409, map[string]any{"message": ownerConflict})
		return
	}
	tmplChanged := !same(cur.Spec.Template, in.Spec.Template)
	if !same(cur.Spec, in.Spec) {
		cur.Metadata.Generation++
	}
	cur.Spec = in.Spec
	if in.Metadata.Labels != nil {
		cur.Metadata.Labels = in.Metadata.Labels
	}
	rv, _ := strconv.Atoi(cur.Metadata.ResourceVersion)
	cur.Metadata.ResourceVersion = strconv.Itoa(rv + 1)
	if tmplChanged {
		s.newTV(cur)
	}
	write(w, 200, cur)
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
		s.Mu.Lock()
		fail := s.FailToken
		s.Mu.Unlock()
		if fail {
			write(w, 500, map[string]any{"error": "server_error"})
			return
		}
		write(w, 200, map[string]any{"access_token": "at", "id_token": s.mint(), "token_type": "bearer", "expires_in": 3600})
		return
	}
	if code := s.authorize(r); code != http.StatusOK {
		msg := map[int]string{http.StatusUnauthorized: "unauthorized", http.StatusForbidden: "Forbidden"}[code]
		write(w, code, map[string]any{"code": code, "message": msg})
		return
	}
	if strings.HasPrefix(p, "/ws/v1/devices/") && strings.HasSuffix(p, "/console") {
		s.serveConsole(w, r, strings.TrimSuffix(strings.TrimPrefix(p, "/ws/v1/devices/"), "/console"))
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
		// Flight Control 1.4.1 acts only on approved: true, and answers
		// with the approval the request already has.
		if !a.Approved {
			write(w, 200, e.Status.Approval)
			return
		}
		now := time.Now().UTC()
		st := &fleet.ApprovalStatus{Approved: a.Approved, Labels: a.Labels, ApprovedBy: "booty", ApprovedAt: &now}
		e.Status.Approval = st
		write(w, 200, st)
	case parts[0] == "enrollmentrequests" && len(parts) == 3 && parts[2] == "status" && r.Method == http.MethodPut:
		e, ok := s.ERs[parts[1]]
		if !ok {
			notFound(w)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if err := validERStatus(b, parts[1]); err != nil {
			write(w, 400, map[string]any{"code": 400, "message": err.Error()})
			return
		}
		var body fleet.EnrollmentRequest
		_ = json.Unmarshal(b, &body)
		e.Status = body.Status
		write(w, 200, e)
	case parts[0] == "devices" && len(parts) == 1 && get:
		out := []fleet.Device{}
		for _, d := range items(s.Devices) {
			if fs := r.URL.Query().Get("fieldSelector"); strings.Contains(fs, "metadata.owner=") {
				_, owner, _ := strings.Cut(fs, "metadata.owner=")
				owner, _, _ = strings.Cut(owner, ",")
				if d.Metadata.Owner != owner {
					continue
				}
			}
			if sel := r.URL.Query().Get("labelSelector"); sel != "" {
				k, v, _ := strings.Cut(sel, "=")
				if d.Metadata.Labels[k] != v {
					continue
				}
			}
			out = append(out, d)
		}
		write(w, 200, map[string]any{"items": out, "metadata": map[string]any{}})
	case parts[0] == "deviceactions" && len(parts) == 2 && parts[1] == "resume" && r.Method == http.MethodPost:
		var body struct {
			FieldSelector string `json:"fieldSelector"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := 0
		if name, ok := strings.CutPrefix(body.FieldSelector, "metadata.name="); ok {
			if d, ok := s.Devices[name]; ok && d.Metadata.Annotations[fleet.AnnotationConflictPaused] == "true" {
				delete(d.Metadata.Annotations, fleet.AnnotationConflictPaused)
				n = 1
			}
		}
		write(w, 200, map[string]int{"resumedDevices": n})
	case parts[0] == "devices" && len(parts) == 3 && parts[2] == "decommission" && r.Method == http.MethodPut:
		d, ok := s.Devices[parts[1]]
		if !ok {
			notFound(w)
			return
		}
		var body struct {
			Target string `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !fleet.ValidDecommissionTarget(body.Target) {
			write(w, 400, map[string]any{"message": "invalid target"})
			return
		}
		s.Decommissions[parts[1]] = body.Target
		write(w, 200, d)
	case parts[0] == "devices" && len(parts) == 3 && parts[2] == "rendered" && get:
		d, ok := s.Devices[parts[1]]
		if !ok {
			notFound(w)
			return
		}
		out := *d
		if spec, ok := s.Rendered[parts[1]]; ok {
			out.Spec = spec
		}
		write(w, 200, out)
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
	case parts[0] == "fleets" && len(parts) == 1 && r.Method == http.MethodPost:
		s.writeFleet(w, r, "")
	case parts[0] == "fleets" && len(parts) == 2 && r.Method == http.MethodPut:
		s.writeFleet(w, r, parts[1])
	case parts[0] == "fleets" && len(parts) == 2 && r.Method == http.MethodDelete:
		f, ok := s.Fleets[parts[1]]
		if ok && f.Metadata.Owner != "" {
			write(w, 409, map[string]any{"message": "deleting the resource is not allowed because it has an owner"})
			return
		}
		delete(s.Fleets, parts[1])
		delete(s.TVs, parts[1])
		write(w, 200, map[string]any{"status": "Success"})
	case parts[0] == "fleets" && len(parts) == 3 && parts[2] == "templateversions" && get:
		write(w, 200, map[string]any{"items": append([]fleet.TemplateVersion{}, s.TVs[parts[1]]...), "metadata": map[string]any{}})
	case parts[0] == "fleets" && len(parts) == 4 && parts[2] == "templateversions" && get:
		if tv := s.tv(parts[1], parts[3]); tv != nil {
			write(w, 200, tv)
			return
		}
		notFound(w)
	case parts[0] == "resourcesyncs" && len(parts) == 1 && get:
		write(w, 200, map[string]any{"items": items(s.RSs), "metadata": map[string]any{}})
	case parts[0] == "resourcesyncs" && len(parts) == 2 && get:
		if rs, ok := s.RSs[parts[1]]; ok {
			write(w, 200, rs)
			return
		}
		notFound(w)
	case parts[0] == "repositories" && len(parts) == 1 && get:
		write(w, 200, map[string]any{"items": items(s.Repos), "metadata": map[string]any{}})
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
		ca := s.EnrollmentCA
		if ca == nil {
			ca = s.CAPEM()
		}
		write(w, 200, map[string]any{"enrollment-service": map[string]any{
			"service":                map[string]string{"server": "https://agent-api.fleet.home.lan", "certificate-authority-data": base64.StdEncoding.EncodeToString(ca)},
			"authentication":         map[string]string{"client-certificate-data": "", "client-key-data": ""},
			"enrollment-ui-endpoint": "https://ui.fleet.home.lan",
		}})
	default:
		notFound(w)
	}
}

// mint issues a token: "idt" while Groups is nil, else a new token
// bound to the current Groups.
func (s *Server) mint() string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Tokens++
	if s.Groups == nil {
		return "idt"
	}
	tok := "idt-" + strconv.Itoa(s.Tokens)
	s.tokenGroups[tok] = append([]string{}, s.Groups...)
	return tok
}

// authorize is 401 for an unknown token, 403 when the token's groups lack
// the role r needs, else 200.
func (s *Server) authorize(r *http.Request) int {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.Mu.Lock()
	groups, ok := s.tokenGroups[tok]
	if tok == "idt" {
		groups, ok = s.Groups, true
	}
	s.Mu.Unlock()
	if tok == "idt" && groups == nil {
		return http.StatusOK
	}
	if !ok {
		return http.StatusUnauthorized
	}
	if res, verb := permission(r); res != "" && !allowed(groups, res, verb) {
		return http.StatusForbidden
	}
	return http.StatusOK
}

// validERStatus checks a PUT /enrollmentrequests/<name>/status body as
// Flight Control 1.4.1 does: a whole EnrollmentRequest (its store picks
// the row by metadata.name), whose conditions carry every field the
// openapi requires.
func validERStatus(raw []byte, name string) error {
	var er struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec *struct {
			CSR string `json:"csr"`
		} `json:"spec"`
		Status *struct {
			Conditions []map[string]any `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &er); err != nil {
		return err
	}
	switch {
	case er.APIVersion == "" || er.Kind != "EnrollmentRequest":
		return errors.New("apiVersion and kind EnrollmentRequest are required")
	case er.Metadata.Name != name:
		return fmt.Errorf("metadata.name %q is not %q", er.Metadata.Name, name)
	case er.Spec == nil || er.Spec.CSR == "":
		return errors.New("spec.csr is required")
	case er.Status == nil || er.Status.Conditions == nil:
		return errors.New("status.conditions is required")
	}
	for _, c := range er.Status.Conditions {
		for _, k := range []string{"type", "status", "lastTransitionTime", "reason", "message"} {
			if v, _ := c[k].(string); v == "" {
				return fmt.Errorf("condition %v lacks %s", c["type"], k)
			}
		}
		if st := c["status"]; st != "True" && st != "False" && st != "Unknown" {
			return fmt.Errorf("condition %v has status %v", c["type"], st)
		}
	}
	return nil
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
