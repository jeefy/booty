// Package tlsutil builds HTTP clients that trust extra CA certificates on
// top of the system roots.
package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"time"
)

// CertPool is the system roots plus the certificates in pem. It is nil
// for an empty pem (a transport then uses the system roots) and an error
// when pem holds no certificate.
func CertPool(pem []byte) (*x509.CertPool, error) {
	if len(pem) == 0 {
		return nil, nil
	}
	p, _ := x509.SystemCertPool()
	if p == nil {
		p = x509.NewCertPool()
	}
	if !p.AppendCertsFromPEM(pem) {
		return nil, errors.New("no certificates in CA PEM")
	}
	return p, nil
}

// HTTPClient is a client (TLS 1.2 or later) that trusts CertPool(caPEM).
func HTTPClient(caPEM []byte, timeout time.Duration) (*http.Client, error) {
	p, err := CertPool(caPEM)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: p, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}
