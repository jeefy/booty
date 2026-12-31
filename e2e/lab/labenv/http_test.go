package labenv

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// labTLSServer starts a TLS server whose certificate for *.lab.booty.test
// is signed by a fresh CA, and returns the server and the CA PEM.
func labTLSServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test lab CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "*.lab.booty.test"},
		DNSNames:  []string{"*.lab.booty.test", "lab.booty.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "host="+r.Host)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}

func TestNewHTTPClientDialsLabHostsViaGateway(t *testing.T) {
	srv, caPEM := labTLSServer(t)
	var dialedPort string
	old := gatewayDialAddr
	gatewayDialAddr = func(port string) string { dialedPort = port; return srv.Listener.Addr().String() }
	t.Cleanup(func() { gatewayDialAddr = old })
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	c := NewHTTPClient(caPEM)
	if c.Timeout != 30*time.Second {
		t.Fatalf("Timeout = %s", c.Timeout)
	}
	resp, err := c.Get("https://argocd.lab.booty.test/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "host=argocd.lab.booty.test" || dialedPort != "443" {
		t.Fatalf("body %q, dialed port %q", body, dialedPort)
	}

	if _, err := NewHTTPClient().Get("https://argocd.lab.booty.test/healthz"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("without the lab CA: err = %v, want a certificate error", err)
	}
}

func TestIsLabHost(t *testing.T) {
	for host, want := range map[string]bool{
		"lab.booty.test":           true,
		"dex.lab.booty.test":       true,
		"Fleet.Lab.Booty.Test.":    true,
		"api.fleet.lab.booty.test": true,
		"10.77.0.11":               false,
		"evillab.booty.test":       false,
		"lab.booty.test.example":   false,
		"prod.example":             false,
	} {
		if got := isLabHost(host); got != want {
			t.Errorf("isLabHost(%q) = %v, want %v", host, got, want)
		}
	}
}
