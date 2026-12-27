package tlsutil

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPClientTrustsExtraCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	c, err := HTTPClient(caPEM, 5*time.Second)
	if err != nil {
		t.Fatal(err)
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
	if res, err := c.Get(srv.URL); err == nil {
		_ = res.Body.Close()
		t.Fatal("without the CA the test server's certificate was trusted")
	}
	if _, err := HTTPClient([]byte("not a certificate"), 0); err == nil {
		t.Fatal("a PEM without certificates was accepted")
	}
}
