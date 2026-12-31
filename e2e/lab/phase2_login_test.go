//go:build lab

package lab_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/login"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/pki"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
)

// Hosts phase 2 registers and removes again.
const (
	p2ProbeMAC   = "52:54:00:77:00:91"
	p2ProbeHost  = "lab-auth-probe"
	p2EnrollMAC  = "52:54:00:77:00:92"
	p2EnrollHost = "lab-enroll-probe"
)

// Hosts item register-anon-limits registers without credentials:
// locally administered MACs that no lab VM has.
const (
	p2AnonCPMAC     = "02:00:00:77:00:a1"
	p2AnonIgnMAC    = "02:00:00:77:00:a2"
	p2AnonWorkerMAC = "02:00:00:77:00:a3"
)

// phase2 carries what one item of phase 2 learns for later ones.
type phase2 struct {
	oidc      bool // node1's Booty runs with OIDC (item oidc-drop-in)
	dexAdmin  bool // Dex's static user is the admin
	historyOK bool // the admin reads the watchdog history
	upRan     bool // item up-rerun ran bootyctl up
	envKept   bool // bootyctl up kept login.UpProbeLine in booty.env
}

// phase2Login turns on login: Dex through bootyctl platform dex, then
// Booty's OIDC settings through a systemd drop-in (spec §5.2 phase 2, B10), then
// the browser, device and machine flows of checklist §2. It leaves
// bootyctl on node1 logged in as dexAdminEmail in labenv.RemoteTokenCache,
// which later phases use through l.Node1.Bootyctl.
func phase2Login(t *testing.T, l *labtest.Lab) {
	p := &phase2{}
	for _, it := range []struct {
		id      string
		timeout time.Duration
		fn      func(*labtest.C)
	}{
		{"auth-none-warning", 5 * time.Minute, p.authNoneWarning},
		{"dex-enable", 25 * time.Minute, p.dexEnable},
		{"notify-token", 10 * time.Minute, p.notifyToken},
		{"oidc-drop-in", 10 * time.Minute, p.oidcDropIn},
		{"oidc-ca-file", 10 * time.Minute, p.oidcCAFile},
		{"device-login", 15 * time.Minute, p.deviceLogin},
		{"token-cache", 2 * time.Minute, p.tokenCache},
		{"browser-login", 10 * time.Minute, p.browserLogin},
		{"machine-endpoints", 5 * time.Minute, p.machineEndpoints},
		{"register-anon-limits", 5 * time.Minute, p.registerAnonLimits},
		{"enroll-bad-token", 2 * time.Minute, p.enrollBadToken},
		{"enroll-minted-token", 5 * time.Minute, p.enrollMintedToken},
		{"watchdog-history-admin", 2 * time.Minute, p.watchdogHistoryAdmin},
		{"watchdog-history-notify-token", 2 * time.Minute, p.watchdogHistoryNotifyToken},
		{"roles-comma-separated", 10 * time.Minute, p.rolesCommaSeparated},
		{"roles-restored", 10 * time.Minute, p.rolesRestored},
		{"up-rerun", 25 * time.Minute, p.upRerun},
		{"up-preserves-booty-env", time.Minute, p.upPreservesBootyEnv},
		{"viewer", 30 * time.Minute, p.viewer},
		{"role-none-hides-actions", 30 * time.Minute, p.roleNoneHidesActions},
		{"restore-admin", 20 * time.Minute, p.restoreAdmin},
		{"logout", 10 * time.Minute, p.logout},
		{"token-refresh", 5 * time.Minute, p.tokenRefresh},
	} {
		l.Item(t, it.id, it.timeout, it.fn)
	}
}

// p2API returns a client of node1's Booty with token as bearer; "" calls
// anonymously.
func p2API(l *labtest.Lab, token string) login.API {
	return login.API{Client: l.HTTP(), Base: labenv.Node1Booty, Token: token}
}

// p2Cleanup returns a context for deferred cleanup that still works when
// the item's own context has ended.
func p2Cleanup(c *labtest.C) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(c.Ctx()), 5*time.Minute)
}

// p2WriteFile writes content to file on node1.
func p2WriteFile(ctx context.Context, l *labtest.Lab, file, content string, mode os.FileMode) error {
	if _, err := l.Node1.Run(ctx, labenv.WriteFileScript(file, content, mode)); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return nil
}

// p2Read returns a file of node1.
func p2Read(c *labtest.C, file string) string {
	out, err := c.Lab().Node1.Run(c.Ctx(), "cat "+labenv.ShellQuote(file))
	if err != nil {
		c.Fatalf("read %s: %v", file, err)
	}
	return out
}

// p2RestartBooty restarts node1's Booty and waits until /auth/config
// answers in mode, under OIDC pointing at the lab's Dex. It returns the
// restart time as Unix seconds of node1's clock, for journalctl --since.
func p2RestartBooty(ctx context.Context, l *labtest.Lab, mode string) (string, error) {
	return p2RestartBootyUntil(ctx, l, func(cfg auth.ClientConfig) error {
		if cfg.Mode != mode {
			return fmt.Errorf("booty runs with auth mode %q, want %q", cfg.Mode, mode)
		}
		if mode == auth.ModeOIDC && (cfg.Issuer != login.Issuer || cfg.ClientID != login.CLIClientID ||
			!strings.HasPrefix(cfg.DeviceAuthorizationEndpoint, login.Issuer+"/")) {
			return fmt.Errorf("booty's /auth/config %+v does not point at %s", cfg, login.Issuer)
		}
		return nil
	})
}

// p2RestartBootyUntil restarts node1's Booty and waits until check
// accepts its /auth/config. It returns the restart time as Unix seconds
// of node1's clock, for journalctl --since.
func p2RestartBootyUntil(ctx context.Context, l *labtest.Lab, check func(auth.ClientConfig) error) (string, error) {
	out, err := l.Node1.Run(ctx, "set -euo pipefail\ndate +%s\nsystemctl daemon-reload\nsystemctl restart "+login.BootyUnit)
	if err != nil {
		return "", fmt.Errorf("restart %s: %w", login.BootyUnit, err)
	}
	since := strings.TrimSpace(out)
	if _, err := strconv.ParseInt(since, 10, 64); err != nil {
		return "", fmt.Errorf("node1's date printed %q", since)
	}
	api := p2API(l, "")
	err = labenv.Eventually(ctx, 3*time.Minute, 5*time.Second, func(ctx context.Context) error {
		res, err := api.Do(ctx, http.MethodGet, "/auth/config", nil)
		if err != nil {
			return err
		}
		if err := res.Expect(http.StatusOK); err != nil {
			return fmt.Errorf("GET /auth/config: %w", err)
		}
		var cfg auth.ClientConfig
		if err := res.Decode(&cfg); err != nil {
			return err
		}
		return check(cfg)
	})
	return since, err
}

// p2WriteDropIn writes login.LabRootsFile, node1's trust bundle without
// the platform CA, then the drop-in that makes it Booty's only trust
// store and loads login.AuthEnvFile. Booty then trusts Dex only through
// BOOTY_OIDCCAFILE (B10).
func p2WriteDropIn(c *labtest.C) {
	l := c.Lab()
	roots, err := login.RootsWithout(p2Read(c, login.TrustBundle), p2Read(c, login.OIDCCAFile))
	if err != nil {
		c.Fatalf("%s without %s: %v", login.TrustBundle, login.OIDCCAFile, err)
	}
	// The bundle is too big for one command line, so it goes in on stdin.
	cmd := l.Node1.Command(c.Ctx(), labenv.WriteStdinScript(login.LabRootsFile, 0o644))
	cmd.Stdin = strings.NewReader(roots)
	if _, err := labenv.Output(cmd); err != nil {
		c.Fatalf("write %s: %v", login.LabRootsFile, err)
	}
	if err := p2WriteFile(c.Ctx(), l, login.DropInFile, login.DropIn, 0o644); err != nil {
		c.Fatalf("%v", err)
	}
}

// p2SetAuth writes the auth env file and the drop-in, then restarts Booty
// in mode.
func p2SetAuth(c *labtest.C, env, mode string) {
	l := c.Lab()
	if err := p2WriteFile(c.Ctx(), l, login.AuthEnvFile, env, 0o600); err != nil {
		c.Fatalf("%v", err)
	}
	p2WriteDropIn(c)
	if _, err := p2RestartBooty(c.Ctx(), l, mode); err != nil {
		c.Fatalf("%v", err)
	}
}

// p2Whoami runs bootyctl whoami on node1.
func p2Whoami(c *labtest.C) login.Whoami {
	out, err := c.Lab().Node1.Bootyctl(c.Ctx(), "whoami")
	if err != nil {
		c.Fatalf("bootyctl whoami: %v", err)
	}
	w, err := login.ParseWhoami(out)
	if err != nil {
		c.Fatalf("bootyctl whoami: %v", err)
	}
	return w
}

// p2Cache returns node1's cached login for Node1Booty.
func p2Cache(c *labtest.C) login.CachedToken {
	m, err := login.ParseTokenCache([]byte(p2Read(c, labenv.RemoteTokenCache)))
	if err != nil {
		c.Fatalf("%s: %v", labenv.RemoteTokenCache, err)
	}
	ct, ok := m[labenv.Node1Booty]
	if !ok {
		c.Fatalf("%s has no login for %s", labenv.RemoteTokenCache, labenv.Node1Booty)
	}
	return ct
}

// p2AdminCredentials returns the Dex admin that item dex-enable created.
func p2AdminCredentials(c *labtest.C) (email, password string) {
	email, _ = c.Lab().Get("dexAdminEmail")
	password, _ = c.Lab().Get("dexAdminPassword")
	if email == "" || password == "" {
		c.Fatalf("values dexAdminEmail and dexAdminPassword are not set; item dex-enable sets them")
	}
	return email, password
}

// p2AdminToken returns the admin's ID token from node1's token cache, after
// whoami refreshed it if it was about to expire. The token stays in memory.
func p2AdminToken(c *labtest.C) string {
	email, _ := p2AdminCredentials(c)
	if w := p2Whoami(c); w.User != email || w.Role != auth.RoleAdmin.String() {
		c.Fatalf("bootyctl on node1 is %s with role %s, want %s with role admin", w.User, w.Role, email)
	}
	return p2Cache(c).IDToken
}

// p2SetDexUser makes email Dex's single static user and waits until Dex
// accepts its password.
func p2SetDexUser(c *labtest.C, email, password string) {
	hash, err := login.HashPassword(password)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if _, err := c.Lab().Node1.Bootyctl(c.Ctx(), "platform", "dex", "--admin-email", email, "--admin-password-hash", hash); err != nil {
		c.Fatalf("bootyctl platform dex --admin-email %s: %v", email, err)
	}
	p2WaitDexUser(c, email, password)
}

// p2WaitDexUser waits until Dex accepts email's password three times in a
// row, so a Dex pod of the previous configuration is gone.
func p2WaitDexUser(c *labtest.C, email, password string) {
	hc := c.Lab().HTTP()
	streak := 0
	err := labenv.Eventually(c.Ctx(), 15*time.Minute, 10*time.Second, func(ctx context.Context) error {
		ok, err := login.DexAccepts(ctx, hc, login.Issuer, login.WebClientID, login.CallbackURL, email, password)
		if err != nil || !ok {
			streak = 0
			return errors.Join(fmt.Errorf("dex does not accept %s", email), err)
		}
		if streak++; streak < 3 {
			return fmt.Errorf("dex accepted %s %d times in a row, want 3", email, streak)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%v", err)
	}
}

// p2Unregister removes a probe host. It reports with Errorf, so deferred
// calls may use it.
func p2Unregister(c *labtest.C, api login.API, mac string) {
	ctx, cancel := p2Cleanup(c)
	defer cancel()
	res, err := api.Do(ctx, http.MethodPost, "/unregister", map[string]string{"mac": mac})
	if err != nil {
		c.Errorf("unregister %s: %v", mac, err)
		return
	}
	if res.Status != http.StatusOK && res.Status != http.StatusNotFound {
		c.Errorf("unregister %s: %s", mac, res)
	}
}

// p2Audit checks that /auth/audit lists an entry for q that want accepts.
func p2Audit(c *labtest.C, api login.API, q url.Values, want func(auth.AuditEntry) bool) {
	err := labenv.Eventually(c.Ctx(), time.Minute, 5*time.Second, func(ctx context.Context) error {
		res, err := api.Do(ctx, http.MethodGet, "/auth/audit?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		if err := res.Expect(http.StatusOK); err != nil {
			return err
		}
		var page login.AuditPage
		if err := res.Decode(&page); err != nil {
			return err
		}
		if !slices.ContainsFunc(page.Entries, want) {
			return fmt.Errorf("none of %d entries matches", len(page.Entries))
		}
		return nil
	})
	if err != nil {
		c.Errorf("audit %s: %v", q.Encode(), err)
	}
}

// p2DeviceLogin runs bootyctl login on node1, approves its device code as
// email through specs/device.spec.ts and returns whoami. A later phase
// whose login on node1 has lapsed calls it with the dexAdmin values.
func p2DeviceLogin(c *labtest.C, email, password string) login.Whoami {
	l := c.Lab()
	ctx, cancel := context.WithCancel(c.Ctx())
	defer cancel()
	var out login.Buffer
	cmd := l.Node1.Command(ctx, "BOOTY_TOKEN_CACHE="+labenv.ShellQuote(labenv.RemoteTokenCache)+" "+
		labenv.ShellQuote(labenv.RemoteBootyctl, "--server", labenv.Node1Booty, "login"))
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		c.Fatalf("bootyctl login: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	exited := false
	defer func() {
		if !exited {
			cancel()
			if err := <-done; err != nil {
				c.Logf("bootyctl login stopped: %v", err)
			}
		}
	}()

	var prompt login.DevicePrompt
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	deadline := time.After(2 * time.Minute)
	for found := false; !found; {
		select {
		case err := <-done:
			exited = true
			c.Artifact("login.txt", []byte(out.String()))
			c.Fatalf("bootyctl login exited before it printed a device code: %v", err)
		case <-deadline:
			c.Artifact("login.txt", []byte(out.String()))
			c.Fatalf("bootyctl login printed no device code within 2m")
		case <-tick.C:
			prompt, found = login.ParseDevicePrompt(out.String())
		}
	}
	if err := prompt.Check(login.Issuer); err != nil {
		c.Fatalf("bootyctl login: %v", err)
	}
	res := c.Playwright("specs/device.spec.ts", map[string]string{
		"LAB_DEVICE_URL":   prompt.URI,
		"LAB_USER_CODE":    prompt.UserCode,
		"LAB_DEX_EMAIL":    email,
		"LAB_DEX_PASSWORD": password,
	})
	if !res.Passed {
		c.Fatalf("the device code of bootyctl login was not approved")
	}
	select {
	case err := <-done:
		exited = true
		c.Artifact("login.txt", []byte(out.String()))
		if err != nil {
			c.Fatalf("bootyctl login: %v", err)
		}
	case <-time.After(3 * time.Minute):
		c.Fatalf("bootyctl login did not finish within 3m of the approval")
	}
	w := p2Whoami(c)
	if w.User != email || w.Server != labenv.Node1Booty {
		c.Fatalf("bootyctl whoami after login: %s on %s, want %s on %s", w.User, w.Server, email, labenv.Node1Booty)
	}
	return w
}

func (p *phase2) requireOIDC(c *labtest.C) {
	if !p.oidc {
		c.Skipf("node1's Booty does not run with OIDC; see item oidc-drop-in")
	}
}

// authNoneWarning: checklist "--auth=none logs the startup warning".
func (p *phase2) authNoneWarning(c *labtest.C) {
	l := c.Lab()
	if err := p2WriteFile(c.Ctx(), l, login.AuthEnvFile, login.NoAuthEnv, 0o600); err != nil {
		c.Fatalf("%v", err)
	}
	p2WriteDropIn(c)
	since, err := p2RestartBooty(c.Ctx(), l, auth.ModeNone)
	if err != nil {
		c.Fatalf("%v", err)
	}
	var journal string
	err = labenv.Eventually(c.Ctx(), 2*time.Minute, 5*time.Second, func(ctx context.Context) error {
		out, err := l.Node1.Run(ctx, "journalctl -u "+login.BootyUnit+" --since @"+since+" --no-pager -o cat")
		if err != nil {
			return err
		}
		journal = out
		if !login.HasNoAuthWarning(out, true) {
			return errors.New("booty's journal has no --auth=none warning with explicit=true")
		}
		return nil
	})
	if err != nil {
		c.Artifact("booty-journal.txt", []byte(journal))
		c.Fatalf("%v", err)
	}
}

// dexEnable enables Dex with the admin as its static user and a web client
// secret kept in login.ClientSecretFile, then waits for discovery and the
// admin's password.
func (p *phase2) dexEnable(c *labtest.C) {
	l := c.Lab()
	password, err := login.NewPassword()
	if err != nil {
		c.Fatalf("%v", err)
	}
	hash, err := login.HashPassword(password)
	if err != nil {
		c.Fatalf("%v", err)
	}
	script := strings.Join([]string{
		"set -euo pipefail",
		"umask 077",
		"f=" + labenv.ShellQuote(login.ClientSecretFile),
		`[ -s "$f" ] || od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > "$f"`,
		`BOOTY_OIDC_CLIENT_SECRET=$(cat "$f") BOOTY_TOKEN_CACHE=` + labenv.ShellQuote(labenv.RemoteTokenCache) + " " +
			labenv.ShellQuote(labenv.RemoteBootyctl, "--server", labenv.Node1Booty, "platform", "dex", "--enable",
				"--booty-url", labenv.Node1Booty, "--admin-email", login.AdminEmail, "--admin-password-hash", hash),
	}, "\n")
	if _, err := l.Node1.Run(c.Ctx(), script); err != nil {
		c.Fatalf("bootyctl platform dex --enable: %v", err)
	}
	secret := strings.TrimSpace(p2Read(c, login.ClientSecretFile))
	if len(secret) != 64 {
		c.Fatalf("%s holds %d characters, want 64", login.ClientSecretFile, len(secret))
	}
	for _, kv := range [][2]string{{"dexAdminEmail", login.AdminEmail}, {"dexAdminPassword", password}, {"oidcClientSecret", secret}} {
		if err := l.Set(kv[0], kv[1]); err != nil {
			c.Fatalf("%v", err)
		}
	}
	err = labenv.Eventually(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		out, err := l.Node1.Kubectl(ctx, "-n", "dex", "get", "secret", login.DexClientSecret, "-o", "jsonpath={.data.clientSecret}")
		if err != nil {
			return err
		}
		if got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out)); err != nil || string(got) != secret {
			return fmt.Errorf("secret dex/%s does not hold the secret of %s", login.DexClientSecret, login.ClientSecretFile)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%v", err)
	}
	hc := l.HTTP()
	err = labenv.Eventually(c.Ctx(), 15*time.Minute, 15*time.Second, func(ctx context.Context) error {
		_, err := login.Discover(ctx, hc, login.Issuer)
		return err
	})
	if err != nil {
		c.Fatalf("dex discovery: %v", err)
	}
	p2WaitDexUser(c, login.AdminEmail, password)
	p.dexAdmin = true
}

// notifyToken reads the notify token Booty created and checks its mirror
// in the renovate namespace.
func (p *phase2) notifyToken(c *labtest.C) {
	l := c.Lab()
	token, err := login.NotifyToken(p2Read(c, login.NotifyTokenFile))
	if err != nil {
		c.Fatalf("%s: %v", login.NotifyTokenFile, err)
	}
	err = labenv.Eventually(c.Ctx(), 6*time.Minute, 15*time.Second, func(ctx context.Context) error {
		out, err := l.Node1.Kubectl(ctx, "-n", login.NotifyNamespace, "get", "secret", login.NotifySecret, "-o", "jsonpath={.data.token}")
		if err != nil {
			return err
		}
		if got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out)); err != nil || string(got) != token {
			return fmt.Errorf("secret %s/%s does not hold the token of %s", login.NotifyNamespace, login.NotifySecret, login.NotifyTokenFile)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := l.Set("notifyToken", token); err != nil {
		c.Fatalf("%v", err)
	}
}

// oidcDropIn restarts Booty with OIDC through the drop-in.
func (p *phase2) oidcDropIn(c *labtest.C) {
	env, err := login.AuthEnv([]string{login.AdminEmail}, []string{login.ViewerEmail})
	if err != nil {
		c.Fatalf("%v", err)
	}
	p2SetAuth(c, env, auth.ModeOIDC)
	p.oidc = true
	out, err := c.Lab().Node1.Run(c.Ctx(), "systemctl show "+login.BootyUnit+" -p DropInPaths --value")
	if err != nil {
		c.Fatalf("%v", err)
	}
	if !slices.Contains(strings.Fields(out), login.DropInFile) {
		c.Errorf("%s does not load %s; DropInPaths=%s", login.BootyUnit, login.DropInFile, strings.TrimSpace(out))
	}
	res, err := p2API(c.Lab(), "").Do(c.Ctx(), http.MethodGet, "/auth/me", nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("anonymous GET /auth/me: %v", err)
	}
	var me auth.Me
	if err := res.Decode(&me); err != nil {
		c.Fatalf("%v", err)
	}
	if me.Mode != auth.ModeOIDC || me.Authenticated {
		c.Errorf("anonymous GET /auth/me: mode %q, authenticated %t; want oidc, false", me.Mode, me.Authenticated)
	}
}

// oidcCAFile: Booty trusts Dex through --oidcCAFile alone (B10). The
// drop-in gives Booty a trust store without the platform CA, so item
// oidc-drop-in reached Dex through BOOTY_OIDCCAFILE. Without it discovery
// must fail on Dex's certificate.
func (p *phase2) oidcCAFile(c *labtest.C) {
	p.requireOIDC(c)
	l := c.Lab()
	out, err := l.Node1.Run(c.Ctx(), "systemctl show "+login.BootyUnit+" -p Environment --value")
	if err != nil {
		c.Fatalf("%v", err)
	}
	for _, kv := range []string{"SSL_CERT_FILE=" + login.LabRootsFile, "SSL_CERT_DIR=" + login.NoCertDir} {
		if !slices.Contains(strings.Fields(out), kv) {
			c.Fatalf("%s runs without %s; Environment=%s", login.BootyUnit, kv, strings.TrimSpace(out))
		}
	}
	// Read the file before the defer is registered: p2Read stops the item
	// on an error, and the defer writes back exactly what it read.
	orig := p2Read(c, login.AuthEnvFile)
	without := strings.Replace(orig, "BOOTY_OIDCCAFILE="+login.OIDCCAFile+"\n", "", 1)
	if without == orig {
		c.Fatalf("%s sets no BOOTY_OIDCCAFILE=%s", login.AuthEnvFile, login.OIDCCAFile)
	}
	defer func() {
		// Back to the file as it was; p2RestartBooty sees Dex's device
		// endpoint again.
		ctx, cancel := p2Cleanup(c)
		defer cancel()
		if err := p2WriteFile(ctx, l, login.AuthEnvFile, orig, 0o600); err != nil {
			c.Errorf("%v", err)
			return
		}
		if _, err := p2RestartBooty(ctx, l, auth.ModeOIDC); err != nil {
			c.Errorf("with BOOTY_OIDCCAFILE back: %v", err)
		}
	}()
	if err := p2WriteFile(c.Ctx(), l, login.AuthEnvFile, without, 0o600); err != nil {
		c.Fatalf("%v", err)
	}
	var cfg auth.ClientConfig
	since, err := p2RestartBootyUntil(c.Ctx(), l, func(got auth.ClientConfig) error {
		if got.Mode != auth.ModeOIDC || got.Issuer != login.Issuer {
			return fmt.Errorf("booty's /auth/config %+v is not OIDC through %s", got, login.Issuer)
		}
		cfg = got
		return nil
	})
	if err != nil {
		c.Fatalf("without BOOTY_OIDCCAFILE: %v", err)
	}
	if cfg.DeviceAuthorizationEndpoint != "" {
		c.Fatalf("without BOOTY_OIDCCAFILE Booty still reaches Dex (device endpoint %s): %s still trusts the platform CA",
			cfg.DeviceAuthorizationEndpoint, login.LabRootsFile)
	}
	var journal string
	err = labenv.Eventually(c.Ctx(), time.Minute, 5*time.Second, func(ctx context.Context) error {
		// Booty logs the discovery failure while it answers /auth/config,
		// so ask on every try instead of relying on the one request
		// p2RestartBootyUntil made.
		_, _ = p2API(l, "").Do(ctx, http.MethodGet, "/auth/config", nil)
		out, err := l.Node1.Run(ctx, "journalctl -u "+login.BootyUnit+" --since @"+since+" --no-pager -o cat")
		if err != nil {
			return err
		}
		journal = out
		if !login.HasDiscoveryFailure(out) {
			return errors.New("booty's journal has no x509 discovery failure")
		}
		return nil
	})
	if err != nil {
		c.Artifact("booty-journal.txt", []byte(journal))
		c.Fatalf("%v", err)
	}
}

func (p *phase2) deviceLogin(c *labtest.C) {
	p.requireOIDC(c)
	email, password := p2AdminCredentials(c)
	if w := p2DeviceLogin(c, email, password); w.Role != auth.RoleAdmin.String() {
		c.Errorf("bootyctl whoami: role %s, want admin", w.Role)
	}
}

func (p *phase2) tokenCache(c *labtest.C) {
	p.requireOIDC(c)
	out, err := c.Lab().Node1.Run(c.Ctx(), "stat -c %a "+labenv.ShellQuote(labenv.RemoteTokenCache, path.Dir(labenv.RemoteTokenCache)))
	if err != nil {
		c.Fatalf("%v", err)
	}
	if got := strings.Fields(out); !slices.Equal(got, []string{"600", "700"}) {
		c.Errorf("modes of %s and its directory: %q, want 600 and 700", labenv.RemoteTokenCache, got)
	}
	ct := p2Cache(c)
	if ct.ClientID != login.CLIClientID {
		c.Errorf("cached clientID %q, want %q", ct.ClientID, login.CLIClientID)
	}
	if !strings.HasPrefix(ct.TokenURL, login.Issuer+"/") {
		c.Errorf("cached tokenURL %q is not under %s", ct.TokenURL, login.Issuer)
	}
	if ct.RefreshToken == "" {
		c.Errorf("the cache holds no refresh token")
	}
	if time.Until(ct.Expiry) <= time.Minute {
		c.Errorf("cached ID token expires at %s", ct.Expiry)
	}
	if n := len(strings.Split(ct.IDToken, ".")); n != 3 {
		c.Errorf("cached ID token has %d dot-separated parts, want 3", n)
	}
}

func (p *phase2) browserLogin(c *labtest.C) {
	p.requireOIDC(c)
	email, password := p2AdminCredentials(c)
	c.Playwright("specs/login.spec.ts", map[string]string{
		"LAB_BOOTY_URL":    labenv.Node1Booty,
		"LAB_DEX_ISSUER":   login.Issuer,
		"LAB_DEX_EMAIL":    email,
		"LAB_DEX_PASSWORD": password,
	})
}

// machineEndpoints: a host registers itself and fetches its Bluefin node
// config without login, while the host API still wants a login.
func (p *phase2) machineEndpoints(c *labtest.C) {
	p.requireOIDC(c)
	l := c.Lab()
	admin, anon := p2API(l, p2AdminToken(c)), p2API(l, "")
	p2Unregister(c, admin, p2ProbeMAC)
	defer p2Unregister(c, admin, p2ProbeMAC)

	res, err := anon.Do(c.Ctx(), http.MethodPost, "/register", map[string]string{"mac": p2ProbeMAC, "hostname": p2ProbeHost, "os": "bluefin"})
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("anonymous POST /register: %v", err)
	}
	var reg login.RegisterResponse
	if err := res.Decode(&reg); err != nil {
		c.Fatalf("%v", err)
	}
	if reg.Status != "ok" || reg.Host.MAC != p2ProbeMAC || reg.Host.Hostname != p2ProbeHost || reg.Host.OS != "bluefin" {
		c.Fatalf("anonymous POST /register saved %+v", reg)
	}

	ign := "/bluefin/" + p2ProbeMAC + "/bluefin-node.ign?preview=1"
	res, err = anon.Do(c.Ctx(), http.MethodGet, ign, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Errorf("anonymous GET %s: %v", ign, err)
	} else {
		var cfg struct {
			Ignition struct {
				Version string `json:"version"`
			} `json:"ignition"`
		}
		if json.Unmarshal(res.Body, &cfg) != nil || cfg.Ignition.Version == "" {
			c.Errorf("anonymous GET %s: the body is not an Ignition config", ign)
		}
	}

	hosts := "/hosts?" + url.Values{"mac": {p2ProbeMAC}}.Encode()
	res, err = anon.Do(c.Ctx(), http.MethodGet, hosts, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusUnauthorized); err != nil {
		c.Errorf("anonymous GET %s: %v", hosts, err)
	}
	if got := res.Header.Get("WWW-Authenticate"); got != `Bearer realm="booty"` {
		c.Errorf("anonymous GET %s: WWW-Authenticate %q", hosts, got)
	}
	res, err = admin.Do(c.Ctx(), http.MethodGet, hosts, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("admin GET %s: %v", hosts, err)
	}
	var h hardware.Host
	if err := res.Decode(&h); err != nil {
		c.Fatalf("%v", err)
	}
	if h.Hostname != p2ProbeHost {
		c.Errorf("admin GET %s: hostname %q, want %q", hosts, h.Hostname, p2ProbeHost)
	}
}

// registerAnonLimits (A10): without credentials /register creates only
// workers. A control-plane host, whose node config carries the cluster CA
// key, and an ignitionFile need the operator role; the refused MACs stay
// unregistered, so their node config is not served.
func (p *phase2) registerAnonLimits(c *labtest.C) {
	p.requireOIDC(c)
	since := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	l := c.Lab()
	admin, anon := p2API(l, p2AdminToken(c)), p2API(l, "")
	for _, mac := range []string{p2AnonCPMAC, p2AnonIgnMAC, p2AnonWorkerMAC} {
		p2Unregister(c, admin, mac)
		defer p2Unregister(c, admin, mac)
	}

	for _, tc := range []struct {
		mac, field string
		host       map[string]string
	}{
		{p2AnonCPMAC, "control-plane", map[string]string{"mac": p2AnonCPMAC, "hostname": "lab-anon-cp", "os": "bluefin", "role": hardware.RoleControlPlane}},
		{p2AnonIgnMAC, "ignitionFile", map[string]string{"mac": p2AnonIgnMAC, "hostname": "lab-anon-ign", "os": "bluefin", "role": hardware.RoleWorker, "ignitionFile": config.DefaultIgnitionFile}},
	} {
		res, err := anon.Do(c.Ctx(), http.MethodPost, "/register", tc.host)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := res.Expect(http.StatusForbidden); err != nil {
			c.Errorf("anonymous POST /register with %s: %v", tc.field, err)
		} else if msg := res.ErrorMessage(); !strings.Contains(msg, tc.field) || !strings.Contains(msg, "operator") {
			c.Errorf("anonymous POST /register with %s: error %q does not name %s and the operator role", tc.field, msg, tc.field)
		}
		p2NoControllerConfig(c, anon, tc.mac, http.StatusNotFound)
		hosts := "/hosts?" + url.Values{"mac": {tc.mac}}.Encode()
		res, err = admin.Do(c.Ctx(), http.MethodGet, hosts, nil)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := res.Expect(http.StatusNotFound); err != nil {
			c.Errorf("admin GET %s after the refusal: %v", hosts, err)
		}
	}
	p2Audit(c, admin, url.Values{"route": {"/register"}, "result": {"denied"}, "since": {since}}, func(e auth.AuditEntry) bool {
		return e.Target == "mac="+p2AnonCPMAC && e.Status == http.StatusForbidden && e.Auth == "anonymous"
	})

	worker := map[string]string{"mac": p2AnonWorkerMAC, "hostname": "lab-anon-worker", "os": "bluefin", "role": hardware.RoleWorker}
	res, err := anon.Do(c.Ctx(), http.MethodPost, "/register", worker)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("anonymous POST /register of a worker: %v", err)
	}
	var reg login.RegisterResponse
	if err := res.Decode(&reg); err != nil {
		c.Fatalf("%v", err)
	}
	if reg.Host.MAC != p2AnonWorkerMAC || reg.Host.Role != hardware.RoleWorker || reg.Host.IgnitionFile != "" {
		c.Errorf("anonymous POST /register of a worker saved mac %q, role %q, ignitionFile %q", reg.Host.MAC, reg.Host.Role, reg.Host.IgnitionFile)
	}
	p2NoControllerConfig(c, anon, p2AnonWorkerMAC, http.StatusOK)
}

// p2ControllerFiles are files only a k0s controller's node config holds:
// the cluster CA, etcd CA and service-account keys, and the manifest with
// the bootstrap tokens.
var p2ControllerFiles = []string{k0s.PKIDir + "/" + pki.CAKeyFile, k0s.PKIDir + "/" + pki.EtcdCAKeyFile, k0s.PKIDir + "/" + pki.SAKeyFile, k0s.TokensManifest}

// p2NoControllerConfig GETs mac's Bluefin node config anonymously as a
// preview, which mints no token and records no boot, and checks its status
// and that it names none of p2ControllerFiles. It never logs the body.
func p2NoControllerConfig(c *labtest.C, anon login.API, mac string, want int) {
	ign := "/bluefin/" + mac + "/bluefin-node.ign?preview=1"
	res, err := anon.Do(c.Ctx(), http.MethodGet, ign, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(want); err != nil {
		c.Errorf("anonymous GET %s: %v", ign, err)
	}
	var found []string
	for _, f := range p2ControllerFiles {
		if strings.Contains(string(res.Body), f) {
			found = append(found, f)
		}
	}
	if len(found) > 0 {
		c.Errorf("anonymous GET %s: HTTP %d holds the controller files %v", ign, res.Status, found)
	}
}

// enrollBadToken: the enroll handler, not the auth middleware, refuses a
// bad token.
func (p *phase2) enrollBadToken(c *labtest.C) {
	p.requireOIDC(c)
	req := login.EnrollRequest{Token: "lab-not-a-token", MAC: p2EnrollMAC, Hostname: p2EnrollHost, Arch: "amd64"}
	res, err := p2API(c.Lab(), "").Do(c.Ctx(), http.MethodPost, "/fleet/enroll", req)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusUnauthorized); err != nil {
		c.Fatalf("enroll with a bad token: %v", err)
	}
	if got := res.Header.Get("WWW-Authenticate"); got != "" {
		c.Errorf("enroll with a bad token: WWW-Authenticate %q, so the auth middleware answered", got)
	}
	if res.ErrorMessage() == "" {
		c.Errorf("enroll with a bad token: %s without an error message", res)
	}
}

// enrollMintedToken: a token the admin mints enrolls a worker anonymously.
func (p *phase2) enrollMintedToken(c *labtest.C) {
	p.requireOIDC(c)
	l := c.Lab()
	admin := p2API(l, p2AdminToken(c))
	p2Unregister(c, admin, p2EnrollMAC)
	defer p2Unregister(c, admin, p2EnrollMAC)
	out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "token", "--ttl", "15m", "--note", "lab phase 2 enroll probe")
	if err != nil {
		c.Fatalf("bootyctl fleet token: %v", err)
	}
	token, err := login.ParseFleetToken(out)
	if err != nil {
		c.Fatalf("%v", err)
	}
	req := login.EnrollRequest{Token: token, MAC: p2EnrollMAC, Hostname: p2EnrollHost, Arch: "amd64"}
	res, err := p2API(l, "").Do(c.Ctx(), http.MethodPost, "/fleet/enroll", req)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("enroll with a minted token: %v", err)
	}
	var er login.EnrollResponse
	if err := res.Decode(&er); err != nil {
		c.Fatalf("%v", err)
	}
	if er.MAC != p2EnrollMAC || er.Hostname != p2EnrollHost || er.JoinToken == "" {
		c.Errorf("enroll answered mac %q, hostname %q, join token set %t", er.MAC, er.Hostname, er.JoinToken != "")
	}
}

const p2HistoryRoute = "/monitor/apps/dex/history"

// watchdogHistoryAdmin is the baseline of the A1 probe.
func (p *phase2) watchdogHistoryAdmin(c *labtest.C) {
	p.requireOIDC(c)
	res, err := p2API(c.Lab(), p2AdminToken(c)).Do(c.Ctx(), http.MethodGet, p2HistoryRoute, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("admin GET %s: %v", p2HistoryRoute, err)
	}
	p.historyOK = true
}

// watchdogHistoryNotifyToken: the deploy watchdog's call (A1).
func (p *phase2) watchdogHistoryNotifyToken(c *labtest.C) {
	p.requireOIDC(c)
	if !p.historyOK {
		c.Skipf("the admin cannot read %s; see item watchdog-history-admin", p2HistoryRoute)
	}
	token, _ := c.Lab().Get("notifyToken")
	if token == "" {
		c.Fatalf("value notifyToken is not set; item notify-token sets it")
	}
	res, err := p2API(c.Lab(), token).Do(c.Ctx(), http.MethodGet, p2HistoryRoute, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("GET %s with the notify token: %v", p2HistoryRoute, err)
	}
}

// rolesCommaSeparated lists two admins in BOOTY_AUTHADMINS (A3).
func (p *phase2) rolesCommaSeparated(c *labtest.C) {
	p.requireOIDC(c)
	token := p2AdminToken(c)
	env, err := login.AuthEnv([]string{login.AdminEmail, login.SecondAdminEmail}, []string{login.ViewerEmail})
	if err != nil {
		c.Fatalf("%v", err)
	}
	p2SetAuth(c, env, auth.ModeOIDC)
	res, err := p2API(c.Lab(), token).Do(c.Ctx(), http.MethodGet, "/auth/me", nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if err := res.Expect(http.StatusOK); err != nil {
		c.Fatalf("GET /auth/me: %v", err)
	}
	var me auth.Me
	if err := res.Decode(&me); err != nil {
		c.Fatalf("%v", err)
	}
	if me.Identity == nil || me.Identity.Role != auth.RoleAdmin {
		c.Fatalf("with two comma-separated admins %s is not admin: %+v", login.AdminEmail, me.Identity)
	}
}

// rolesRestored goes back to one admin entry and checks the admin's role.
func (p *phase2) rolesRestored(c *labtest.C) {
	p.requireOIDC(c)
	env, err := login.AuthEnv([]string{login.AdminEmail}, []string{login.ViewerEmail})
	if err != nil {
		c.Fatalf("%v", err)
	}
	p2SetAuth(c, env, auth.ModeOIDC)
	p2AdminToken(c)
}

// upRerun re-runs bootyctl up with booty.env's own settings: the drop-in
// must survive it and keep Booty on OIDC. It records whether up kept a
// line it does not render, for item up-preserves-booty-env.
func (p *phase2) upRerun(c *labtest.C) {
	p.requireOIDC(c)
	l := c.Lab()
	origEnv := p2Read(c, login.BootyEnvFile)
	authEnv, dropIn := p2Read(c, login.AuthEnvFile), p2Read(c, login.DropInFile)
	args, err := login.UpArgs(origEnv)
	if err != nil {
		c.Fatalf("%s: %v", login.BootyEnvFile, err)
	}
	if !strings.HasSuffix(origEnv, "\n") {
		origEnv += "\n"
	}
	if err := p2WriteFile(c.Ctx(), l, login.BootyEnvFile, origEnv+login.UpProbeLine+"\n", 0o600); err != nil {
		c.Fatalf("%v", err)
	}
	defer func() {
		ctx, cancel := p2Cleanup(c)
		defer cancel()
		if err := p2WriteFile(ctx, l, login.BootyEnvFile, origEnv, 0o600); err != nil {
			c.Errorf("restore %s: %v", login.BootyEnvFile, err)
			return
		}
		if _, err := p2RestartBooty(ctx, l, auth.ModeOIDC); err != nil {
			c.Errorf("after restoring %s: %v", login.BootyEnvFile, err)
		}
	}()

	out, err := l.Node1.Bootyctl(c.Ctx(), append([]string{"up"}, args...)...)
	c.Artifact("up.txt", []byte(out))
	if err != nil {
		c.Fatalf("bootyctl up %s: %v", strings.Join(args, " "), err)
	}
	p.upRan = true
	p.envKept = slices.Contains(strings.Split(p2Read(c, login.BootyEnvFile), "\n"), login.UpProbeLine)
	if p2Read(c, login.AuthEnvFile) != authEnv {
		c.Errorf("bootyctl up changed %s", login.AuthEnvFile)
	}
	if p2Read(c, login.DropInFile) != dropIn {
		c.Errorf("bootyctl up changed %s", login.DropInFile)
	}
	if _, err := p2RestartBooty(c.Ctx(), l, auth.ModeOIDC); err != nil {
		c.Fatalf("booty on the booty.env of bootyctl up: %v", err)
	}
}

// upPreservesBootyEnv: bootyctl up keeps booty.env lines it does not
// render (B10).
func (p *phase2) upPreservesBootyEnv(c *labtest.C) {
	if !p.upRan {
		c.Skipf("bootyctl up did not run; see item up-rerun")
	}
	if !p.envKept {
		c.Fatalf("bootyctl up dropped %s from %s", login.UpProbeLine, login.BootyEnvFile)
	}
}

// viewer makes the viewer Dex's user: the UI hides actions, a mutation
// gets 403, and the audit log records it and the admin's change.
func (p *phase2) viewer(c *labtest.C) {
	p.requireOIDC(c)
	since := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	admin := p2API(c.Lab(), p2AdminToken(c))
	password, err := login.NewPassword()
	if err != nil {
		c.Fatalf("%v", err)
	}
	p.dexAdmin = false
	p2SetDexUser(c, login.ViewerEmail, password)
	res := c.Playwright("specs/viewer.spec.ts", map[string]string{
		"LAB_BOOTY_URL":    labenv.Node1Booty,
		"LAB_DEX_EMAIL":    login.ViewerEmail,
		"LAB_DEX_PASSWORD": password,
	})
	if !res.Passed {
		return
	}
	p2Audit(c, admin, url.Values{"user": {login.ViewerEmail}, "route": {"/fleet/token"}, "result": {"denied"}, "since": {since}},
		func(e auth.AuditEntry) bool {
			return e.Role == auth.RoleViewer && e.Status == http.StatusForbidden && e.Method == http.MethodPost && e.Auth == "session"
		})
	p2Audit(c, admin, url.Values{"user": {login.AdminEmail}, "route": {"/platform/config"}, "result": {"ok"}, "since": {since}},
		func(e auth.AuditEntry) bool {
			return e.Role == auth.RoleAdmin && e.Method == http.MethodPost && e.Auth == "bearer"
		})
}

// roleNoneHidesActions logs in a user without a role (A5).
func (p *phase2) roleNoneHidesActions(c *labtest.C) {
	p.requireOIDC(c)
	password, err := login.NewPassword()
	if err != nil {
		c.Fatalf("%v", err)
	}
	p.dexAdmin = false
	p2SetDexUser(c, login.NoRoleEmail, password)
	c.Playwright("specs/role-none.spec.ts", map[string]string{
		"LAB_BOOTY_URL":    labenv.Node1Booty,
		"LAB_DEX_EMAIL":    login.NoRoleEmail,
		"LAB_DEX_PASSWORD": password,
	})
}

// restoreAdmin makes the admin Dex's user again; later phases log in as it.
func (p *phase2) restoreAdmin(c *labtest.C) {
	p.requireOIDC(c)
	email, password := p2AdminCredentials(c)
	p2SetDexUser(c, email, password)
	p.dexAdmin = true
}

// logout: the UI's Log out ends the session and lands on the logged-out
// page, which starts no new login (A2).
func (p *phase2) logout(c *labtest.C) {
	p.requireOIDC(c)
	if !p.dexAdmin {
		c.Skipf("Dex's static user is not the admin; see item restore-admin")
	}
	email, password := p2AdminCredentials(c)
	c.Playwright("specs/logout.spec.ts", map[string]string{
		"LAB_BOOTY_URL":    labenv.Node1Booty,
		"LAB_DEX_EMAIL":    email,
		"LAB_DEX_PASSWORD": password,
	})
}

// tokenRefresh forces the cached expiry into the past: the next call
// refreshes. It leaves node1 logged in as the admin for later phases.
func (p *phase2) tokenRefresh(c *labtest.C) {
	p.requireOIDC(c)
	l := c.Lab()
	email, _ := p2AdminCredentials(c)
	before := p2Cache(c)
	if _, err := l.Node1.Run(c.Ctx(), login.ExpireCacheScript(labenv.RemoteTokenCache)); err != nil {
		c.Fatalf("expire the cached login: %v", err)
	}
	expired, err := time.Parse(time.RFC3339, login.ExpiredAt)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if got := p2Cache(c).Expiry; !got.Equal(expired) {
		c.Fatalf("cached expiry after the edit is %s, want %s", got, login.ExpiredAt)
	}
	if w := p2Whoami(c); w.User != email || w.Role != auth.RoleAdmin.String() {
		c.Errorf("bootyctl whoami after the refresh: %s with role %s, want %s with role admin", w.User, w.Role, email)
	}
	after := p2Cache(c)
	if after.IDToken == before.IDToken {
		c.Errorf("bootyctl did not replace the expired ID token")
	}
	if time.Until(after.Expiry) <= time.Minute {
		c.Errorf("refreshed ID token expires at %s", after.Expiry)
	}
	if after.RefreshToken == "" {
		c.Errorf("the refresh left no refresh token in the cache")
	}
	out, err := l.Node1.Run(c.Ctx(), "stat -c %a "+labenv.ShellQuote(labenv.RemoteTokenCache))
	if err != nil {
		c.Fatalf("%v", err)
	}
	if got := strings.TrimSpace(out); got != "600" {
		c.Errorf("mode of %s after the refresh: %s, want 600", labenv.RemoteTokenCache, got)
	}
}
