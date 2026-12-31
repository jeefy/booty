package infra

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// RegistryDNSName is the second SAN of the registry certificate.
const RegistryDNSName = labenv.Prefix + "-registry"

// Lifetimes of the lab certificates. The registry certificate is renewed
// once it has less than certRenewBefore left.
const (
	caLifetime      = 10 * 365 * 24 * time.Hour
	leafLifetime    = 825 * 24 * time.Hour
	certRenewBefore = 30 * 24 * time.Hour
)

// CA is the lab CA. It signs the certificate the registry and the
// docker.io cache serve; nodes and workstation images trust it.
type CA struct {
	CertPEM, KeyPEM []byte
	CertPath        string
}

// EnsureCA loads the lab CA from <CADir>/ca.crt and ca.key, or creates it
// when neither exists, then makes sure <CADir>/registry.crt and .key are a
// valid certificate from it for 10.77.0.1 and booty-lab-registry. A half
// present or unreadable CA is an error, never silently replaced, because
// installed nodes already trust it.
func EnsureCA(st labenv.State) (CA, error) {
	dir := st.CADir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return CA{}, err
	}
	certPath, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	certPEM, certErr := os.ReadFile(certPath)
	keyPEM, keyErr := os.ReadFile(keyPath)
	switch {
	case errors.Is(certErr, fs.ErrNotExist) && errors.Is(keyErr, fs.ErrNotExist):
		var err error
		if certPEM, keyPEM, err = newCA(); err != nil {
			return CA{}, err
		}
		if err := labenv.WriteFileAtomic(keyPath, keyPEM, 0o600); err != nil {
			return CA{}, err
		}
		if err := labenv.WriteFileAtomic(certPath, certPEM, 0o644); err != nil {
			return CA{}, err
		}
	case certErr != nil || keyErr != nil:
		return CA{}, fmt.Errorf("lab CA in %s is incomplete (%v; %v); delete both ca.crt and ca.key to recreate it", dir, certErr, keyErr)
	}
	ca := CA{CertPEM: certPEM, KeyPEM: keyPEM, CertPath: certPath}
	caCert, caKey, err := ca.parse()
	if err != nil {
		return CA{}, fmt.Errorf("lab CA in %s: %w", dir, err)
	}
	if err := ensureRegistryCert(dir, caCert, caKey); err != nil {
		return CA{}, err
	}
	return ca, nil
}

func (ca CA) parse() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := parseCertPEM(ca.CertPEM)
	if err != nil {
		return nil, nil, err
	}
	key, err := parseKeyPEM(ca.KeyPEM)
	if err != nil {
		return nil, nil, err
	}
	if !cert.IsCA {
		return nil, nil, errors.New("ca.crt is not a CA certificate")
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, nil, errors.New("ca.key does not belong to ca.crt")
	}
	return cert, key, nil
}

func newCA() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: labenv.Prefix + " CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = encodeKey(key)
	return encodeCert(der), keyPEM, err
}

// ensureRegistryCert keeps registry.crt unless it is unreadable, not from
// this CA, lacks a SAN or expires within certRenewBefore.
func ensureRegistryCert(dir string, caCert *x509.Certificate, caKey *ecdsa.PrivateKey) error {
	certPath, keyPath := filepath.Join(dir, "registry.crt"), filepath.Join(dir, "registry.key")
	if registryCertValid(certPath, keyPath, caCert, time.Now()) {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: RegistryDNSName},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(leafLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{RegistryDNSName},
		IPAddresses:  []net.IP{net.ParseIP(labenv.HostIP)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return err
	}
	// Rootless podman maps the registry's root to the user, so the
	// containers can read a 0600 key.
	if err := labenv.WriteFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return err
	}
	return labenv.WriteFileAtomic(certPath, encodeCert(der), 0o644)
}

func registryCertValid(certPath, keyPath string, caCert *x509.Certificate, now time.Time) bool {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return false
	}
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return false
	}
	key, err := parseKeyPEM(keyPEM)
	if err != nil || !key.PublicKey.Equal(cert.PublicKey) {
		return false
	}
	if cert.CheckSignatureFrom(caCert) != nil || now.Add(certRenewBefore).After(cert.NotAfter) {
		return false
	}
	return slices.Contains(cert.DNSNames, RegistryDNSName) &&
		slices.ContainsFunc(cert.IPAddresses, func(ip net.IP) bool { return ip.Equal(net.ParseIP(labenv.HostIP)) })
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err) // crypto/rand never fails on Linux
	}
	return n
}

func encodeCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func parseCertPEM(data []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("not a single PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func parseKeyPEM(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("not a PEM PKCS#8 private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is %T, want ECDSA", k)
	}
	return key, nil
}
