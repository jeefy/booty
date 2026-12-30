// Package login holds the pure helpers of the lab's phase 2: the auth
// settings it gives node1's Booty, parsers of bootyctl's login output and
// token cache, a small Booty API client and a Dex password probe.
package login

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Dex and Booty names node1 uses in the lab (pkg/platform/dex.go,
// pkg/platform/host.go, cmd/main.go).
const (
	Issuer           = "https://dex." + labenv.LabDomain
	WebClientID      = "booty"
	CLIClientID      = "bootyctl"
	CallbackURL      = labenv.Node1Booty + "/auth/callback"
	AdminEmail       = "admin@" + labenv.LabDomain
	ViewerEmail      = "viewer@" + labenv.LabDomain
	NoRoleEmail      = "nobody@" + labenv.LabDomain
	SecondAdminEmail = "second-admin@" + labenv.LabDomain

	BootyEnvFile    = "/etc/booty/booty.env"
	BootyUnit       = "booty.service"
	BootyBin        = "/var/lib/booty/bin/booty"
	NotifyTokenFile = "/var/lib/booty/auth/notify.token"

	// DexClientSecret (namespace dex) holds the web client's secret,
	// NotifySecret (namespace NotifyNamespace) the notify token.
	DexClientSecret = "booty-oidc-client"
	NotifyNamespace = "renovate"
	NotifySecret    = "booty-notify-token"

	// ClientSecretFile holds the secret of Dex's booty client on node1.
	ClientSecretFile = "/etc/booty/oidc-client-secret"
	// AuthEnvFile and DropInFile carry the lab's auth settings, so phase 2
	// switches them without touching booty.env, which bootyctl up manages.
	// The drop-in also makes LabRootsFile Booty's only trust store: Booty
	// then trusts Dex only through --oidcCAFile (B10).
	AuthEnvFile = "/etc/booty/lab-auth.env"
	DropInFile  = "/etc/systemd/system/booty.service.d/10-lab-auth.conf"
	DropIn      = "[Service]\nEnvironmentFile=" + AuthEnvFile + "\n" +
		"Environment=SSL_CERT_FILE=" + LabRootsFile + "\n" +
		"Environment=SSL_CERT_DIR=" + NoCertDir + "\n"
	// TrustBundle is node1's system trust bundle. Phase 1 adds the platform
	// CA, OIDCCAFile, to it.
	TrustBundle = "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"
	// LabRootsFile is TrustBundle without the platform CA (RootsWithout).
	LabRootsFile = "/etc/booty/lab-roots.pem"
	// NoCertDir does not exist. Fedora's /etc/pki/tls/certs holds
	// TrustBundle, platform CA included, so the drop-in points
	// SSL_CERT_DIR here: Go then reads no certificate directory and
	// trusts only SSL_CERT_FILE.
	NoCertDir = "/etc/booty/lab-no-cert-dir"
	// OIDCCAFile is the platform CA that signs Dex's certificate, where
	// phase 1 installs it on node1 (bootstrap.PlatformCAPath).
	OIDCCAFile = "/etc/pki/ca-trust/source/anchors/booty-platform-ca.crt"
	// DiscoveryFailed starts the warning Booty logs when it cannot reach
	// the issuer (pkg/auth ClientConfig).
	DiscoveryFailed = "OIDC discovery failed"

	authEnvHeader = "# Booty auth settings of the lab suite, loaded by " + DropInFile + ".\n"
	// NoAuthEnv turns authentication off explicitly.
	NoAuthEnv = authEnvHeader + "BOOTY_AUTH=none\n"
	// NoAuthWarning starts the message cmd/auth.go logs under --auth=none.
	NoAuthWarning = "!!! API AUTHENTICATION IS DISABLED (--auth=none) !!!"

	// ExpiredAt is the expiry ExpireCacheScript writes.
	ExpiredAt = "2000-01-01T00:00:00Z"
	// UpProbeLine is the line the up-rerun item adds to booty.env to see
	// whether bootyctl up keeps keys it does not render.
	UpProbeLine = "BOOTY_LABPROBE=keep"
)

var (
	labEmailRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]*@[a-z0-9][a-z0-9.-]*$`)
	userCodeRe = regexp.MustCompile(`^[A-Za-z0-9-]{4,64}$`)
	longPrompt = regexp.MustCompile(`(?m)^Open (\S+)\n\(or (\S+) and enter code (\S+)\)\n`)
	// shortPrompt is anchored at the end of its line so it cannot match
	// the first line of the long prompt.
	shortPrompt  = regexp.MustCompile(`(?m)^Open (\S+) and enter code (\S+)\n`)
	fleetTokenRe = regexp.MustCompile(`(?m)^Token:\s+(\S+)$`)

	// ErrNotLoggedIn is what ParseWhoami returns for an empty cache.
	ErrNotLoggedIn = errors.New("bootyctl is not logged in")
	// ErrAuthDisabled is what ParseWhoami wraps when Booty runs without auth.
	ErrAuthDisabled = errors.New("booty has authentication disabled")
)

// AuthEnv renders AuthEnvFile for OIDC through the lab's Dex. It gives
// every admin and viewer one user: entry; the A3 probe passes two admins
// to get a comma-separated list.
func AuthEnv(admins, viewers []string) (string, error) {
	if len(admins) == 0 || len(viewers) == 0 {
		return "", errors.New("auth env needs an admin and a viewer")
	}
	entries := func(emails []string) (string, error) {
		out := make([]string, 0, len(emails))
		for _, e := range emails {
			if !labEmailRe.MatchString(e) {
				return "", fmt.Errorf("%q is not a lab email address", e)
			}
			out = append(out, "user:"+e)
		}
		return strings.Join(out, ","), nil
	}
	a, err := entries(admins)
	if err != nil {
		return "", err
	}
	v, err := entries(viewers)
	if err != nil {
		return "", err
	}
	return authEnvHeader +
		"BOOTY_AUTH=oidc\n" +
		"BOOTY_OIDCISSUER=" + Issuer + "\n" +
		"BOOTY_OIDCCLIENTID=" + WebClientID + "\n" +
		"BOOTY_OIDCCLIENTSECRETFILE=" + ClientSecretFile + "\n" +
		"BOOTY_OIDCCLICLIENTID=" + CLIClientID + "\n" +
		"BOOTY_OIDCCAFILE=" + OIDCCAFile + "\n" +
		"BOOTY_AUTHPUBLICURL=" + labenv.Node1Booty + "\n" +
		"BOOTY_AUTHADMINS=" + a + "\n" +
		"BOOTY_AUTHVIEWERS=" + v + "\n", nil
}

// RootsWithout returns the certificates of the PEM bundle except those in
// ca, re-encoded as PEM without the bundle's comments. It fails when ca
// holds no certificate, when none of them is in the bundle, or when no
// certificate is left.
func RootsWithout(bundle, ca string) (string, error) {
	drop := map[string]bool{}
	for rest := []byte(ca); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type == "CERTIFICATE" {
			drop[string(b.Bytes)] = true
		}
	}
	if len(drop) == 0 {
		return "", errors.New("the CA PEM holds no certificate")
	}
	var out strings.Builder
	dropped := 0
	for rest := []byte(bundle); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		if drop[string(b.Bytes)] {
			dropped++
			continue
		}
		out.Write(pem.EncodeToMemory(&pem.Block{Type: b.Type, Bytes: b.Bytes}))
	}
	switch {
	case dropped == 0:
		return "", errors.New("the bundle does not hold the CA")
	case out.Len() == 0:
		return "", errors.New("the bundle holds nothing but the CA")
	}
	return out.String(), nil
}

// HasDiscoveryFailure reports whether journal holds Booty's warning that
// OIDC discovery failed on the issuer's certificate.
func HasDiscoveryFailure(journal string) bool {
	for _, line := range strings.Split(journal, "\n") {
		if strings.Contains(line, DiscoveryFailed) && strings.Contains(line, "x509:") {
			return true
		}
	}
	return false
}

// HasNoAuthWarning reports whether journal holds the --auth=none warning
// with the given explicit attribute (slog's text format).
func HasNoAuthWarning(journal string, explicit bool) bool {
	attr := fmt.Sprintf("explicit=%t", explicit)
	for _, line := range strings.Split(journal, "\n") {
		if strings.Contains(line, NoAuthWarning) && strings.Contains(line, attr) {
			return true
		}
	}
	return false
}

// ExpireCacheScript returns a command that sets every expiry in
// bootyctl's token cache to ExpiredAt, so the next call refreshes.
func ExpireCacheScript(file string) string {
	return `sed -i -E 's/"expiry": "[^"]*"/"expiry": "` + ExpiredAt + `"/' ` + labenv.ShellQuote(file)
}

// DevicePrompt is what bootyctl login prints before it polls Dex
// (cmd/bootyctl/login.go).
type DevicePrompt struct {
	URI      string
	Complete string
	UserCode string
}

// ParseDevicePrompt finds the device prompt in bootyctl login's output.
// It reports false until the whole prompt is there.
func ParseDevicePrompt(out string) (DevicePrompt, bool) {
	if m := longPrompt.FindStringSubmatch(out); m != nil {
		return DevicePrompt{URI: m[2], Complete: m[1], UserCode: m[3]}, true
	}
	if m := shortPrompt.FindStringSubmatch(out); m != nil {
		return DevicePrompt{URI: m[1], UserCode: m[2]}, true
	}
	return DevicePrompt{}, false
}

// Check makes sure the prompt points at issuer and carries a plain code.
func (p DevicePrompt) Check(issuer string) error {
	prefix := strings.TrimRight(issuer, "/") + "/"
	if !strings.HasPrefix(p.URI, prefix) {
		return fmt.Errorf("device URI %q is not under %s", p.URI, prefix)
	}
	if p.Complete != "" && !strings.HasPrefix(p.Complete, prefix) {
		return fmt.Errorf("device URI %q is not under %s", p.Complete, prefix)
	}
	if !userCodeRe.MatchString(p.UserCode) {
		return fmt.Errorf("user code %q is not plain", p.UserCode)
	}
	return nil
}

// Whoami is bootyctl whoami's output.
type Whoami struct {
	Server string
	User   string
	Role   string
	Groups []string
}

// ParseWhoami parses bootyctl whoami's output (cmd/bootyctl/login.go).
func ParseWhoami(out string) (Whoami, error) {
	var w Whoami
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, "Not logged in") {
			return Whoami{}, ErrNotLoggedIn
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return Whoami{}, fmt.Errorf("unexpected whoami line %q", line)
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Server":
			w.Server = value
		case "User":
			w.User = value
		case "Role":
			w.Role = value
		case "Groups":
			if value != "" {
				w.Groups = strings.Split(value, ", ")
			}
		case "Auth":
			return Whoami{}, fmt.Errorf("%w: %s", ErrAuthDisabled, value)
		default:
			return Whoami{}, fmt.Errorf("unexpected whoami line %q", line)
		}
	}
	if w.Server == "" || w.User == "" || w.Role == "" {
		return Whoami{}, fmt.Errorf("whoami output lacks server, user or role: %q", out)
	}
	return w, nil
}

// CachedToken mirrors an entry of bootyctl's token cache
// (cmd/bootyctl/login.go, cachedToken).
type CachedToken struct {
	IDToken      string    `json:"idToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	Expiry       time.Time `json:"expiry"`
	ClientID     string    `json:"clientID"`
	TokenURL     string    `json:"tokenURL"`
}

// ParseTokenCache decodes bootyctl's token cache strictly. Its errors
// never quote the cache, which holds tokens.
func ParseTokenCache(data []byte) (map[string]CachedToken, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m map[string]CachedToken
	if err := dec.Decode(&m); err != nil {
		return nil, errors.New("token cache is not the JSON object bootyctl writes")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("token cache has data after its JSON object")
	}
	return m, nil
}

// ParseFleetToken returns the token bootyctl fleet token printed. The
// error does not quote the output, which may hold the token.
func ParseFleetToken(out string) (string, error) {
	m := fleetTokenRe.FindStringSubmatch(out)
	if m == nil {
		return "", errors.New("bootyctl fleet token printed no Token line")
	}
	return m[1], nil
}

// NotifyToken turns the content of NotifyTokenFile into the token Booty
// accepts (cmd/main.go: hex of the key; pkg/auth/session.go:
// LoadOrCreateKey).
func NotifyToken(content string) (string, error) {
	key, err := hex.DecodeString(strings.TrimSpace(content))
	if err != nil {
		return "", errors.New("notify token file is not hex")
	}
	if len(key) < 32 {
		return "", fmt.Errorf("notify token key has %d bytes, want at least 32", len(key))
	}
	return hex.EncodeToString(key), nil
}

// NewPassword returns a random password of 32 URL-safe characters.
func NewPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashPassword returns the bcrypt hash bootyctl platform dex
// --admin-password-hash takes.
func HashPassword(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(h), err
}

// Buffer is a bytes.Buffer safe for one writer and concurrent readers.
type Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// UpArgs returns the bootyctl up flags that reproduce booty.env
// (pkg/platform/host.go, RenderBootyEnv), so a re-run changes nothing.
func UpArgs(bootyEnv string) ([]string, error) {
	vals := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(bootyEnv))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("booty.env line %q is not KEY=VALUE", line)
		}
		vals[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	var args []string
	for _, f := range [][2]string{
		{"--endpoint", "BOOTY_CONTROLPLANEENDPOINT"},
		{"--http-port", "BOOTY_HTTPPORT"},
		{"--data-dir", "BOOTY_DATADIR"},
		{"--cni", "BOOTY_CNI"},
		{"--k0s-version", "BOOTY_K0SVERSION"},
	} {
		v, ok := vals[f[1]]
		if !ok || v == "" {
			return nil, fmt.Errorf("booty.env has no %s", f[1])
		}
		args = append(args, f[0], v)
	}
	return args, nil
}
