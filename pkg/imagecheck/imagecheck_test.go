package imagecheck

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKey(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestPolicyValidate(t *testing.T) {
	key := testKey(t)
	for _, tc := range []struct {
		p  Policy
		ok bool
	}{
		{Policy{}, true},
		{Policy{SeverityThreshold: "high"}, true},
		{Policy{SeverityThreshold: "NONE"}, true},
		{Policy{SeverityThreshold: "severe"}, false},
		{Policy{PublicKeys: []string{key}}, true},
		{Policy{PublicKeys: []string{"nope"}}, false},
		{Policy{PublicKeys: []string{key, key, key, key, key}}, false},
		{Policy{KeylessIdentity: "^https://github.com/ublue-os/", KeylessIssuer: "https://token.actions.githubusercontent.com"}, true},
		{Policy{KeylessIdentity: "^x"}, false},
		{Policy{KeylessIdentity: "(", KeylessIssuer: "https://x"}, false},
		{Policy{KeylessIdentity: "x", KeylessIssuer: "http://x"}, false},
	} {
		if err := tc.p.Validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: err=%v want ok=%v", tc.p, err, tc.ok)
		}
	}
}

func TestEvaluate(t *testing.T) {
	v := VulnSummary{Counts: map[string]int{"CRITICAL": 1, "HIGH": 2, "UNKNOWN": 5}}
	if d := Evaluate(Policy{}, v, SignatureResult{}); !d.Blocked || !strings.Contains(d.Reasons[0], "1 vulnerabilities at or above CRITICAL") {
		t.Errorf("critical not blocked: %+v", d)
	}
	if d := Evaluate(Policy{SeverityThreshold: "HIGH"}, v, SignatureResult{}); !strings.Contains(d.Reasons[0], "3 vulnerabilities") {
		t.Errorf("HIGH threshold: %+v", d)
	}
	if d := Evaluate(Policy{SeverityThreshold: "NONE"}, v, SignatureResult{}); d.Blocked || len(d.Warnings) != 1 {
		t.Errorf("NONE + no signer: %+v", d)
	}
	keyed := Policy{SeverityThreshold: "NONE", PublicKeys: []string{"k"}}
	if d := Evaluate(keyed, v, SignatureResult{Checked: true, Detail: "no signatures found"}); !d.Blocked || !strings.Contains(d.Reasons[0], "no signatures found") {
		t.Errorf("bad signature not blocked: %+v", d)
	}
	if d := Evaluate(keyed, v, SignatureResult{Checked: true, Verified: true}); d.Blocked {
		t.Errorf("verified blocked: %+v", d)
	}
}

const trivyFixture = `2026-12-01T10:00:00Z	WARN	some log line
{
  "SchemaVersion": 2,
  "ArtifactName": "ghcr.io/ublue-os/bluefin:stable",
  "Metadata": {"RepoDigests": ["ghcr.io/ublue-os/bluefin@sha256:abc"]},
  "Results": [
    {"Target": "fedora 43", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-1", "PkgName": "openssl", "InstalledVersion": "3.0", "FixedVersion": "3.1", "Severity": "CRITICAL", "Title": "bad"},
      {"VulnerabilityID": "CVE-2", "PkgName": "glibc", "InstalledVersion": "2.40", "Severity": "LOW"},
      {"VulnerabilityID": "CVE-1", "PkgName": "openssl", "InstalledVersion": "3.0", "FixedVersion": "3.1", "Severity": "CRITICAL"}
    ]},
    {"Target": "usr/bin/x", "Vulnerabilities": [
      {"VulnerabilityID": "GHSA-3", "PkgName": "golang.org/x/net", "InstalledVersion": "0.1", "Severity": "HIGH"},
      {"VulnerabilityID": "CVE-4", "PkgName": "y", "InstalledVersion": "1", "Severity": "weird"}
    ]}
  ]
}`

func TestParseTrivy(t *testing.T) {
	s, err := ParseTrivy([]byte(trivyFixture))
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 4 || s.Counts["CRITICAL"] != 1 || s.Counts["HIGH"] != 1 || s.Counts["LOW"] != 1 || s.Counts["UNKNOWN"] != 1 {
		t.Errorf("counts %+v total %d", s.Counts, s.Total)
	}
	if s.Top[0].ID != "CVE-1" || s.Top[1].ID != "GHSA-3" || s.Digest != "ghcr.io/ublue-os/bluefin@sha256:abc" {
		t.Errorf("order/digest: %+v %s", s.Top, s.Digest)
	}
	if _, err := ParseTrivy([]byte("FATAL unable to pull")); err == nil || !strings.Contains(err.Error(), "unable to pull") {
		t.Errorf("garbage: %v", err)
	}
}

func TestParseCosign(t *testing.T) {
	out := "\nVerification for ghcr.io/x --\nThe following checks were performed\n" +
		`[{"critical":{},"optional":{"Subject":"https://github.com/ublue-os/bluefin/.github/workflows/build.yml@refs/heads/main"}}]` + "\n"
	ok, subj, _ := ParseCosign([]byte(out), 0)
	if !ok || !strings.Contains(subj, "ublue-os") {
		t.Errorf("verified: %v %q", ok, subj)
	}
	if ok, _, d := ParseCosign([]byte("Error: no matching signatures"), 1); ok || !strings.Contains(d, "no matching") {
		t.Errorf("failed: %v %q", ok, d)
	}
	if ok, _, _ := ParseCosign([]byte("nothing"), 0); ok {
		t.Error("exit 0 without payload verified")
	}
}

func TestPodManifest(t *testing.T) {
	p := Policy{IgnoreUnfixed: true, PublicKeys: []string{"PEMKEY"}, KeylessIdentity: "^id$", KeylessIssuer: "https://iss"}
	b, err := PodManifest("n", "trivy", "quay.io/x:1", TrivyServerURL, p, DefaultImages())
	if err != nil {
		t.Fatal(err)
	}
	var pod struct {
		Spec struct {
			Containers []struct {
				Name  string   `json:"name"`
				Image string   `json:"image"`
				Args  []string `json:"args"`
				Env   []struct{ Name, Value string }
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(b, &pod); err != nil {
		t.Fatal(err)
	}
	cs := pod.Spec.Containers
	if len(cs) != 3 || cs[0].Name != "trivy" || cs[1].Name != "cosign-key-0" || cs[2].Name != "cosign-keyless" {
		t.Fatalf("containers: %+v", cs)
	}
	if a := strings.Join(cs[0].Args, " "); !strings.Contains(a, "--server "+TrivyServerURL) || !strings.Contains(a, "--ignore-unfixed") || !strings.HasSuffix(a, "quay.io/x:1") {
		t.Errorf("trivy args %s", a)
	}
	if a := strings.Join(cs[2].Args, " "); a != "verify --certificate-identity-regexp ^id$ --certificate-oidc-issuer https://iss quay.io/x:1" {
		t.Errorf("keyless args %s", a)
	}
	found := false
	for _, e := range cs[1].Env {
		found = found || (e.Name == "COSIGN_PUBLIC_KEY" && e.Value == "PEMKEY")
	}
	if !found || !strings.Contains(string(b), `"runAsNonRoot":true`) {
		t.Errorf("key env / security context missing: %s", b)
	}
}

// TestPodManifestExcludedFromBackup pins the label that keeps every scan
// pod and its emptyDir out of Velero backups. Without it, a backup that
// lists a running scan pod backs the emptyDir up, which fails once the pod
// has finished or been deleted (B25).
func TestPodManifestExcludedFromBackup(t *testing.T) {
	p := Policy{PublicKeys: []string{"k"}}
	for _, c := range []struct{ scan, verify bool }{{true, true}, {true, false}, {false, true}} {
		b, err := podManifest("n", Namespace, "quay.io/x:1", TrivyServerURL, p, DefaultImages(), c.scan, c.verify)
		if err != nil {
			t.Fatal(err)
		}
		var pod struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(b, &pod); err != nil {
			t.Fatal(err)
		}
		l := pod.Metadata.Labels
		if l["velero.io/exclude-from-backup"] != "true" || l["booty.dev/imagecheck"] != "true" || l["app.kubernetes.io/managed-by"] != "booty" {
			t.Errorf("scan=%v verify=%v: labels %v", c.scan, c.verify, l)
		}
	}
}

// fakeAPI is a minimal Kubernetes API for the scan pod.
type fakeAPI struct {
	mu       sync.Mutex
	created  []byte
	pods     []string
	deleted  bool
	polls    int
	exit     map[string]int
	logs     map[string]string
	template string
}

func (f *fakeAPI) do(_ context.Context, method, path string, body []byte, _ ...string) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, s string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(s))}, nil
	}
	switch {
	case strings.Contains(path, "/podtemplates/"):
		if f.template == "" {
			return reply(404, "{}")
		}
		return reply(200, f.template)
	case method == http.MethodPost:
		f.created = bytes.Clone(body)
		f.pods = append(f.pods, string(body))
		return reply(201, "{}")
	case method == http.MethodDelete:
		f.deleted = true
		return reply(200, "{}")
	case strings.Contains(path, "/log?container="):
		c := path[strings.Index(path, "container=")+len("container="):]
		return reply(200, f.logs[c])
	default:
		f.polls++
		var cs []map[string]any
		if f.polls > 1 {
			for n, code := range f.exit {
				cs = append(cs, map[string]any{"name": n, "state": map[string]any{"terminated": map[string]any{"exitCode": code}}})
			}
		}
		b, _ := json.Marshal(map[string]any{"status": map[string]any{"phase": "Running", "containerStatuses": cs}})
		return reply(200, string(b))
	}
}

func TestPodRunner(t *testing.T) {
	api := &fakeAPI{
		exit: map[string]int{"trivy": 0, "cosign-key-0": 1, "cosign-keyless": 0},
		logs: map[string]string{
			"trivy":          trivyFixture,
			"cosign-key-0":   "Error: no signatures found",
			"cosign-keyless": `[{"optional":{"Subject":"me"}}]`,
		},
		template: `{"template":{"spec":{"containers":[{"name":"trivy","image":"mirror/trivy:1"},{"name":"cosign","image":"mirror/cosign:2"}]}}}`,
	}
	r := &PodRunner{Do: api.do, Poll: time.Millisecond}
	p := Policy{PublicKeys: []string{"k"}, KeylessIdentity: "me", KeylessIssuer: "https://i"}
	vs, sig, err := r.Run(context.Background(), "quay.io/x:1", p)
	if err != nil {
		t.Fatal(err)
	}
	if vs.Total != 4 || !sig.Verified || sig.Signer != "keyless me (me)" || vs.Digest != "quay.io/x@sha256:abc" {
		t.Errorf("vs=%+v sig=%+v", vs, sig)
	}
	// The tag is scanned first; signatures are verified on the digest the
	// scan resolved, never on the (movable) tag.
	if len(api.pods) != 2 || !api.deleted ||
		!strings.Contains(api.pods[0], "mirror/trivy:1") || strings.Contains(api.pods[0], "cosign") || !strings.Contains(api.pods[0], `"quay.io/x:1"`) ||
		!strings.Contains(api.pods[1], "mirror/cosign:2") || strings.Contains(api.pods[1], "trivy:1") || strings.Contains(api.pods[1], "quay.io/x:1") || !strings.Contains(api.pods[1], `"quay.io/x@sha256:abc"`) {
		t.Errorf("pods: %q", api.pods)
	}

	// A digest reference is checked in one pod.
	api.pods, api.polls = nil, 0
	if vs, _, err := r.Run(context.Background(), "quay.io/x@sha256:def", p); err != nil || len(api.pods) != 1 || vs.Digest != "quay.io/x@sha256:def" {
		t.Errorf("pinned: %v %d %q", err, len(api.pods), vs.Digest)
	}

	// No digest from the scan: refuse rather than verify a tag.
	api.logs["trivy"] = strings.Replace(trivyFixture, "RepoDigests", "NoDigests", 1)
	api.pods, api.polls = nil, 0
	if _, _, err := r.Run(context.Background(), "quay.io/x:1", p); err == nil || !strings.Contains(err.Error(), "no digest") {
		t.Errorf("no digest: %v", err)
	}
	api.logs["trivy"] = trivyFixture

	api.exit["cosign-keyless"] = 1
	api.logs["cosign-keyless"] = "Error: none matched"
	api.polls = 0
	_, sig, _ = r.Run(context.Background(), "quay.io/x:1", p)
	if sig.Verified || !strings.Contains(sig.Detail, "key[0]: Error: no signatures found") || !strings.Contains(sig.Detail, "none matched") {
		t.Errorf("unverified detail: %+v", sig)
	}

	api.exit["trivy"] = 2
	api.logs["trivy"] = "FATAL registry denied"
	api.polls = 0
	if _, _, err := r.Run(context.Background(), "quay.io/x:1", p); err == nil || !strings.Contains(err.Error(), "registry denied") {
		t.Errorf("trivy failure: %v", err)
	}
}

type fakeScanner struct {
	mu    sync.Mutex
	calls int
	gate  chan struct{}
	err   error
}

func (f *fakeScanner) Run(context.Context, string, Policy) (VulnSummary, SignatureResult, error) {
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return VulnSummary{Counts: map[string]int{"HIGH": 1}, Total: 1}, SignatureResult{}, f.err
}

func waitDone(t *testing.T, s *Service, image string, p Policy) Report {
	t.Helper()
	for i := 0; i < 500; i++ {
		if r, ok := s.Get(image, p); ok && r.State != StateRunning {
			return r
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("check did not finish")
	return Report{}
}

func TestService(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sc := &fakeScanner{gate: make(chan struct{})}
	s := &Service{Scanner: sc, Now: func() time.Time { return now }}
	p := Policy{SeverityThreshold: "HIGH"}
	if r := s.Start("img", p, false); r.State != StateRunning {
		t.Fatalf("state %s", r.State)
	}
	if r := s.Start("img", p, true); r.State != StateRunning {
		t.Fatal("force restarted a running check")
	}
	close(sc.gate)
	r := waitDone(t, s, "img", p)
	if !r.Decision.Blocked || r.Passed() {
		t.Errorf("HIGH finding not blocked: %+v", r)
	}
	s.Start("img", p, false)
	if sc.calls != 1 {
		t.Errorf("fresh report not reused: %d calls", sc.calls)
	}
	if _, ok := s.Get("img", Policy{}); ok {
		t.Error("report shared across policies")
	}
	now = now.Add(DefaultTTL + time.Minute)
	if _, ok := s.Get("img", p); ok {
		t.Error("expired report returned")
	}
	sc.err = errors.New("boom")
	s.Start("img", p, false)
	if r := waitDone(t, s, "img", p); r.State != StateError || r.Error != "boom" {
		t.Errorf("error report %+v", r)
	}
	r = s.Start("k", Policy{PublicKeys: []string{"-----BEGIN PUBLIC KEY-----"}}, false)
	if !strings.HasPrefix(r.Policy.PublicKeys[0], "sha256:") {
		t.Errorf("key not redacted: %v", r.Policy.PublicKeys)
	}
}

func TestServiceCapsConcurrentChecks(t *testing.T) {
	sc := &fakeScanner{gate: make(chan struct{})}
	s := &Service{Scanner: sc, MaxRunning: 2}
	p := Policy{}
	for _, img := range []string{"a", "b"} {
		if r := s.Start(img, p, false); r.State != StateRunning {
			t.Fatalf("%s: state %s", img, r.State)
		}
	}
	r := s.Start("c", p, false)
	if r.State != StateError || !strings.Contains(r.Error, "too many image checks") {
		t.Fatalf("third check not refused: %+v", r)
	}
	if _, ok := s.Get("c", p); ok {
		t.Error("refused check was cached")
	}
	close(sc.gate)
	waitDone(t, s, "a", p)
	waitDone(t, s, "b", p)
	if r := s.Start("c", p, false); r.State != StateRunning {
		t.Fatalf("check not started once slots freed: %s", r.State)
	}
}

func TestPin(t *testing.T) {
	for _, c := range [][3]string{
		{"quay.io/x:1", "quay.io/x@sha256:abc", "quay.io/x@sha256:abc"},
		{"localhost:5000/a/b:tag", "mirror/a/b@sha256:abc", "localhost:5000/a/b@sha256:abc"},
		{"localhost:5000/a/b", "x@sha256:abc", "localhost:5000/a/b@sha256:abc"},
		{"quay.io/x:1", "", ""},
		{"quay.io/x:1", "quay.io/x@md5:1", ""},
	} {
		if got := Pin(c[0], c[1]); got != c[2] {
			t.Errorf("Pin(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestAnchorKeylessIdentity(t *testing.T) {
	for in, want := range map[string]string{
		"^id$":                     "^id$",
		"https://github.com/o/r/":  "^(?:https://github.com/o/r/)$",
		"^https://github.com/o/.*": "^https://github.com/o/.*$",
		"a|b":                      "^(?:a|b)$",
	} {
		if got := anchor(in); got != want {
			t.Errorf("anchor(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestServiceKeepsErrorsForErrorTTL checks that a failed check is reused,
// by Start and Get alike, for ErrorTTL instead of being replaced by a new
// running check on every gated write, and that force or the end of
// ErrorTTL runs a new one (F12).
func TestServiceKeepsErrorsForErrorTTL(t *testing.T) {
	const errorTTL = 5 * time.Minute // the default error TTL
	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	sc := &fakeScanner{err: errors.New("registry denied")}
	calls := func() int {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		return sc.calls
	}
	s := &Service{Scanner: sc, Now: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}}
	p := Policy{SeverityThreshold: "HIGH"}
	s.Start("img", p, false)
	if r := waitDone(t, s, "img", p); r.State != StateError || r.Error != "registry denied" {
		t.Fatalf("first check %+v, want an error", r)
	}
	if r := s.Start("img", p, false); r.State != StateError {
		t.Fatalf("Start replaced the failed check: state %s, want %s", r.State, StateError)
	}
	advance(errorTTL - time.Second)
	if r, ok := s.Get("img", p); !ok || r.State != StateError {
		t.Fatalf("Get within ErrorTTL: %+v, %v; want the error report", r, ok)
	}
	if r := s.Start("img", p, false); r.State != StateError {
		t.Fatalf("Start within ErrorTTL: state %s, want %s", r.State, StateError)
	}
	if n := calls(); n != 1 {
		t.Fatalf("scanner ran %d times within ErrorTTL, want 1", n)
	}
	advance(2 * time.Second)
	if r, ok := s.Get("img", p); ok {
		t.Fatalf("Get after ErrorTTL returned %+v; want no report", r)
	}
	if r := s.Start("img", p, false); r.State != StateRunning {
		t.Fatalf("Start after ErrorTTL: state %s, want %s", r.State, StateRunning)
	}
	waitDone(t, s, "img", p)
	if r := s.Start("img", p, true); r.State != StateRunning {
		t.Fatalf("forced Start on a failed check: state %s, want %s", r.State, StateRunning)
	}
	waitDone(t, s, "img", p)
	if n := calls(); n != 3 {
		t.Errorf("scanner ran %d times, want 3", n)
	}
}
