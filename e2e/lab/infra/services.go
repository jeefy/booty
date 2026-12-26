package infra

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// The rootless podman containers of the lab, all published on 10.77.0.1.
const (
	RegistryContainer = labenv.Prefix + "-registry"
	CacheContainer    = labenv.Prefix + "-cache"
	MinioContainer    = labenv.Prefix + "-minio"
)

// Containers lists the lab's podman containers.
func Containers() []string {
	return []string{RegistryContainer, CacheContainer, MinioContainer}
}

// minioUID is the user of the Chainguard MinIO image. Mapping the host user
// onto it keeps the data dir owned by the user, so checkpoints copy it
// without sudo.
const minioUID = 65532

// MinIO is <state>/minio.json: what Velero's BackupStorageLocation and
// `bootyctl platform backups` need. MinIO is plain HTTP because the Velero
// values Booty renders carry no CA (pkg/platform/addons_templates.go).
type MinIO struct {
	Endpoint  string `json:"endpoint"`
	Bucket    string `json:"bucket"`
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
	Region    string `json:"region"`
}

func minioPath(st labenv.State) string { return st.Path("minio.json") }

// LoadMinIO reads <state>/minio.json.
func LoadMinIO(st labenv.State) (MinIO, error) {
	var m MinIO
	data, err := os.ReadFile(minioPath(st))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("%s: %w", minioPath(st), err)
	}
	return m, nil
}

// ensureMinIO keeps existing credentials (the MinIO data dir was created
// with them) and makes new ones otherwise.
func ensureMinIO(st labenv.State) (MinIO, error) {
	m, err := LoadMinIO(st)
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return m, err
	}
	m = MinIO{
		Endpoint:  "http://" + labenv.MinioAddr,
		Bucket:    "velero",
		AccessKey: labenv.Prefix + "-" + randomHex(8),
		SecretKey: randomHex(24),
		Region:    "us-east-1",
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	return m, labenv.WriteFileAtomic(minioPath(st), append(data, '\n'), 0o600)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on Linux
	}
	return hex.EncodeToString(b)
}

// Service data dirs. The registry and MinIO live in the state dir and go
// with `down`; the docker.io cache lives in the cache dir and survives it.
func registryDataDir(st labenv.State) string { return st.Path("services", "registry") }
func minioDataDir(st labenv.State) string    { return st.Path("services", "minio") }
func cacheDataDir(st labenv.State) string    { return filepath.Join(st.CacheDir(), "dockerio-cache") }

// podmanRunArgs returns the `podman run` arguments of each lab container.
// Secrets are passed as bare `-e NAME`, so podman takes the values from its
// environment and they never show up in a process list.
func podmanRunArgs(st labenv.State, v labenv.Versions) map[string][]string {
	ca := st.CADir()
	tlsArgs := []string{
		"-v", filepath.Join(ca, "registry.crt") + ":/certs/registry.crt:ro,z",
		"-v", filepath.Join(ca, "registry.key") + ":/certs/registry.key:ro,z",
		"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt",
		"-e", "REGISTRY_HTTP_TLS_KEY=/certs/registry.key",
	}
	run := func(name string, args ...string) []string {
		return append([]string{"run", "-d", "--name", name, "--restart=no"}, args...)
	}
	return map[string][]string{
		RegistryContainer: run(RegistryContainer, append(append([]string{
			"-p", labenv.RegistryAddr + ":5000",
			"-v", registryDataDir(st) + ":/var/lib/registry:Z",
		}, tlsArgs...), v.Get("REGISTRY_IMAGE"))...),
		CacheContainer: run(CacheContainer, append(append([]string{
			"-p", labenv.CacheAddr + ":5000",
			"-v", cacheDataDir(st) + ":/var/lib/registry:Z",
			"-e", "REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io",
		}, tlsArgs...), v.Get("REGISTRY_IMAGE"))...),
		MinioContainer: run(MinioContainer,
			"-p", fmt.Sprintf("%s:9000", labenv.MinioAddr),
			"-v", minioDataDir(st)+":/data:Z",
			fmt.Sprintf("--userns=keep-id:uid=%d,gid=%d", minioUID, minioUID),
			"-e", "MINIO_ROOT_USER",
			"-e", "MINIO_ROOT_PASSWORD",
			v.Get("MINIO_IMAGE"),
			"server", "/data", "--address", ":9000", "--console-address", ":9001",
		),
	}
}

// StartServices (re)starts the registry, the docker.io cache and MinIO on
// 10.77.0.1, waits until each answers, and creates the Velero bucket. It
// fails closed when another process holds one of their ports.
func StartServices(ctx context.Context, env labenv.Env, v labenv.Versions, ca CA) error {
	st := env.State
	for _, d := range []string{registryDataDir(st), minioDataDir(st), cacheDataDir(st)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	m, err := ensureMinIO(st)
	if err != nil {
		return err
	}
	if err := StopServices(ctx, env); err != nil {
		return err
	}
	for _, addr := range []string{labenv.RegistryAddr, labenv.CacheAddr, labenv.MinioAddr} {
		if err := portFree("tcp", addr); err != nil {
			return err
		}
	}
	runEnv := env
	runEnv.Extra = map[string]string{"MINIO_ROOT_USER": m.AccessKey, "MINIO_ROOT_PASSWORD": m.SecretKey}
	args := podmanRunArgs(st, v)
	for _, name := range Containers() {
		if _, err := labenv.Output(runEnv.Command(ctx, "podman", args[name]...)); err != nil {
			return fmt.Errorf("start %s: %w", name, err)
		}
	}
	return waitServices(ctx, ca, m)
}

// portFree fails when addr cannot be bound by the user right now.
func portFree(network, addr string) error {
	var c io.Closer
	var err error
	if network == "udp" {
		c, err = net.ListenPacket(network, addr)
	} else {
		c, err = net.Listen(network, addr)
	}
	if err != nil {
		return fmt.Errorf("%s %s is taken by another process (see `ss -lnp`): %w", network, addr, err)
	}
	return c.Close()
}

func waitServices(ctx context.Context, ca CA, m MinIO) error {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	checks := map[string]string{
		RegistryContainer: "https://" + labenv.RegistryAddr + "/v2/",
		CacheContainer:    "https://" + labenv.CacheAddr + "/v2/",
		MinioContainer:    m.Endpoint + "/minio/health/live",
	}
	for _, name := range Containers() {
		url := checks[name]
		err := labenv.Eventually(ctx, 2*time.Minute, time.Second, func(ctx context.Context) error {
			return expectStatus(ctx, client, http.MethodGet, url, http.StatusOK)
		})
		if err != nil {
			return fmt.Errorf("%s is not healthy: %w", name, err)
		}
	}
	return ensureBucket(ctx, client, m)
}

// bucketPollInterval is how often ensureBucket retries.
var bucketPollInterval = time.Second

// errMinIONotReady marks a createBucket failure that a retry can fix: no
// answer, or a 503.
var errMinIONotReady = errors.New("MinIO is not ready")

// ensureBucket creates m.Bucket, retrying for up to a minute while MinIO
// starts. /minio/health/live answers 200 (with x-minio-server-status:
// offline) before MinIO's object layer is up, and until it is up every S3
// call gets 503 XMinioServerNotInitialized. Any other answer is final.
func ensureBucket(ctx context.Context, client *http.Client, m MinIO) error {
	var final error
	err := labenv.Eventually(ctx, time.Minute, bucketPollInterval, func(ctx context.Context) error {
		err := createBucket(ctx, client, m)
		if err != nil && !errors.Is(err, errMinIONotReady) {
			final = err
			return nil
		}
		return err
	})
	if final != nil {
		return final
	}
	return err
}

func expectStatus(ctx context.Context, client *http.Client, method, url string, want int) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s: %s", method, url, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// createBucket creates m.Bucket; an existing bucket of ours is fine.
func createBucket(ctx context.Context, client *http.Client, m MinIO) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, m.Endpoint+"/"+m.Bucket, nil)
	if err != nil {
		return err
	}
	if err := signV4(req, emptySHA256, m.AccessKey, m.SecretKey, m.Region, time.Now()); err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errMinIONotReady, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK || (resp.StatusCode == http.StatusConflict && strings.Contains(string(body), "BucketAlreadyOwnedByYou")) {
		return nil
	}
	err = fmt.Errorf("create bucket %s: %s: %s", m.Bucket, resp.Status, strings.TrimSpace(string(body)))
	if resp.StatusCode == http.StatusServiceUnavailable {
		return fmt.Errorf("%w: %w", errMinIONotReady, err)
	}
	return err
}

// StopServices removes the lab containers. Their data dirs stay.
func StopServices(ctx context.Context, env labenv.Env) error {
	args := append([]string{"rm", "--force", "--ignore", "--time=10"}, Containers()...)
	_, err := labenv.Output(env.Command(ctx, "podman", args...))
	return err
}

// ContainerLeftovers lists podman containers whose name starts with the lab
// prefix.
func ContainerLeftovers(ctx context.Context, env labenv.Env) ([]string, error) {
	out, err := labenv.Output(env.Command(ctx, "podman", "ps", "-a", "--format", "{{.Names}}"))
	if err != nil {
		return nil, err
	}
	var left []string
	for _, n := range strings.Fields(out) {
		if strings.HasPrefix(n, labenv.Prefix) {
			left = append(left, "container "+n)
		}
	}
	return left, nil
}
