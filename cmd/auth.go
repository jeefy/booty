package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
)

// authMode resolves --auth: empty means oidc when an issuer is set.
func authMode() string {
	m := strings.ToLower(strings.TrimSpace(viper.GetString(config.Auth)))
	if m == "" {
		if viper.GetString(config.OIDCIssuer) != "" {
			return auth.ModeOIDC
		}
		return auth.ModeNone
	}
	return m
}

// newAuthenticator builds the API authenticator from the flags. The
// session key and audit log live under <dataDir>/auth/.
func newAuthenticator() (*auth.Authenticator, error) {
	dir := filepath.Join(viper.GetString(config.DataDir), config.AuthDir)
	audit := auth.NewAuditLog(filepath.Join(dir, "audit.jsonl"), 0)
	mode := authMode()
	if mode == auth.ModeNone {
		explicit := viper.GetString(config.Auth) != ""
		slog.Warn("!!! API AUTHENTICATION IS DISABLED (--auth=none) !!! Anyone who can reach the HTTP port can change hosts, the platform, apps and ZFS and download the cluster admin kubeconfig. Configure OIDC (docs/auth.md).", "explicit", explicit)
		return auth.New(auth.Config{Mode: auth.ModeNone}, audit)
	}
	secret := viper.GetString(config.OIDCClientSecret)
	if f := viper.GetString(config.OIDCClientSecretFile); f != "" {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("--oidcClientSecretFile: %w", err)
		}
		secret = strings.TrimSpace(string(data))
	}
	def, err := auth.ParseRole(viper.GetString(config.AuthDefaultRole))
	if err != nil {
		return nil, fmt.Errorf("--authDefaultRole: %w", err)
	}
	key, err := auth.LoadOrCreateKey(filepath.Join(dir, "session.key"))
	if err != nil {
		return nil, fmt.Errorf("auth session key: %w", err)
	}
	a, err := auth.New(auth.Config{
		Mode:         mode,
		Issuer:       viper.GetString(config.OIDCIssuer),
		ClientID:     viper.GetString(config.OIDCClientID),
		ClientSecret: secret,
		CLIClientID:  viper.GetString(config.OIDCCLIClientID),
		Scopes:       viper.GetStringSlice(config.OIDCScopes),
		PublicURL:    viper.GetString(config.AuthPublicURL),
		SessionTTL:   viper.GetDuration(config.AuthSessionTTL),
		SessionKey:   key,
		Mapping: auth.Mapping{
			Admin:         viper.GetStringSlice(config.AuthAdmins),
			Operator:      viper.GetStringSlice(config.AuthOperators),
			Viewer:        viper.GetStringSlice(config.AuthViewers),
			Default:       def,
			GroupsClaim:   viper.GetString(config.OIDCGroupsClaim),
			UsernameClaim: viper.GetString(config.OIDCUsernameClaim),
		},
	}, audit)
	if err != nil {
		return nil, err
	}
	if len(viper.GetStringSlice(config.AuthAdmins)) == 0 {
		slog.Warn("--auth=oidc with no --authAdmins: nobody can read the audit log or download the kubeconfig")
	}
	slog.Info("API authentication enabled", "issuer", viper.GetString(config.OIDCIssuer), "clientID", viper.GetString(config.OIDCClientID))
	return a, nil
}
