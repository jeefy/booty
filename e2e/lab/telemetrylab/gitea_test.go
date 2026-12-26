package telemetrylab

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestGiteaContentsPath(t *testing.T) {
	for _, tc := range []struct{ repo, file, want string }{
		{"homelab/homelab", "fleet-telemetry/values.yaml", "/api/v1/repos/homelab/homelab/contents/fleet-telemetry/values.yaml"},
		{"homelab/homelab", "/a b/c?.yaml", "/api/v1/repos/homelab/homelab/contents/a%20b/c%3F.yaml"},
	} {
		if got := GiteaContentsPath(tc.repo, tc.file); got != tc.want {
			t.Errorf("GiteaContentsPath(%q, %q) = %q, want %q", tc.repo, tc.file, got, tc.want)
		}
	}
}

func TestGiteaPutBody(t *testing.T) {
	content := []byte("mode: deployment\n")
	raw, err := GiteaPutBody(content, "0123abcd", "main", "test(booty-lab): F18")
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]string
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("GiteaPutBody: %v\n%s", err, raw)
	}
	want := map[string]string{
		"content": base64.StdEncoding.EncodeToString(content),
		"sha":     "0123abcd",
		"branch":  "main",
		"message": "test(booty-lab): F18",
	}
	if len(b) != len(want) {
		t.Errorf("GiteaPutBody = %s, want exactly the keys of %v", raw, want)
	}
	for k, v := range want {
		if b[k] != v {
			t.Errorf("GiteaPutBody %s = %q, want %q", k, b[k], v)
		}
	}
	for _, bad := range [][3]string{{"", "main", "m"}, {"0123abcd", "", "m"}, {"0123abcd", "main", ""}} {
		if _, err := GiteaPutBody(content, bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("GiteaPutBody(sha %q, branch %q, message %q) gave no error", bad[0], bad[1], bad[2])
		}
	}
}
