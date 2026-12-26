package labenv

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"
	"time"
)

// gatewayDialAddr is where connections to *.lab.booty.test go. Tests swap it.
var gatewayDialAddr = func(port string) string { return net.JoinHostPort(GatewayIP, port) }

// NewHTTPClient returns a client for the lab. Hosts under LabDomain are dialed
// at GatewayIP on the requested port without touching host DNS; other hosts
// dial normally. It trusts the system roots plus extraCAPEM, ignores proxy
// settings and times out after 30s.
func NewHTTPClient(extraCAPEM ...[]byte) *http.Client {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, p := range extraCAPEM {
		pool.AppendCertsFromPEM(p)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if isLabHost(host) {
					addr = gatewayDialAddr(port)
				}
				return dialer.DialContext(ctx, network, addr)
			},
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     30 * time.Second,
		},
	}
}

func isLabHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == LabDomain || strings.HasSuffix(host, "."+LabDomain)
}
