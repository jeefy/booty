package k0s

import (
	"context"
	"testing"
)

func TestParseChecksum(t *testing.T) {
	sum := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	body := []byte("bbbb  k0s-v1.2.3+k0s.0-amd64\n" + sum + "  k0s-v1.2.3+k0s.0-arm64\n")
	if got := ParseChecksum(body, "v1.2.3+k0s.0", "aarch64"); got != sum {
		t.Fatalf("arm64 = %q", got)
	}
	if got := ParseChecksum(body, "v1.2.3+k0s.0", "amd64"); got != "" {
		t.Fatalf("short hash accepted: %q", got)
	}
}

func TestResolveSHA256Pinned(t *testing.T) {
	got, err := ResolveSHA256(context.Background(), nil, DefaultVersion, "amd64")
	if err != nil || got != DefaultSHA256 {
		t.Fatalf("pinned = %q, %v", got, err)
	}
}
