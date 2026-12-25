package fleetlab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

// stuckApp is the flightctl Application a lab node1 showed a minute after
// `bootyctl platform fleet --enable` (trimmed to the fields phase 6 reads):
// the first sync waits for the chart's dry-run hook Job.
const stuckApp = "testdata/flightctl-app-f13.json"

func loadApp(t *testing.T) App {
	t.Helper()
	raw, err := os.ReadFile(stuckApp)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseApp(raw)
	if err != nil {
		t.Fatalf("ParseApp: %v", err)
	}
	return a
}

func TestParseAppStuck(t *testing.T) {
	a := loadApp(t)
	if a.State() != "OutOfSync/Missing" {
		t.Errorf("State = %q, want OutOfSync/Missing", a.State())
	}
	if a.OpPhase != "Running" || !strings.HasPrefix(a.OpMessage, "waiting for completion of hook batch/Job/flightctl-db-migration-1-dryrun") {
		t.Errorf("operation %q: %q", a.OpPhase, a.OpMessage)
	}
	if want := time.Date(2026, 12, 24, 13, 40, 17, 0, time.UTC); !a.OpStarted.Equal(want) {
		t.Errorf("OpStarted = %s, want %s", a.OpStarted, want)
	}
	if a.OpUser != "" || a.OpStrategy != "" || !a.Requested || !a.Busy() {
		t.Errorf("automated sync: user %q strategy %q requested %t busy %t", a.OpUser, a.OpStrategy, a.Requested, a.Busy())
	}
	var sa *AppResource
	for i, r := range a.Resources {
		if r.Kind == "ServiceAccount" && r.Name == MigrationSA {
			sa = &a.Resources[i]
		}
	}
	if sa == nil || sa.Status != "OutOfSync" || sa.Hook || sa.Namespace != "flightctl" {
		t.Errorf("ServiceAccount %s = %+v", MigrationSA, sa)
	}
	if _, err := ParseApp([]byte("{")); err == nil {
		t.Error("ParseApp accepted broken JSON")
	}
}

func TestParseAppLabSync(t *testing.T) {
	raw := `{"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},
	  "operationState":{"phase":"Succeeded","message":"successfully synced (no more tasks)","startedAt":"2026-12-24T13:41:57Z",
	    "operation":{"initiatedBy":{"username":"booty-lab"},"sync":{"syncStrategy":{"hook":{}}}}}}}`
	a, err := ParseApp([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if a.State() != "Synced/Healthy" || a.OpUser != SyncUser || a.OpStrategy != "hook" || a.Requested || a.Busy() {
		t.Errorf("ParseApp = %+v", a)
	}
	a, err = ParseApp([]byte(`{"status":{"sync":{"status":"Unknown"}}}`))
	if err != nil || a.OpPhase != "" || a.Busy() || !a.OpStarted.IsZero() {
		t.Errorf("ParseApp(no operation) = %+v, %v", a, err)
	}
}

func TestBusy(t *testing.T) {
	for _, c := range []struct {
		a    App
		want bool
	}{
		{App{OpPhase: "Running"}, true},
		{App{OpPhase: "Terminating"}, true},
		{App{OpPhase: "Failed", Requested: true}, true},
		{App{OpPhase: "Failed"}, false},
		{App{OpPhase: "Succeeded"}, false},
		{App{OpPhase: "Error"}, false},
		{App{}, false},
	} {
		if got := c.a.Busy(); got != c.want {
			t.Errorf("%+v.Busy() = %t, want %t", c.a, got, c.want)
		}
	}
}

func TestHookDeadlock(t *testing.T) {
	a := loadApp(t)
	why := HookDeadlock(a)
	for _, s := range []string{"flightctl-db-migration-1-dryrun", "ServiceAccount " + MigrationSA, "PreSync", "first sync"} {
		if !strings.Contains(why, s) {
			t.Errorf("HookDeadlock = %q, want it to name %q", why, s)
		}
	}
	saSynced := loadApp(t)
	for i := range saSynced.Resources {
		if saSynced.Resources[i].Name == MigrationSA {
			saSynced.Resources[i].Status = "Synced"
		}
	}
	noSA := loadApp(t)
	noSA.Resources = nil
	otherHook := loadApp(t)
	otherHook.OpMessage = "waiting for completion of hook batch/Job/flightctl-encryption-key-generator-1"
	done := loadApp(t)
	done.OpPhase, done.Requested = "Failed", false
	healthy := App{Sync: "Synced", Health: "Healthy", OpPhase: "Succeeded"}
	for name, a := range map[string]App{"SA synced": saSynced, "no SA": noSA, "other hook": otherHook, "not running": done, "healthy": healthy} {
		if why := HookDeadlock(a); why != "" {
			t.Errorf("HookDeadlock(%s) = %q, want \"\"", name, why)
		}
	}
	again := loadApp(t)
	again.OpMessage = "waiting for completion of hook batch/Job/flightctl-db-migration-12-dryrun and 1 more hooks"
	if why := HookDeadlock(again); !strings.Contains(why, "flightctl-db-migration-12-dryrun") {
		t.Errorf("HookDeadlock(revision 12) = %q", why)
	}
}

func TestSyncPatch(t *testing.T) {
	for _, s := range []string{"apply", "hook"} {
		p, err := SyncPatch(s)
		if err != nil {
			t.Fatalf("SyncPatch(%s): %v", s, err)
		}
		want := `{"operation":{"initiatedBy":{"username":"booty-lab"},"sync":{"prune":true,"syncStrategy":{"` + s + `":{}},"syncOptions":["CreateNamespace=true","ServerSideApply=true"]}}}`
		if p != want {
			t.Errorf("SyncPatch(%s) = %s, want %s", s, p, want)
		}
	}
	if _, err := SyncPatch("force"); err == nil {
		t.Error("SyncPatch accepted strategy force")
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(TerminatePatch), &v); err != nil {
		t.Errorf("TerminatePatch: %v", err)
	}
	if TerminatePatch != `{"status":{"operationState":{"phase":"Terminating"}}}` {
		t.Errorf("TerminatePatch = %s", TerminatePatch)
	}
}

func TestRan(t *testing.T) {
	before := time.Date(2026, 12, 24, 13, 40, 17, 0, time.UTC)
	ok := App{OpPhase: "Succeeded", OpUser: SyncUser, OpStrategy: "apply", OpStarted: before.Add(91 * time.Second)}
	if !ok.Ran("apply", before) {
		t.Errorf("Ran(apply) = false for %+v", ok)
	}
	failed := ok
	failed.OpPhase = "Failed"
	if !failed.Ran("apply", before) {
		t.Error("a failed lab sync has run too")
	}
	for name, a := range map[string]App{
		"running":   {OpPhase: "Running", OpUser: SyncUser, OpStrategy: "apply", OpStarted: ok.OpStarted},
		"requested": {OpPhase: "Succeeded", Requested: true, OpUser: SyncUser, OpStrategy: "apply", OpStarted: ok.OpStarted},
		"old":       {OpPhase: "Failed", OpStarted: before},
		"automated": {OpPhase: "Succeeded", OpStrategy: "apply", OpStarted: ok.OpStarted},
		"strategy":  {OpPhase: "Succeeded", OpUser: SyncUser, OpStrategy: "hook", OpStarted: ok.OpStarted},
		"same time": {OpPhase: "Succeeded", OpUser: SyncUser, OpStrategy: "apply", OpStarted: before},
	} {
		if a.Ran("apply", before) {
			t.Errorf("Ran(apply) = true for %s: %+v", name, a)
		}
	}
}

// testCert is a self-signed CA certificate in PEM, as cert-manager stores
// in a Secret's tls.crt.
func testCert(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestCABundle(t *testing.T) {
	ca, signer := testCert(t, "flightctl-ca"), testCert(t, "flightctl-client-signer-ca")
	enc := base64.StdEncoding.EncodeToString
	m, err := CABundle("flightctl", enc(ca), enc(signer)+"\n")
	if err != nil {
		t.Fatalf("CABundle: %v", err)
	}
	var s struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name        string            `json:"name"`
			Namespace   string            `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(m, &s); err != nil {
		t.Fatalf("CABundle manifest: %v\n%s", err, m)
	}
	if s.APIVersion != "v1" || s.Kind != "Secret" || s.Metadata.Name != CABundleSecret || s.Metadata.Namespace != "flightctl" || len(s.Data) != 1 {
		t.Errorf("CABundle manifest = %s", m)
	}
	if len(s.Metadata.Annotations) == 0 {
		t.Error("the Secret does not say the lab made it")
	}
	got, err := base64.StdEncoding.DecodeString(s.Data["ca-bundle.crt"])
	if err != nil {
		t.Fatal(err)
	}
	// The chart's hook: printf "%s\n%s" "$(… flightctl-ca)" "$(… client-signer-ca)";
	// command substitution drops the certificates' last newline.
	want := strings.TrimRight(string(ca), "\n") + "\n" + strings.TrimRight(string(signer), "\n")
	if string(got) != want {
		t.Errorf("ca-bundle.crt =\n%s\nwant\n%s", got, want)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("x")})
	for name, in := range map[string][2]string{
		"empty":      {"", enc(signer)},
		"not base64": {"!!", enc(signer)},
		"not PEM":    {enc(ca), enc([]byte("hello"))},
		"key":        {enc(ca), enc(key)},
	} {
		if _, err := CABundle("flightctl", in[0], in[1]); err == nil {
			t.Errorf("CABundle(%s) succeeded", name)
		}
	}
}
