package infra

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func testVersions() labenv.Versions {
	return labenv.Versions{
		"REGISTRY_IMAGE":  "docker.io/library/registry:3.1.4@sha256:" + strings.Repeat("a", 64),
		"MINIO_IMAGE":     "cgr.dev/chainguard/minio:latest@sha256:" + strings.Repeat("b", 64),
		"BLUEFIN_VERSION": "26.12.4748",
	}
}

func TestPodmanRunArgs(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/xdg") // st.CacheDir() is /xdg/booty-lab
	st := labenv.State{Root: "/st"}
	args := podmanRunArgs(st, testVersions())
	if len(args) != 3 {
		t.Fatalf("%d containers, want 3", len(args))
	}
	publish := map[string]string{
		"booty-lab-registry": "10.77.0.1:5000:5000",
		"booty-lab-cache":    "10.77.0.1:5001:5000",
		"booty-lab-minio":    "10.77.0.1:19000:9000",
	}
	for _, name := range Containers() {
		a := args[name]
		joined := strings.Join(a, " ")
		if a[0] != "run" || !strings.Contains(joined, "--name "+name+" ") {
			t.Errorf("%s: args %q", name, joined)
		}
		if !strings.Contains(joined, "-p "+publish[name]+" ") || strings.Count(joined, "-p ") != 1 {
			t.Errorf("%s: must publish exactly %s: %q", name, publish[name], joined)
		}
		if !slices.Contains(a, "--restart=no") {
			t.Errorf("%s: no --restart=no: %q", name, joined)
		}
	}
	// Both registries serve TLS from the registry certificate.
	tlsArgs := []string{
		"/st/ca/registry.crt:/certs/registry.crt:ro,z",
		"/st/ca/registry.key:/certs/registry.key:ro,z",
		"REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt",
		"REGISTRY_HTTP_TLS_KEY=/certs/registry.key",
	}
	reg := strings.Join(args["booty-lab-registry"], " ")
	for _, want := range append([]string{"/st/services/registry:/var/lib/registry:Z"}, tlsArgs...) {
		if !strings.Contains(reg, want) {
			t.Errorf("registry args lack %q", want)
		}
	}
	cache := strings.Join(args["booty-lab-cache"], " ")
	// The cache data lives in the cache dir, so it survives `down`.
	for _, want := range append([]string{"REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io", "/xdg/booty-lab/dockerio-cache:/var/lib/registry:Z"}, tlsArgs...) {
		if !strings.Contains(cache, want) {
			t.Errorf("cache args lack %q", want)
		}
	}
	if strings.Contains(reg, "ca.key") || strings.Contains(cache, "ca.key") {
		t.Error("the registries must not see the CA key")
	}
	minio := args["booty-lab-minio"]
	// MinIO's data stays under <state>/services, which down removes and
	// checkpoints copy.
	if !slices.Contains(minio, "--userns=keep-id:uid=65532,gid=65532") || !slices.Contains(minio, "/st/services/minio:/data:Z") {
		t.Errorf("minio args %q", minio)
	}
	for _, name := range []string{"MINIO_ROOT_USER", "MINIO_ROOT_PASSWORD"} {
		if i := slices.Index(minio, name); i < 1 || minio[i-1] != "-e" {
			t.Errorf("minio must get %s as a bare -e name: %q", name, minio)
		}
	}
	if i := slices.Index(minio, testVersions()["MINIO_IMAGE"]); i < 0 || strings.Join(minio[i+1:], " ") != "server /data --address :9000 --console-address :9001" {
		t.Errorf("minio command %q", minio)
	}
}

func TestEnsureMinIO(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	m, err := ensureMinIO(st)
	if err != nil {
		t.Fatal(err)
	}
	if m.Endpoint != "http://10.77.0.1:19000" || m.Bucket != "velero" || m.Region != "us-east-1" ||
		!regexp.MustCompile(`^booty-lab-[0-9a-f]{16}$`).MatchString(m.AccessKey) || !regexp.MustCompile(`^[0-9a-f]{48}$`).MatchString(m.SecretKey) {
		t.Errorf("MinIO = %+v", m)
	}
	fi, err := os.Stat(st.Path("minio.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("minio.json: %v %v", fi, err)
	}
	again, err := ensureMinIO(st)
	if err != nil || again != m {
		t.Errorf("second ensureMinIO = %+v, %v; want the saved credentials", again, err)
	}
	loaded, err := LoadMinIO(st)
	if err != nil || loaded != m {
		t.Errorf("LoadMinIO = %+v, %v", loaded, err)
	}
	data, err := os.ReadFile(st.Path("minio.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"endpoint"`, `"bucket"`, `"accessKey"`, `"secretKey"`, `"region"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("minio.json lacks %s", key)
		}
	}
}

func TestCreateBucket(t *testing.T) {
	var status int
	var body, auth, method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	m := MinIO{Endpoint: srv.URL, Bucket: "velero", AccessKey: "ak", SecretKey: "sk", Region: "us-east-1"}
	for _, c := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, "", true},
		{409, "<Code>BucketAlreadyOwnedByYou</Code>", true},
		{409, "<Code>BucketAlreadyExists</Code>", false},
		{403, "<Code>SignatureDoesNotMatch</Code>", false},
	} {
		status, body = c.status, c.body
		err := createBucket(context.Background(), srv.Client(), m)
		if (err == nil) != c.ok {
			t.Errorf("status %d %s: err = %v", c.status, c.body, err)
		}
		if method != http.MethodPut || path != "/velero" || !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=ak/") {
			t.Errorf("request = %s %s %q", method, path, auth)
		}
	}
}

// TestEnsureBucketWaitsForMinIO: MinIO answers /minio/health/live with 200
// before it can serve S3 calls, and until it can it rejects them with 503
// XMinioServerNotInitialized. ensureBucket retries those answers and lost
// connections, and gives up at once on any other answer.
func TestEnsureBucketWaitsForMinIO(t *testing.T) {
	old := bucketPollInterval
	bucketPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { bucketPollInterval = old })

	type reply struct {
		status int // 0 drops the connection without an answer
		body   string
	}
	starting := reply{503, "<Code>XMinioServerNotInitialized</Code>"}
	for _, c := range []struct {
		name    string
		replies []reply
		calls   int
		wantErr string // "" for success
	}{
		{"503 then 200", []reply{starting, starting, {200, ""}}, 3, ""},
		{"503 then ours", []reply{starting, {409, "<Code>BucketAlreadyOwnedByYou</Code>"}}, 2, ""},
		{"dropped then 200", []reply{{0, ""}, {200, ""}}, 2, ""},
		{"403 is final", []reply{{403, "<Code>SignatureDoesNotMatch</Code>"}, {200, ""}}, 1, "SignatureDoesNotMatch"},
		{"409 taken is final", []reply{starting, {409, "<Code>BucketAlreadyExists</Code>"}, {200, ""}}, 2, "BucketAlreadyExists"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1))
				rep := c.replies[min(n, len(c.replies))-1]
				if rep.status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(rep.status)
				_, _ = w.Write([]byte(rep.body))
			}))
			defer srv.Close()
			m := MinIO{Endpoint: srv.URL, Bucket: "velero", AccessKey: "ak", SecretKey: "sk", Region: "us-east-1"}
			err := ensureBucket(context.Background(), srv.Client(), m)
			if c.wantErr == "" && err != nil {
				t.Errorf("err = %v, want success", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Errorf("err = %v, want one naming %s", err, c.wantErr)
			}
			if got := int(calls.Load()); got != c.calls {
				t.Errorf("%d PUTs, want %d", got, c.calls)
			}
		})
	}

	// A MinIO that never finishes starting fails with its last answer once
	// the context ends.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(starting.status)
		_, _ = w.Write([]byte(starting.body))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	m := MinIO{Endpoint: srv.URL, Bucket: "velero", AccessKey: "ak", SecretKey: "sk", Region: "us-east-1"}
	if err := ensureBucket(ctx, srv.Client(), m); err == nil || !strings.Contains(err.Error(), "XMinioServerNotInitialized") {
		t.Errorf("never ready: err = %v, want the last 503", err)
	}
}

func TestPortFree(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := portFree("tcp", l.Addr().String()); err == nil || !strings.Contains(err.Error(), "taken") {
		t.Errorf("busy port: err = %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	if err := portFree("tcp", addr); err != nil {
		t.Errorf("free port: %v", err)
	}
}
