package login

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"golang.org/x/crypto/bcrypt"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/server"
)

func TestConstantsMatchBooty(t *testing.T) {
	var st platform.State
	st.Networking.Exposure = platform.ExposureCustom
	st.Networking.Domain = labenv.LabDomain
	for _, c := range []struct{ name, got, want string }{
		{"Issuer", Issuer, st.DexIssuer()},
		{"WebClientID", WebClientID, platform.DexWebClientID},
		{"CLIClientID", CLIClientID, platform.DexCLIClientID},
		{"BootyEnvFile", BootyEnvFile, platform.DefaultEnvFile},
		{"BootyUnit", BootyUnit, platform.BootyServiceUnit},
		{"BootyBin", BootyBin, platform.VarLib.BootyBin()},
		{"NotifyTokenFile", NotifyTokenFile, path.Join(platform.DefaultDataDir, config.AuthDir, "notify.token")},
		{"CallbackURL", CallbackURL, labenv.Node1Booty + "/auth/callback"},
		{"DexClientSecret", DexClientSecret, platform.DexClientSecretName},
		{"NotifyNamespace", NotifyNamespace, server.NotifyTokenNamespace},
		{"NotifySecret", NotifySecret, server.NotifyTokenSecret},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

func TestDexUsersPassBootyValidation(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{AdminEmail, ViewerEmail, NoRoleEmail, SecondAdminEmail} {
		d := platform.DexConfig{Enabled: true, BootyURL: labenv.Node1Booty, AdminEmail: email, AdminPasswordHash: hash}
		if err := platform.ValidateAddons(platform.AddonsConfig{Dex: d}); err != nil {
			t.Errorf("dex static user %s: %v", email, err)
		}
	}
}

func TestAuthEnvReachesBootyConfig(t *testing.T) {
	env, err := AuthEnv([]string{AdminEmail}, []string{ViewerEmail})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(env, "# ") || !strings.HasSuffix(env, "\n") {
		t.Fatalf("AuthEnv must start with a comment and end with a newline:\n%s", env)
	}
	for _, line := range strings.Split(strings.TrimSpace(env), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(k, "BOOTY_") {
			t.Fatalf("line %q is not BOOTY_KEY=VALUE", line)
		}
		t.Setenv(k, v)
	}
	viper.Reset()
	t.Cleanup(viper.Reset)
	config.LoadConfig()
	for _, c := range []struct{ key, want string }{
		{config.Auth, auth.ModeOIDC},
		{config.OIDCIssuer, Issuer},
		{config.OIDCClientID, WebClientID},
		{config.OIDCClientSecretFile, ClientSecretFile},
		{config.OIDCCLIClientID, CLIClientID},
		{config.AuthPublicURL, labenv.Node1Booty},
	} {
		if got := viper.GetString(c.key); got != c.want {
			t.Errorf("viper %s = %q, want %q", c.key, got, c.want)
		}
	}
	m := auth.Mapping{
		Admin:  viper.GetStringSlice(config.AuthAdmins),
		Viewer: viper.GetStringSlice(config.AuthViewers),
	}
	for _, c := range []struct {
		user string
		want auth.Role
	}{{AdminEmail, auth.RoleAdmin}, {ViewerEmail, auth.RoleViewer}, {NoRoleEmail, auth.RoleNone}} {
		if got := m.RoleFor(c.user, nil); got != c.want {
			t.Errorf("RoleFor(%s) = %s, want %s", c.user, got, c.want)
		}
	}
}

func TestAuthEnvJoinsEntriesWithCommas(t *testing.T) {
	env, err := AuthEnv([]string{AdminEmail, SecondAdminEmail}, []string{ViewerEmail})
	if err != nil {
		t.Fatal(err)
	}
	want := "BOOTY_AUTHADMINS=user:" + AdminEmail + ",user:" + SecondAdminEmail + "\n"
	if !strings.Contains(env, want) {
		t.Errorf("AuthEnv lacks %q:\n%s", want, env)
	}
}

func TestAuthEnvRejects(t *testing.T) {
	for name, c := range map[string]struct{ admins, viewers []string }{
		"no admin":       {nil, []string{ViewerEmail}},
		"no viewer":      {[]string{AdminEmail}, nil},
		"newline":        {[]string{"a@b.test\nBOOTY_AUTH=none"}, []string{ViewerEmail}},
		"comma in email": {[]string{"a@b.test,user:c@d.test"}, []string{ViewerEmail}},
		"uppercase":      {[]string{"Admin@b.test"}, []string{ViewerEmail}},
	} {
		if _, err := AuthEnv(c.admins, c.viewers); err == nil {
			t.Errorf("%s: AuthEnv accepted %q / %q", name, c.admins, c.viewers)
		}
	}
}

func TestNoAuthEnvAndDropIn(t *testing.T) {
	if !strings.HasSuffix(NoAuthEnv, "\nBOOTY_AUTH=none\n") {
		t.Errorf("NoAuthEnv = %q", NoAuthEnv)
	}
	if DropIn != "[Service]\nEnvironmentFile="+AuthEnvFile+"\n" {
		t.Errorf("DropIn = %q", DropIn)
	}
	if path.Dir(DropInFile) != "/etc/systemd/system/"+BootyUnit+".d" {
		t.Errorf("DropInFile %s is not a drop-in of %s", DropInFile, BootyUnit)
	}
}

func TestHasNoAuthWarning(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	log.Info("Starting Booty")
	log.Warn(NoAuthWarning+" Anyone who can reach the HTTP port can change hosts.", "explicit", true)
	journal := buf.String()
	if !HasNoAuthWarning(journal, true) {
		t.Errorf("explicit warning not found in:\n%s", journal)
	}
	if HasNoAuthWarning(journal, false) {
		t.Errorf("implicit warning found in:\n%s", journal)
	}
	if HasNoAuthWarning("level=INFO msg=\"API authentication enabled\"\n", true) {
		t.Error("warning found in a journal without it")
	}
}

func TestExpireCacheScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("GNU sed only")
	}
	future := time.Now().Add(23 * time.Hour).Truncate(time.Second)
	cache := map[string]CachedToken{
		labenv.Node1Booty:   {IDToken: "a.b.c", RefreshToken: "r1", Expiry: future, ClientID: CLIClientID, TokenURL: Issuer + "/token"},
		"http://other:8080": {IDToken: "d.e.f", Expiry: future, ClientID: CLIClientID, TokenURL: Issuer + "/token"},
	}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("bash", "-c", ExpireCacheScript(file)).CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseTokenCache(raw)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := time.Parse(time.RFC3339, ExpiredAt)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range cache {
		want.Expiry = expired
		if g := got[k]; g.IDToken != want.IDToken || g.RefreshToken != want.RefreshToken || !g.Expiry.Equal(want.Expiry) {
			t.Errorf("%s: got %+v, want %+v", k, g, want)
		}
	}
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o after sed -i, want 600", fi.Mode().Perm())
	}
}

func TestParseDevicePrompt(t *testing.T) {
	long := "Open " + Issuer + "/device?user_code=ABCD-EFGH\n(or " + Issuer + "/device and enter code ABCD-EFGH)\n"
	short := "Open " + Issuer + "/device and enter code WXYZ-QRST\n"
	for _, c := range []struct {
		name, out string
		want      DevicePrompt
		ok        bool
	}{
		{"complete", long, DevicePrompt{URI: Issuer + "/device", Complete: Issuer + "/device?user_code=ABCD-EFGH", UserCode: "ABCD-EFGH"}, true},
		{"short", short, DevicePrompt{URI: Issuer + "/device", UserCode: "WXYZ-QRST"}, true},
		{"after other output", "Warning: something\n" + long, DevicePrompt{URI: Issuer + "/device", Complete: Issuer + "/device?user_code=ABCD-EFGH", UserCode: "ABCD-EFGH"}, true},
		{"first line only", "Open " + Issuer + "/device?user_code=ABCD-EFGH\n", DevicePrompt{}, false},
		{"partial second line", "Open " + Issuer + "/device?user_code=ABCD-EFGH\n(or " + Issuer + "/device and enter co", DevicePrompt{}, false},
		{"empty", "", DevicePrompt{}, false},
	} {
		got, ok := ParseDevicePrompt(c.out)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %+v, %t; want %+v, %t", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestDevicePromptCheck(t *testing.T) {
	good := DevicePrompt{URI: Issuer + "/device", Complete: Issuer + "/device?user_code=ABCD-EFGH", UserCode: "ABCD-EFGH"}
	if err := good.Check(Issuer); err != nil {
		t.Errorf("good prompt: %v", err)
	}
	for name, p := range map[string]DevicePrompt{
		"foreign uri":      {URI: "https://evil.example/device", UserCode: "ABCD-EFGH"},
		"prefix trick":     {URI: Issuer + ".evil.example/device", UserCode: "ABCD-EFGH"},
		"foreign complete": {URI: Issuer + "/device", Complete: "https://evil.example/device", UserCode: "ABCD-EFGH"},
		"bad code":         {URI: Issuer + "/device", UserCode: "AB'CD"},
		"no code":          {URI: Issuer + "/device"},
	} {
		if err := p.Check(Issuer); err == nil {
			t.Errorf("%s: Check accepted %+v", name, p)
		}
	}
}

func TestParseWhoami(t *testing.T) {
	out := "Server:  http://10.77.0.11:8080\nUser:    admin@lab.booty.test\nRole:    admin\nGroups:  \n"
	w, err := ParseWhoami(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Whoami{Server: labenv.Node1Booty, User: AdminEmail, Role: "admin"}); !whoamiEqual(w, want) {
		t.Errorf("got %+v, want %+v", w, want)
	}
	w, err = ParseWhoami("Server:  http://10.77.0.11:8080\nUser:    v@x\nRole:    viewer\nGroups:  a, b c\n")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.Groups, []string{"a", "b c"}) {
		t.Errorf("groups = %q", w.Groups)
	}
	if _, err := ParseWhoami("Server:  http://10.77.0.11:8080\nNot logged in; run `bootyctl login`\n"); err != ErrNotLoggedIn {
		t.Errorf("not logged in: err = %v", err)
	}
	if _, err := ParseWhoami("Server:  http://10.77.0.11:8080\nAuth:    disabled (--auth=none): every caller is admin\n"); err == nil {
		t.Error("auth disabled: no error")
	}
	for _, bad := range []string{"", "Server:  x\nUser:    y\n", "Server:  x\nUser:    y\nRole:    admin\nSurprise: z\n"} {
		if _, err := ParseWhoami(bad); err == nil {
			t.Errorf("ParseWhoami(%q) accepted it", bad)
		}
	}
}

func whoamiEqual(a, b Whoami) bool {
	return a.Server == b.Server && a.User == b.User && a.Role == b.Role && slices.Equal(a.Groups, b.Groups)
}

func TestParseTokenCache(t *testing.T) {
	expiry := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	data := []byte(`{
  "http://10.77.0.11:8080": {
    "idToken": "h.p.s",
    "refreshToken": "rt",
    "expiry": "2026-12-22T10:00:00Z",
    "clientID": "bootyctl",
    "tokenURL": "https://dex.lab.booty.test/token"
  }
}`)
	m, err := ParseTokenCache(data)
	if err != nil {
		t.Fatal(err)
	}
	want := CachedToken{IDToken: "h.p.s", RefreshToken: "rt", Expiry: expiry, ClientID: CLIClientID, TokenURL: Issuer + "/token"}
	if got := m[labenv.Node1Booty]; got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for _, bad := range []string{`{"x": {"idToken": "secret-value", "extra": 1}}`, `{"x": {}} trailing`, `[]`, `not json secret-value`} {
		_, err := ParseTokenCache([]byte(bad))
		if err == nil {
			t.Errorf("ParseTokenCache(%q) accepted it", bad)
			continue
		}
		if strings.Contains(err.Error(), "secret-value") {
			t.Errorf("error %q echoes the cache", err)
		}
	}
}

func TestParseFleetToken(t *testing.T) {
	out := "Token:        bt_abc-123.XYZ\nExpires At:   2026-12-21T19:00:00Z\nJoin Command: bootyctl join http://10.77.0.11:8080 --token bt_abc-123.XYZ\n"
	tok, err := ParseFleetToken(out)
	if err != nil || tok != "bt_abc-123.XYZ" {
		t.Errorf("ParseFleetToken = %q, %v", tok, err)
	}
	if _, err := ParseFleetToken("Revoked all active fleet enrollment tokens.\n"); err == nil {
		t.Error("no Token line: no error")
	}
}

func TestNotifyToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "auth", "notify.token")
	key, err := auth.LoadOrCreateKey(file)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := NotifyToken(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if tok != hex.EncodeToString(key) {
		t.Errorf("NotifyToken = %q, want the hex of the key", tok)
	}
	if tok, err := NotifyToken(strings.ToUpper(hex.EncodeToString(key))); err != nil || tok != hex.EncodeToString(key) {
		t.Errorf("uppercase file: %q, %v", tok, err)
	}
	for _, bad := range []string{"", "zz", hex.EncodeToString(make([]byte, 31))} {
		if _, err := NotifyToken(bad); err == nil {
			t.Errorf("NotifyToken(%q) accepted it", bad)
		}
	}
}

func TestNewPasswordAndHash(t *testing.T) {
	bcryptRe := regexp.MustCompile(`^\$2[aby]\$\d\d\$[./A-Za-z0-9]{53}$`) // pkg/platform/dex.go
	seen := map[string]bool{}
	for range 3 {
		pw, err := NewPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) != 32 || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(pw) || seen[pw] {
			t.Errorf("NewPassword = %q", pw)
		}
		seen[pw] = true
		hash, err := HashPassword(pw)
		if err != nil {
			t.Fatal(err)
		}
		if !bcryptRe.MatchString(hash) || !strings.HasPrefix(hash, "$2a$10$") {
			t.Errorf("HashPassword = %q", hash)
		}
		if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)); err != nil {
			t.Errorf("hash does not match the password: %v", err)
		}
	}
}

func TestBuffer(t *testing.T) {
	var b Buffer
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_, _ = b.Write([]byte("x"))
				_ = b.String()
			}
		}()
	}
	wg.Wait()
	if n := len(b.String()); n != 800 {
		t.Errorf("len = %d, want 800", n)
	}
}

func TestUpArgs(t *testing.T) {
	env := platform.RenderBootyEnv(platform.BootyServiceConfig{
		ServerIP: "10.77.0.11", HTTPPort: 8080, ControlPlaneEndpoint: "10.77.0.11",
		PlatformMode: platform.ModeSolo, K0sVersion: "v1.36.4+k0s.0",
	}) + "\n# added by hand\nBOOTY_LABPROBE=keep\n"
	got, err := UpArgs(env)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--endpoint", "10.77.0.11", "--http-port", "8080", "--data-dir", platform.DefaultDataDir, "--cni", "cilium", "--k0s-version", "v1.36.4+k0s.0"}
	if !slices.Equal(got, want) {
		t.Errorf("UpArgs = %q, want %q", got, want)
	}
	for _, bad := range []string{"BOOTY_DATADIR=/var/lib/booty\n", env + "not a key value line\n"} {
		if _, err := UpArgs(bad); err == nil {
			t.Errorf("UpArgs accepted %q", bad)
		}
	}
}
