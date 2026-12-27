package main

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/auth/authtest"
	"github.com/jeefy/booty/pkg/config"
)

// TestNewAuthenticatorSplitsRoleEnvOnCommasAndSpaces: BOOTY_AUTH* and
// BOOTY_OIDCSCOPES are lists split on commas and whitespace (A3). Not
// parallel: it changes viper and the default logger.
func TestNewAuthenticatorSplitsRoleEnvOnCommasAndSpaces(t *testing.T) {
	config.LoadConfig()
	p := authtest.New(t)
	setFlag(t, config.DataDir, t.TempDir())
	setFlag(t, config.Auth, "oidc")
	setFlag(t, config.OIDCIssuer, p.Issuer())
	setFlag(t, config.OIDCClientID, "booty")
	t.Setenv("BOOTY_AUTHADMINS", "user:a@x,user:b@x")
	t.Setenv("BOOTY_AUTHOPERATORS", "ops,devs")
	t.Setenv("BOOTY_AUTHVIEWERS", "viewers, user:v@x")
	t.Setenv("BOOTY_OIDCSCOPES", "openid,email groups")
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a, err := newAuthenticator()
	if err != nil {
		t.Fatal(err)
	}
	m := a.Mapping()
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"admins", m.Admin, []string{"user:a@x", "user:b@x"}},
		{"operators", m.Operator, []string{"ops", "devs"}},
		{"viewers", m.Viewer, []string{"viewers", "user:v@x"}},
		{"scopes", a.ClientConfig(context.Background()).Scopes, []string{"openid", "email", "groups", "offline_access"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	out := buf.String()
	if strings.Contains(out, "no --authAdmins") {
		t.Errorf("warned about missing admins: %s", out)
	}
	for _, want := range []string{`admins="[user:a@x user:b@x]"`, `operators="[ops devs]"`, `viewers="[viewers user:v@x]"`, `scopes="[openid email groups]"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the startup line lacks %s: %s", want, out)
		}
	}
}
