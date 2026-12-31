package infra

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckServices(t *testing.T) {
	ok := func(path string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
			}
		}))
	}
	registry, cache := ok("/v2/"), ok("/v2/")
	defer registry.Close()
	defer cache.Close()
	var headAuth string
	minio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/minio/health/live":
		case r.Method == http.MethodHead && r.URL.Path == "/velero":
			headAuth = r.Header.Get("Authorization")
		default:
			http.NotFound(w, r)
		}
	}))
	defer minio.Close()
	m := MinIO{Endpoint: minio.URL, Bucket: "velero", AccessKey: "lab", SecretKey: "secret", Region: "us-east-1"}

	if err := checkServices(context.Background(), http.DefaultClient, registry.URL, cache.URL, m); err != nil {
		t.Fatalf("healthy services: %v", err)
	}
	if !strings.HasPrefix(headAuth, "AWS4-HMAC-SHA256 Credential=lab/") {
		t.Errorf("bucket HEAD Authorization = %q", headAuth)
	}

	m.Bucket = "missing"
	registry.Close()
	err := checkServices(context.Background(), http.DefaultClient, registry.URL, cache.URL, m)
	if err == nil {
		t.Fatal("broken services: nil error")
	}
	for _, want := range []string{`booty-lab-registry: Get "` + registry.URL + `/v2/"`, "booty-lab-minio: bucket missing: HEAD answered 404 Not Found"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q misses %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "booty-lab-cache") {
		t.Errorf("healthy cache reported: %v", err)
	}
}
