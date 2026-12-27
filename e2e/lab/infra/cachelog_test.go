package infra

import "testing"

func TestCacheServed(t *testing.T) {
	const log = `10.77.0.1 - - [26/Dec/2026:20:29:22 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "Go-http-client/1.1"
10.77.0.110 - - [26/Dec/2026:20:30:01 +0000] "HEAD /v2/library/busybox/manifests/1.37?ns=docker.io HTTP/1.1" 200 0 "" "containerd/2.3.4"
10.77.0.11 - - [26/Dec/2026:20:30:02 +0000] "HEAD /v2/library/busybox/manifests/1.37?ns=docker.io HTTP/1.1" 200 0 "" "containerd/2.3.4"
10.77.0.12 - - [26/Dec/2026:20:30:03 +0000] "GET /v2/library/busybox/manifests/1.370 HTTP/1.1" 404 0 "" "containerd/2.3.4"
`
	for _, tc := range []struct {
		ip, path string
		want     bool
	}{
		{"10.77.0.11", "/v2/library/busybox/manifests/1.37", true},
		{"10.77.0.1", "/v2/library/busybox/manifests/1.37", false},
		{"10.77.0.12", "/v2/library/busybox/manifests/1.37", false},
		{"10.77.0.11", "/v2/library/alpine/manifests/3", false},
	} {
		if got := CacheServed(log, tc.ip, tc.path); got != tc.want {
			t.Errorf("CacheServed(%s, %s) = %v, want %v", tc.ip, tc.path, got, tc.want)
		}
	}
	if CacheServed("", "10.77.0.11", "/v2/") {
		t.Error("an empty log served a request")
	}
}
