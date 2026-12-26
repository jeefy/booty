package infra

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// CheckServices checks once, changing nothing, that the registry and the
// docker.io cache answer /v2/ over TLS with the lab CA, that MinIO is live
// and that the Velero bucket exists. It reports every failure.
func CheckServices(ctx context.Context, ca CA, m MinIO) error {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}
	return checkServices(ctx, client, "https://"+labenv.RegistryAddr, "https://"+labenv.CacheAddr, m)
}

func checkServices(ctx context.Context, client *http.Client, registry, cache string, m MinIO) error {
	var errs []error
	for _, c := range []struct{ name, url string }{
		{RegistryContainer, registry + "/v2/"},
		{CacheContainer, cache + "/v2/"},
		{MinioContainer, m.Endpoint + "/minio/health/live"},
	} {
		if err := expectStatus(ctx, client, http.MethodGet, c.url, http.StatusOK); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.name, err))
		}
	}
	if err := headBucket(ctx, client, m); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", MinioContainer, err))
	}
	return errors.Join(errs...)
}

// headBucket sends a signed HEAD for m.Bucket, which answers 200 only when
// the bucket exists and the keys are valid.
func headBucket(ctx context.Context, client *http.Client, m MinIO) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, m.Endpoint+"/"+m.Bucket, nil)
	if err != nil {
		return err
	}
	if err := signV4(req, emptySHA256, m.AccessKey, m.SecretKey, m.Region, time.Now()); err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bucket %s: HEAD answered %s", m.Bucket, resp.Status)
	}
	return nil
}
