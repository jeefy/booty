package imagelab

import (
	"reflect"
	"testing"

	"github.com/jeefy/booty/pkg/imagecheck"
)

func TestCosignArgs(t *testing.T) {
	got := CosignArgs("/tmp/k", "cosign@sha256:x", "host", "sign", "--key", CosignKey, "--yes", "ttl.sh/a@sha256:b")
	want := []string{"run", "--rm", "--network=host", "--user", "0:0", "-v", "/tmp/k:/w:Z", "-w", "/w",
		"-e", "COSIGN_PASSWORD", "cosign@sha256:x", "sign", "--key", "cosign.key", "--yes", "ttl.sh/a@sha256:b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CosignArgs = %q, want %q", got, want)
	}
}

func TestKeyFingerprint(t *testing.T) {
	pub := readFixture(t, CosignPub)
	if err := (imagecheck.Policy{PublicKeys: []string{pub}}).Validate(); err != nil {
		t.Fatalf("Booty rejects the fixture key: %v", err)
	}
	const want = "sha256:ca0ffbadd80eead8"
	if got := KeyFingerprint([]byte(pub)); got != want {
		t.Errorf("KeyFingerprint = %q, want %q", got, want)
	}
	if got := KeyFingerprint([]byte("\n" + pub + "\n\n")); got != want {
		t.Errorf("KeyFingerprint with extra whitespace = %q, want %q", got, want)
	}
}
