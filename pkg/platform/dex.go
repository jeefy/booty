package platform

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k8s"
)

// DexChartVersion is the pinned Dex Helm chart (Renovate bumps the Argo CD
// Application's targetRevision).
const DexChartVersion = "0.26.0"

// Dex client IDs Booty and bootyctl use; --oidcClientID/--oidcCLIClientID
// must match.
const (
	DexWebClientID = "booty"
	DexCLIClientID = "bootyctl"
	// DexClientSecretName holds the web client's secret (key clientSecret)
	// in the dex namespace; Booty writes it, Dex reads it as an env var.
	DexClientSecretName = "booty-oidc-client"
	// DexConnectorSecretName holds the upstream connector's client secret
	// (key clientSecret).
	DexConnectorSecretName = "dex-connector"
)

// DexConfig is the optional bundled Dex OIDC provider for Booty's login.
type DexConfig struct {
	Enabled bool `json:"enabled"`
	// Issuer is Dex's external URL (default https://dex.<domain>); it is
	// what --oidcIssuer must be set to.
	Issuer string `json:"issuer,omitempty"`
	// BootyURL is Booty's external URL (redirect URI <BootyURL>/auth/callback).
	BootyURL string `json:"bootyURL,omitempty"`
	// AdminEmail/AdminPasswordHash define one static (password DB) user.
	// The hash is bcrypt (htpasswd -nbBC 10 "" pw | cut -d: -f2); the
	// plain password is never stored. Static users carry no groups: map
	// them with --authAdmins=user:<email>.
	AdminEmail        string `json:"adminEmail,omitempty"`
	AdminPasswordHash string `json:"adminPasswordHash,omitempty"`
	// Connector is an optional upstream identity provider (github, gitlab,
	// google, oidc, ldap, ...). Its client secret lives in Secret
	// dex/dex-connector and is referenced as $DEX_CONNECTOR_CLIENT_SECRET.
	Connector *DexConnector `json:"connector,omitempty"`
}

// DexConnector is one Dex connector; Config holds its non-secret settings
// (clientID, orgs, issuer, ...), rendered as strings.
type DexConnector struct {
	Type   string            `json:"type"`
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Config map[string]string `json:"config,omitempty"`
}

var (
	bcryptRe  = regexp.MustCompile(`^\$2[aby]\$\d\d\$[./A-Za-z0-9]{53}$`)
	dexIDRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	dexKeyRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	emailLike = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
)

// DexIssuer is the effective issuer URL.
func (st State) DexIssuer() string {
	if st.Addons.Dex.Issuer != "" {
		return strings.TrimRight(st.Addons.Dex.Issuer, "/")
	}
	return "https://" + st.ServiceHost("dex")
}

func validateDex(d DexConfig) error {
	for _, kv := range [][2]string{{"dex.issuer", d.Issuer}, {"dex.bootyURL", d.BootyURL}, {"dex.adminEmail", d.AdminEmail}} {
		if err := rejectControlChars(kv[0], kv[1]); err != nil {
			return err
		}
	}
	if !d.Enabled {
		return nil
	}
	if d.Issuer != "" {
		if u, err := url.Parse(d.Issuer); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("dex.issuer %q must be an http(s) URL", d.Issuer)
		}
	}
	if u, err := url.Parse(d.BootyURL); d.BootyURL == "" || err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("dex needs bootyURL (Booty's external http(s) URL, for the login redirect)")
	}
	if (d.AdminEmail == "") != (d.AdminPasswordHash == "") {
		return errors.New("dex adminEmail and adminPasswordHash go together")
	}
	if d.AdminEmail != "" && !emailLike.MatchString(d.AdminEmail) {
		return fmt.Errorf("dex adminEmail %q is not an email address", d.AdminEmail)
	}
	if d.AdminPasswordHash != "" && !bcryptRe.MatchString(d.AdminPasswordHash) {
		return errors.New("dex adminPasswordHash must be a bcrypt hash ($2y$10$...), not a password")
	}
	if c := d.Connector; c != nil {
		if !dexIDRe.MatchString(c.Type) || !dexIDRe.MatchString(c.ID) || strings.TrimSpace(c.Name) == "" {
			return errors.New("dex connector needs a type, an id (lowercase) and a name")
		}
		for k, v := range c.Config {
			if !dexKeyRe.MatchString(k) {
				return fmt.Errorf("dex connector config key %q is invalid", k)
			}
			if strings.EqualFold(k, "clientSecret") {
				return errors.New("dex connector clientSecret goes in Secret dex/dex-connector, not the config")
			}
			if err := rejectControlChars("dex.connector."+k, v); err != nil {
				return err
			}
		}
	}
	if d.AdminEmail == "" && d.Connector == nil {
		return errors.New("dex needs a static admin (adminEmail+adminPasswordHash) or a connector")
	}
	return nil
}

func yamlQuote(s string) string { return fmt.Sprintf("%q", s) }

func renderDexValues(st State) string {
	d := st.Addons.Dex
	fleet := st.Addons.Fleet.Enabled && st.FleetUsesBundledDex()
	fleetEnv := ""
	if fleet {
		fleetEnv = "  - name: FLIGHTCTL_OIDC_CLIENT_SECRET\n    valueFrom:\n      secretKeyRef:\n        name: " + FleetDexClientSecretName + "\n        key: clientSecret\n        optional: true\n"
	}
	grant, fleetClient := "", ""
	if fleet {
		grant = "      - client_credentials\n"
		fleetClient = renderDexFleetClient(st)
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Rendered by Booty (addons.dex). Edits are overwritten on the next sync.
envVars:
  - name: BOOTY_OIDC_CLIENT_SECRET
    valueFrom:
      secretKeyRef:
        name: %s
        key: clientSecret
  - name: DEX_CONNECTOR_CLIENT_SECRET
    valueFrom:
      secretKeyRef:
        name: %s
        key: clientSecret
        optional: true
%sconfig:
  issuer: %s
  storage:
    type: kubernetes
    config:
      inCluster: true
  oauth2:
    skipApprovalScreen: true
    responseTypes: ["code"]
    grantTypes:
      - authorization_code
      - refresh_token
      - urn:ietf:params:oauth:grant-type:device_code
%s  enablePasswordDB: %t
  staticClients:
    - id: %s
      name: Booty
      secretEnv: BOOTY_OIDC_CLIENT_SECRET
      redirectURIs:
        - %s
    - id: %s
      name: bootyctl
      public: true
%s`, DexClientSecretName, DexConnectorSecretName, fleetEnv, yamlQuote(st.DexIssuer()), grant, d.AdminEmail != "",
		DexWebClientID, yamlQuote(strings.TrimRight(d.BootyURL, "/")+"/auth/callback"), DexCLIClientID, fleetClient)
	if d.AdminEmail != "" {
		fmt.Fprintf(&b, `  staticPasswords:
    - email: %s
      hash: %s
      username: admin
      userID: booty-admin
`, yamlQuote(d.AdminEmail), yamlQuote(d.AdminPasswordHash))
	}
	if c := d.Connector; c != nil {
		fmt.Fprintf(&b, "  connectors:\n    - type: %s\n      id: %s\n      name: %s\n      config:\n        clientSecret: $DEX_CONNECTOR_CLIENT_SECRET\n", c.Type, c.ID, yamlQuote(c.Name))
		keys := make([]string, 0, len(c.Config))
		for k := range c.Config {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "        %s: %s\n", k, yamlQuote(c.Config[k]))
		}
	}
	return b.String()
}

func renderDexFiles(repoURL string, st State) map[string][]byte {
	host := st.ServiceHost("dex")
	if u, err := url.Parse(st.DexIssuer()); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	return map[string][]byte{
		"argocd-apps/dex.yaml":          []byte(renderMultiSourceApp("dex", "dex", "https://charts.dexidp.io", "dex", DexChartVersion, repoURL, "dex/values.yaml")),
		"dex/values.yaml":               []byte(renderDexValues(st)),
		"envoy-gateway/routes/dex.yaml": []byte(RenderHTTPRoute("dex", "dex", "dex", 5556, host)),
	}
}

var dexFiles = []string{"argocd-apps/dex.yaml", "dex/values.yaml", "envoy-gateway/routes/dex.yaml"}

// SyncDexSecrets writes the Booty web client's secret (and, when given,
// the connector's client secret) into the dex namespace.
func SyncDexSecrets(ctx context.Context, client *k8s.Client, bootySecret, connectorSecret string) error {
	if client == nil {
		return errors.New("kubernetes client unavailable for Dex secrets")
	}
	if err := client.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: dex\n"), "booty"); err != nil {
		return fmt.Errorf("ensuring dex namespace: %w", err)
	}
	if err := client.UpsertSecret(ctx, k8s.Secret{Namespace: "dex", Name: DexClientSecretName, Data: map[string][]byte{"clientSecret": []byte(bootySecret)}}); err != nil {
		return fmt.Errorf("upserting dex/%s: %w", DexClientSecretName, err)
	}
	if connectorSecret != "" {
		if err := client.UpsertSecret(ctx, k8s.Secret{Namespace: "dex", Name: DexConnectorSecretName, Data: map[string][]byte{"clientSecret": []byte(connectorSecret)}}); err != nil {
			return fmt.Errorf("upserting dex/%s: %w", DexConnectorSecretName, err)
		}
	}
	return nil
}
