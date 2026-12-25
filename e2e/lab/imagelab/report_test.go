package imagelab

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/imagecheck"
)

const testFP = "sha256:ca0ffbadd80eead8"

var testRefs = NewRefs(testID)

func fixtureReport(t *testing.T, name string) imagecheck.Report {
	t.Helper()
	r, err := ParseImageCheck(readFixture(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseImageCheckFixtures(t *testing.T) {
	for _, name := range []string{"image-check-signed.json", "image-check-unsigned.json", "image-check-vuln.json"} {
		raw := readFixture(t, name)
		r, err := ParseImageCheck(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := json.Marshal(Check{Enabled: true, Report: &r})
		if err != nil {
			t.Fatal(err)
		}
		jsonEqual(t, b, []byte(raw))
	}
}

func TestParseImageCheckRejects(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"unknown field", `{"enabled":true,"report":{"image":"x","state":"done","startedAt":"2026-12-21T19:00:00Z","policy":{},"vulnerabilities":{"counts":{},"total":0},"signature":{"checked":false,"verified":false},"decision":{"blocked":false},"score":1}}`, `unknown field "score"`},
		{"checks off", `{"enabled":false}`, "image checks are off"},
		{"no report", `{"enabled":true}`, "no report"},
		{"not json", "image check x: done", "invalid character"},
	} {
		if _, err := ParseImageCheck(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ParseImageCheck error %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestCheckSigned(t *testing.T) {
	r := fixtureReport(t, "image-check-signed.json")
	pinned := Pinned(testRefs.Signed, signedDigest)
	if err := CheckSigned(r, testRefs.Signed, pinned, testFP); err != nil {
		t.Fatal(err)
	}
	bad := r
	bad.Signature.Verified = false
	bad.Policy.PublicKeys = []string{"sha256:0000000000000000"}
	err := CheckSigned(bad, testRefs.Signed, pinned, testFP)
	for _, want := range []string{"want verified by key[0]", "publicKeys [" + testFP + "] only"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckSigned(bad) = %v, want %q", err, want)
		}
	}
	if err := CheckSigned(r, testRefs.Signed, Pinned(testRefs.Signed, unsignedDigest), testFP); err == nil ||
		!strings.Contains(err.Error(), "pinnedImage") {
		t.Errorf("CheckSigned with another pin = %v", err)
	}
}

func TestCheckUnsigned(t *testing.T) {
	r := fixtureReport(t, "image-check-unsigned.json")
	pinned := Pinned(testRefs.Unsigned, unsignedDigest)
	if err := CheckUnsigned(r, testRefs.Unsigned, pinned, testFP); err != nil {
		t.Fatal(err)
	}
	bad := r
	bad.Decision.Reasons = append([]string{VulnReason(1)}, r.Decision.Reasons...)
	if err := CheckUnsigned(bad, testRefs.Unsigned, pinned, testFP); err == nil || !strings.Contains(err.Error(), "one reason") {
		t.Errorf("CheckUnsigned with two reasons = %v", err)
	}
	if err := CheckUnsigned(r, testRefs.Signed, pinned, testFP); err == nil || !strings.Contains(err.Error(), "report is for") {
		t.Errorf("CheckUnsigned for another image = %v", err)
	}
}

func TestCheckVulnerable(t *testing.T) {
	r := fixtureReport(t, "image-check-vuln.json")
	pinned := Pinned(testRefs.Vuln, VulnSourceDigest)
	n, err := CheckVulnerable(r, testRefs.Vuln, pinned, testFP)
	if err != nil || n != 3 {
		t.Fatalf("CheckVulnerable = %d, %v; want 3, nil", n, err)
	}
	bad := r
	bad.Vulnerabilities.Top = r.Vulnerabilities.Top[1:]
	bad.Decision.Reasons = []string{VulnReason(2)}
	_, err = CheckVulnerable(bad, testRefs.Vuln, pinned, testFP)
	for _, want := range []string{VulnCVEs[0] + " is not among", `want blocked with reasons ["3 vulnerabilities at or above CRITICAL"]`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckVulnerable(bad) = %v, want %q", err, want)
		}
	}
	none := r
	none.Vulnerabilities.Counts = map[string]int{"HIGH": 2}
	if _, err := CheckVulnerable(none, testRefs.Vuln, pinned, testFP); err == nil || !strings.Contains(err.Error(), "no CRITICAL findings") {
		t.Errorf("CheckVulnerable without CRITICAL findings = %v", err)
	}
}

func TestParseTrivyDB(t *testing.T) {
	m, err := ParseTrivyDB(readFixture(t, "trivy-db-metadata.json"))
	if err != nil || m.Version != 2 || m.DownloadedAt.IsZero() {
		t.Fatalf("ParseTrivyDB = %+v, %v", m, err)
	}
	for _, in := range []string{`{"Version":2,"UpdatedAt":"2026-12-21T18:52:31Z"}`, `{}`, `cat: can't open`} {
		if _, err := ParseTrivyDB(in); err == nil {
			t.Errorf("ParseTrivyDB(%q) accepted", in)
		}
	}
}
