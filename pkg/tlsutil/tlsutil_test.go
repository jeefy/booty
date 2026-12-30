package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPClientTrustsExtraCA(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	// The client without the CA fails its handshake on purpose: keep the
	// server's "TLS handshake error" line out of the test log.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	c, err := HTTPClient(caPEM, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.Transport)
	}
	if got := tr.TLSClientConfig.MinVersion; got != tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want TLS 1.2 (%#x)", got, tls.VersionTLS12)
	}
	// The pool is the system roots plus the CA. Build it the way CertPool
	// does: SystemCertPool can fail or return nil.
	want, err := x509.SystemCertPool()
	if err != nil || want == nil {
		want = x509.NewCertPool()
	}
	if !want.AppendCertsFromPEM(caPEM) {
		t.Fatal("the test CA did not parse")
	}
	if !tr.TLSClientConfig.RootCAs.Equal(want) {
		t.Error("RootCAs is not the system roots plus the CA")
	}
	res, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("with the CA: %v", err)
	}
	_ = res.Body.Close()

	c, err = HTTPClient(nil, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	res, err = c.Get(srv.URL)
	if err == nil {
		_ = res.Body.Close()
		t.Fatal("without the CA the test server's certificate was trusted")
	}
	var ua x509.UnknownAuthorityError
	if !errors.As(err, &ua) {
		t.Fatalf("GET without the CA: %v, want x509.UnknownAuthorityError", err)
	}
	if _, err := HTTPClient([]byte("not a certificate"), 0); err == nil {
		t.Fatal("a PEM without certificates was accepted")
	}
}
