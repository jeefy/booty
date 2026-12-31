package labtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// fakeSSH unquotes the remote script (its last argument), logs it to
// $FAKE_SSH_LOG and prints $FAKE_SSH_STDOUT, or the script when that is unset.
const fakeSSH = `#!/bin/sh
for a in "$@"; do last=$a; done
eval "script=$last"
printf '%s\n' "$script" >> "$FAKE_SSH_LOG"
if [ -n "$FAKE_SSH_STDOUT" ]; then cat "$FAKE_SSH_STDOUT"; else printf '%s\n' "$script"; fi
`

const fakeJournalctl = `#!/bin/sh
echo "journalctl $*"
`

const fakeVirsh = `#!/bin/sh
case "$*" in
*booty-lab-ws2*) echo "error: failed to get domain 'booty-lab-ws2'" >&2; exit 1 ;;
esac
echo "<domain>$*</domain>"
`

// testLabOptions returns Options for a fresh run in a temp state dir, with
// the repo's versions.env and an xfail file holding xfailBody.
func testLabOptions(t *testing.T, root, xfailBody string) Options {
	t.Helper()
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	xf := filepath.Join(root, "xfail.yaml")
	if err := os.WriteFile(xf, []byte(xfailBody), 0o644); err != nil {
		t.Fatal(err)
	}
	return Options{
		State:        labenv.State{Root: filepath.Join(root, "state")},
		RunDir:       filepath.Join(root, "run"),
		Mode:         "fresh",
		XFailPath:    xf,
		VersionsPath: filepath.Join(repo, "hack", "lab", "versions.env"),
	}
}

func newTestLab(t *testing.T, xfailBody string) *Lab {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	l, err := New(testLabOptions(t, t.TempDir(), xfailBody))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// useFakeTools points the lab's Env and Remotes at fake ssh, journalctl and
// virsh. It returns the ssh log path.
func useFakeTools(t *testing.T, l *Lab, sshStdout string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"ssh": fakeSSH, "journalctl": fakeJournalctl, "virsh": fakeVirsh} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(t.TempDir(), "ssh.log")
	l.Env.Extra = map[string]string{
		"PATH":            dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_SSH_LOG":    log,
		"FAKE_SSH_STDOUT": sshStdout,
	}
	l.Node1, l.Node2 = l.Env.Remote(labenv.Node1), l.Env.Remote(labenv.Node2)
	l.WS1, l.WS2 = l.Env.Remote(labenv.WS1), l.Env.Remote(labenv.WS2)
	return log
}

// tlsServer starts a TLS server for 127.0.0.1 signed by a fresh CA and
// returns it with the CA PEM.
func tlsServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: key}}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the untrusted-client case logs handshake errors
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
}
