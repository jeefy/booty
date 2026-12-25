package infra

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestEnsureCA(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	ca, err := EnsureCA(st)
	if err != nil {
		t.Fatal(err)
	}
	if ca.CertPath != filepath.Join(st.CADir(), "ca.crt") {
		t.Errorf("CertPath = %s", ca.CertPath)
	}
	for name, mode := range map[string]os.FileMode{"ca.crt": 0o644, "ca.key": 0o600, "registry.crt": 0o644, "registry.key": 0o600} {
		fi, err := os.Stat(filepath.Join(st.CADir(), name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s mode = %o, want %o", name, fi.Mode().Perm(), mode)
		}
	}
	caCert, err := parseCertPEM(ca.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	if pub, ok := caCert.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() || !caCert.IsCA {
		t.Errorf("CA key %T, IsCA %v; want an ECDSA P-256 CA", caCert.PublicKey, caCert.IsCA)
	}
	if left := time.Until(caCert.NotAfter); left < 3649*24*time.Hour || left > 3651*24*time.Hour {
		t.Errorf("CA expires in %v, want 10 years", left)
	}

	regPEM, err := os.ReadFile(filepath.Join(st.CADir(), "registry.crt"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := EnsureCA(st)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again.CertPEM, ca.CertPEM) || !bytes.Equal(again.KeyPEM, ca.KeyPEM) {
		t.Error("EnsureCA replaced an existing CA")
	}
	if now, err := os.ReadFile(filepath.Join(st.CADir(), "registry.crt")); err != nil || !bytes.Equal(now, regPEM) {
		t.Errorf("EnsureCA replaced a valid registry certificate (%v)", err)
	}

	reg := checkRegistryCert(t, st, ca)
	if !reg.IPAddresses[0].Equal(net.ParseIP("10.77.0.1")) {
		t.Errorf("registry IP SANs = %v", reg.IPAddresses)
	}
}

// checkRegistryCert checks <CADir>/registry.crt and .key without
// registryCertValid: the key belongs to the certificate, the certificate
// chains to ca for both SANs, and it has a fresh 825-day lifetime.
func checkRegistryCert(t *testing.T, st labenv.State, ca CA) *x509.Certificate {
	t.Helper()
	certPEM, err := os.ReadFile(filepath.Join(st.CADir(), "registry.crt"))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(st.CADir(), "registry.key"))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := parseCertPEM(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	key, err := parseKeyPEM(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !key.PublicKey.Equal(reg.PublicKey) {
		t.Error("registry.key does not belong to registry.crt")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	for _, name := range []string{"10.77.0.1", "booty-lab-registry"} {
		if _, err := reg.Verify(x509.VerifyOptions{DNSName: name, Roots: pool}); err != nil {
			t.Errorf("registry cert does not verify for %s: %v", name, err)
		}
	}
	if left := time.Until(reg.NotAfter); left < 824*24*time.Hour || left > 826*24*time.Hour {
		t.Errorf("registry cert expires in %v, want 825 days", left)
	}
	return reg
}

// plantRegistryCert replaces registry.crt and .key in dir with a pair from
// ca that is valid in every other way and expires after left.
func plantRegistryCert(t *testing.T, dir string, ca CA, left time.Duration) {
	t.Helper()
	caCert, caKey, err := ca.parse()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "booty-lab-registry"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(left),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"booty-lab-registry"},
		IPAddresses:  []net.IP{net.ParseIP("10.77.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.crt"), encodeCert(der), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureCAReissuesBrokenRegistryCert breaks the registry certificate in
// one way per case, each caught by a different check of registryCertValid,
// and keeps a valid one with just over 30 days left.
func TestEnsureCAReissuesBrokenRegistryCert(t *testing.T) {
	other := labenv.State{Root: t.TempDir()}
	if _, err := EnsureCA(other); err != nil {
		t.Fatal(err)
	}
	copyFile := func(t *testing.T, from, to string) {
		t.Helper()
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name    string
		breakIt func(t *testing.T, dir string, ca CA)
		reissue bool
	}{
		{"key removed", func(t *testing.T, dir string, _ CA) {
			if err := os.Remove(filepath.Join(dir, "registry.key")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"key of another certificate", func(t *testing.T, dir string, _ CA) {
			copyFile(t, filepath.Join(other.CADir(), "registry.key"), filepath.Join(dir, "registry.key"))
		}, true},
		{"pair from another CA", func(t *testing.T, dir string, _ CA) {
			for _, f := range []string{"registry.crt", "registry.key"} {
				copyFile(t, filepath.Join(other.CADir(), f), filepath.Join(dir, f))
			}
		}, true},
		// The CA's own pair: signed by the CA, matching, valid for years,
		// but without the registry's SANs.
		{"no SANs", func(t *testing.T, dir string, _ CA) {
			copyFile(t, filepath.Join(dir, "ca.crt"), filepath.Join(dir, "registry.crt"))
			copyFile(t, filepath.Join(dir, "ca.key"), filepath.Join(dir, "registry.key"))
		}, true},
		{"29 days left", func(t *testing.T, dir string, ca CA) { plantRegistryCert(t, dir, ca, 29*24*time.Hour) }, true},
		{"31 days left", func(t *testing.T, dir string, ca CA) { plantRegistryCert(t, dir, ca, 31*24*time.Hour) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := labenv.State{Root: t.TempDir()}
			ca, err := EnsureCA(st)
			if err != nil {
				t.Fatal(err)
			}
			certPath, keyPath := filepath.Join(st.CADir(), "registry.crt"), filepath.Join(st.CADir(), "registry.key")
			c.breakIt(t, st.CADir(), ca)
			planted, err := os.ReadFile(certPath)
			if err != nil {
				t.Fatal(err)
			}
			if ca, err = EnsureCA(st); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(certPath)
			if err != nil {
				t.Fatal(err)
			}
			if !c.reissue {
				if !bytes.Equal(got, planted) {
					t.Error("a valid registry certificate was reissued")
				}
				return
			}
			if bytes.Equal(got, planted) {
				t.Fatal("registry certificate was not reissued")
			}
			checkRegistryCert(t, st, ca)
			caCert, _, err := ca.parse()
			if err != nil {
				t.Fatal(err)
			}
			if !registryCertValid(certPath, keyPath, caCert, caCert.NotBefore) {
				t.Error("reissued registry certificate is not valid")
			}
		})
	}
}

func TestEnsureCARefusesHalfCA(t *testing.T) {
	for gone, kept := range map[string]string{"ca.key": "ca.crt", "ca.crt": "ca.key"} {
		t.Run(gone+" missing", func(t *testing.T) {
			st := labenv.State{Root: t.TempDir()}
			if _, err := EnsureCA(st); err != nil {
				t.Fatal(err)
			}
			keptPath := filepath.Join(st.CADir(), kept)
			before, err := os.ReadFile(keptPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(st.CADir(), gone)); err != nil {
				t.Fatal(err)
			}
			_, err = EnsureCA(st)
			if err == nil || !strings.Contains(err.Error(), "incomplete") {
				t.Errorf("err = %v, want an incomplete-CA error", err)
			}
			if after, err := os.ReadFile(keptPath); err != nil || !bytes.Equal(after, before) {
				t.Errorf("%s was replaced (%v)", kept, err)
			}
			if _, err := os.Stat(filepath.Join(st.CADir(), gone)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s was recreated (stat: %v)", gone, err)
			}
		})
	}
}
