package fleet_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/fleet/fleettest"
)

func newClient(t *testing.T) (*fleet.Client, *fleettest.Server) {
	t.Helper()
	fk := fleettest.New()
	t.Cleanup(fk.Close)
	c, err := fleet.New(fk.Config())
	if err != nil {
		t.Fatal(err)
	}
	return c, fk
}

func TestEnrollmentRequestsListApproveDeny(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	now := time.Now()
	fk.AddER("old", nil, now.Add(-time.Hour))
	fk.AddER("new", map[string]string{"hw": "x"}, now)
	fk.AddER("gone", nil, now.Add(-2*time.Hour))

	all, err := c.ListEnrollmentRequests(ctx, "")
	if err != nil || len(all) != 3 || all[0].Metadata.Name != "new" {
		t.Fatalf("list %+v %v", all, err)
	}
	if _, err := c.ApproveEnrollmentRequest(ctx, "old", fleet.Approval{Approved: true, Labels: map[string]string{"ring": "canary"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApproveEnrollmentRequest(ctx, "gone", fleet.Approval{Approved: false}); err != nil {
		t.Fatal(err)
	}
	e, err := c.GetEnrollmentRequest(ctx, "gone")
	if err != nil {
		t.Fatal(err)
	}
	if e.State() != "Pending" {
		t.Fatalf("approved: false made gone %s; Flight Control 1.4.1 ignores it", e.State())
	}
	denied, err := c.DenyEnrollmentRequest(ctx, "gone", "denied by admin via Booty", now)
	if err != nil || denied.State() != "Denied" {
		t.Fatalf("deny gone: %+v %v", denied, err)
	}
	pending, _ := c.ListEnrollmentRequests(ctx, "Pending")
	if len(pending) != 1 || pending[0].Metadata.Name != "new" {
		t.Fatalf("pending %+v", pending)
	}
	e, err = c.GetEnrollmentRequest(ctx, "gone")
	if err != nil || e.State() != "Denied" {
		t.Fatalf("gone %v %v", e, err)
	}
	cd := e.Status.Conditions[len(e.Status.Conditions)-1]
	if cd.LastTransitionTime == nil {
		t.Fatal("Denied condition has no lastTransitionTime")
	}
	if cd.Reason != "DeniedByBooty" || cd.Message != "denied by admin via Booty" || !cd.LastTransitionTime.Equal(now.Truncate(time.Second)) {
		t.Fatalf("Denied condition %+v", cd)
	}
	if _, err := c.DenyEnrollmentRequest(ctx, "gone", "again", now); err != nil {
		t.Fatal(err)
	}
	if e, err = c.GetEnrollmentRequest(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if len(e.Status.Conditions) != 1 || e.Status.Conditions[0].Message != "again" {
		t.Fatalf("a second deny added a condition: %+v", e.Status.Conditions)
	}
	if fk.Approvals["old"].Labels["ring"] != "canary" {
		t.Fatalf("approval body %+v", fk.Approvals)
	}
	if _, err := c.GetEnrollmentRequest(ctx, "missing"); !fleet.IsNotFound(err) {
		t.Fatalf("want 404, got %v", err)
	}
	if _, err := c.GetEnrollmentRequest(ctx, "../devices"); err == nil {
		t.Fatal("accepted a path in a name")
	}
}

func TestDevicesLabelsFleetsEvents(t *testing.T) {
	c, fk := newClient(t)
	ctx := context.Background()
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	fk.AddDevice("b", map[string]string{"ring": "stable"}, "Online", seen)
	fk.AddDevice("a", map[string]string{"ring": "canary"}, "Degraded", seen)
	fk.AddFleet("bluefin", map[string]string{"fleet": "bluefin"})
	fk.Events = []fleet.Event{
		{Reason: "DeviceConnected", InvolvedObject: struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		}{"Device", "a"}},
		{Reason: "ResourceUpdated", InvolvedObject: struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		}{"Fleet", "bluefin"}},
	}

	ds, err := c.ListDevices(ctx, fleet.DeviceQuery{})
	if err != nil || len(ds) != 2 || ds[0].Metadata.Name != "a" || ds[0].Status.Summary.Status != "Degraded" {
		t.Fatalf("devices %+v %v", ds, err)
	}
	if !ds[0].Status.LastSeen.Equal(seen) || ds[0].Status.OS.Image == "" {
		t.Fatalf("status %+v", ds[0].Status)
	}
	// The raw status round-trips (fields Booty does not type survive).
	b, _ := json.Marshal(ds[0])
	if !strings.Contains(string(b), `"applicationsSummary"`) {
		t.Fatalf("raw status lost: %s", b)
	}
	ds, _ = c.ListDevices(ctx, fleet.DeviceQuery{LabelSelector: "ring=stable"})
	if len(ds) != 1 || ds[0].Metadata.Name != "b" {
		t.Fatalf("selector %+v", ds)
	}
	d, err := c.SetDeviceLabels(ctx, "a", map[string]string{"ring": "stable", "site": "home"})
	if err != nil || d.Metadata.Labels["site"] != "home" {
		t.Fatalf("labels %+v %v", d, err)
	}
	fl, err := c.ListFleets(ctx)
	if err != nil || len(fl) != 1 || fl[0].Spec.Selector.MatchLabels["fleet"] != "bluefin" {
		t.Fatalf("fleets %+v %v", fl, err)
	}
	ev, err := c.ListEvents(ctx, fleet.EventQuery{Kind: "Device", Name: "a", Since: seen})
	if err != nil || len(ev) != 1 || ev[0].Reason != "DeviceConnected" {
		t.Fatalf("events %+v %v", ev, err)
	}
	last := fk.Requests[len(fk.Requests)-1]
	if !strings.Contains(last, "metadata.creationTimestamp%3E%3D2026-12-01T10") || !strings.Contains(last, "order=desc") {
		t.Fatalf("event query %s", last)
	}
	if _, err := c.ListEvents(ctx, fleet.EventQuery{Name: "a,reason=x"}); err == nil {
		t.Fatal("accepted a selector injection")
	}
}

// F19: the telemetry provider's CA is Flight Control's CA bundle.
func TestEnrollmentCA(t *testing.T) {
	c, fk := newClient(t)
	ca, err := c.EnrollmentCA(context.Background())
	if err != nil || string(ca) != string(fk.CAPEM()) {
		t.Fatalf("EnrollmentCA = %q, %v; want the fake's CA", ca, err)
	}
}

func TestCreateEnrollmentBundle(t *testing.T) {
	c, fk := newClient(t)
	b, err := c.CreateEnrollmentBundle(context.Background(), fleet.BundleOptions{TTL: 24 * time.Hour, Labels: map[string]string{"site": "home"}})
	if err != nil {
		t.Fatal(err)
	}
	csr := fk.CSRs[b.CSRName]
	spec := csr["spec"].(map[string]any)
	if spec["signerName"] != fleet.EnrollmentSigner || spec["expirationSeconds"].(float64) != 86400 {
		t.Fatalf("csr spec %+v", spec)
	}
	var cfg struct {
		ES struct {
			Service struct {
				Server string `yaml:"server"`
				CA     string `yaml:"certificate-authority-data"`
			} `yaml:"service"`
			Auth struct {
				Cert string `yaml:"client-certificate-data"`
				Key  string `yaml:"client-key-data"`
			} `yaml:"authentication"`
		} `yaml:"enrollment-service"`
		Labels map[string]string `yaml:"default-labels"`
	}
	if err := yaml.Unmarshal([]byte(b.ConfigYAML), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.ES.Service.Server != "https://agent-api.fleet.home.lan" || cfg.Labels["site"] != "home" {
		t.Fatalf("config %+v", cfg)
	}
	for name, v := range map[string]string{"ca": cfg.ES.Service.CA, "cert": cfg.ES.Auth.Cert, "key": cfg.ES.Auth.Key} {
		raw, err := base64.StdEncoding.DecodeString(v)
		if blk, _ := pem.Decode(raw); err != nil || blk == nil {
			t.Fatalf("%s is not base64 PEM: %v", name, err)
		}
	}
	if b.ExpiresAt.Before(time.Now()) {
		t.Fatalf("expiry %v", b.ExpiresAt)
	}
	ign, err := b.IgnitionSnippet()
	if err != nil || !strings.Contains(ign, `"/etc/flightctl/config.yaml"`) || !strings.Contains(ign, "flightctl-agent.service") {
		t.Fatalf("ignition %s %v", ign, err)
	}
	if !strings.Contains(b.ShellCommand(), "systemctl enable --now flightctl-agent") {
		t.Fatal(b.ShellCommand())
	}

	if _, err := c.CreateEnrollmentBundle(context.Background(), fleet.BundleOptions{TTL: time.Minute}); err == nil {
		t.Fatal("accepted a 1m TTL")
	}
	fk.DenyCSR = true
	if _, err := c.CreateEnrollmentBundle(context.Background(), fleet.BundleOptions{}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want 403, got %v", err)
	}
}

// A CSR nobody signs times out with a hint that names both roles that may
// sign it.
func TestCreateEnrollmentBundleTimeoutHint(t *testing.T) {
	fk := fleettest.New()
	t.Cleanup(fk.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/certificatesigningrequests") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(api.Close)
	cfg := fk.Config()
	cfg.APIURL, cfg.CAPEM = api.URL, nil
	c, err := fleet.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateEnrollmentBundle(context.Background(), fleet.BundleOptions{PollInterval: time.Millisecond, PollTimeout: 20 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "flightctl-org-admin or flightctl-installer role") {
		t.Fatalf("want a timeout naming both signer roles, got %v", err)
	}
}

// rawERClient returns a client whose API answers GET enrollmentrequests/x
// with get and records the PUT .../status body; the issuer is the fake's.
func rawERClient(t *testing.T, get string) (*fleet.Client, *[]byte) {
	t.Helper()
	fk := fleettest.New()
	t.Cleanup(fk.Close)
	var put []byte
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/enrollmentrequests/x":
			_, _ = io.WriteString(w, get)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/enrollmentrequests/x/status":
			put, _ = io.ReadAll(r.Body)
			_, _ = w.Write(put)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	cfg := fk.Config()
	cfg.APIURL, cfg.CAPEM = api.URL, nil
	c, err := fleet.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, &put
}

func TestDenyEnrollmentRequestKeepsUnknownFields(t *testing.T) {
	c, put := rawERClient(t, `{"apiVersion":"v1beta1","kind":"EnrollmentRequest","metadata":{"name":"x"},"spec":{"csr":"c"},"future":{"a":1},"status":{"later":true,"conditions":[{"type":"Approved","status":"False","reason":"","message":"m","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}`)
	if _, err := c.DenyEnrollmentRequest(context.Background(), "x", "no", time.Now()); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(*put, &got); err != nil {
		t.Fatal(err)
	}
	st, _ := got["status"].(map[string]any)
	conds, _ := st["conditions"].([]any)
	if got["future"] == nil || st["later"] != true || len(conds) != 2 {
		t.Fatalf("PUT body %s", *put)
	}
	first, _ := conds[0].(map[string]any)
	reason, ok := first["reason"]
	if !ok || reason != "" || first["type"] != "Approved" {
		t.Fatalf("PUT body changed the existing condition: %s", *put)
	}
	if last, _ := conds[1].(map[string]any); last["type"] != "Denied" || last["message"] != "no" {
		t.Fatalf("PUT body has no Denied condition: %s", *put)
	}
}

func TestDenyEnrollmentRequestNullBody(t *testing.T) {
	c, put := rawERClient(t, `null`)
	if _, err := c.DenyEnrollmentRequest(context.Background(), "x", "no", time.Now()); err == nil {
		t.Fatal("a null enrollment request gave no error")
	}
	if *put != nil {
		t.Fatalf("a null enrollment request was PUT: %s", *put)
	}
}
