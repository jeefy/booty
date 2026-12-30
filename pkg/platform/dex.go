package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"gopkg.in/yaml.v3"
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

// DexConnector is one Dex connector. Config holds its settings other than
// clientSecret (clientID, orgs, issuer, ...) as JSON values, and Dex's config
// gets them with their types: a list stays a list, a bool a bool.
type DexConnector struct {
	Type   string             `json:"type"`
	ID     string             `json:"id"`
	Name   string             `json:"name"`
	Config DexConnectorConfig `json:"config,omitempty"`
}

// DexConnectorConfig is a connector's settings: strings, numbers
// (json.Number or float64), bools, null, lists ([]any) and objects
// (map[string]any).
type DexConnectorConfig map[string]any

// UnmarshalJSON keeps numbers as json.Number, so Dex gets an integer as
// written, not as a float.
func (c *DexConnectorConfig) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return err
	}
	*c = m
	return nil
}

// clone copies c with every list and object in it.
func (c DexConnectorConfig) clone() DexConnectorConfig {
	if c == nil {
		return nil
	}
	out := make(DexConnectorConfig, len(c))
	for k, v := range c {
		out[k] = cloneJSONValue(v)
	}
	return out
}

func cloneJSONValue(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneJSONValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cloneJSONValue(e)
		}
		return out
	}
	return v
}

// RedactedValue stands for each value State.Redacted hides. GET /config
// masks secret settings the same way.
const RedactedValue = "••••"

// Redacted returns st as a caller below the admin role may read it. The
// email and the password hash of Dex's static user each read RedactedValue
// when set and stay empty when not, so the caller still sees whether Dex
// has a static user (A12). Every value in the Dex connector's config, at
// any depth, reads RedactedValue, because it holds connector secrets such
// as LDAP's bindPW; the keys, and the lists and objects around the values,
// stay (A11). Redacted masks nothing else: every other field of st comes
// back as it is. It never writes through st, so st and the state it came
// from are unchanged: a masked connector and its config are new copies,
// and without a connector config the result shares st's connector.
func (st State) Redacted() State {
	if st.Addons.Dex.AdminEmail != "" {
		st.Addons.Dex.AdminEmail = RedactedValue
	}
	if st.Addons.Dex.AdminPasswordHash != "" {
		st.Addons.Dex.AdminPasswordHash = RedactedValue
	}
	c := st.Addons.Dex.Connector
	if c == nil || c.Config == nil {
		return st
	}
	cc := *c
	cc.Config = make(DexConnectorConfig, len(c.Config))
	for k, v := range c.Config {
		cc.Config[k] = redactJSONValue(v)
	}
	st.Addons.Dex.Connector = &cc
	return st
}

// redactJSONValue copies v with every value in it that is not a list or an
// object replaced by RedactedValue.
func redactJSONValue(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = redactJSONValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = redactJSONValue(e)
		}
		return out
	}
	return RedactedValue
}

// dexConfigMaxDepth caps the levels of a connector config value; each list,
// object and scalar counts as one level.
const dexConfigMaxDepth = 10

// validateDexConfigValue checks one connector config value at nesting
// depth: strings and keys have no control characters, and every value is a
// JSON value.
func validateDexConfigValue(field string, v any, depth int) error {
	if depth > dexConfigMaxDepth {
		return fmt.Errorf("%s nests deeper than %d levels", field, dexConfigMaxDepth)
	}
	switch x := v.(type) {
	case nil, bool, json.Number, float64:
		return nil
	case string:
		return rejectControlChars(field, x)
	case []any:
		for i, e := range x {
			if err := validateDexConfigValue(fmt.Sprintf("%s[%d]", field, i), e, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for k, e := range x {
			if err := rejectControlChars(field+" key", k); err != nil {
				return err
			}
			if err := validateDexConfigValue(field+"."+k, e, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("%s holds a %T, not a JSON value", field, v)
}

// dexYAMLValue is v converted for yaml.v3: each json.Number in it becomes
// an int64 or a float64; a number out of float64 range stays a string.
func dexYAMLValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dexYAMLValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = dexYAMLValue(e)
		}
		return out
	}
	return v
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
			if err := validateDexConfigValue("dex.connector."+k, v, 1); err != nil {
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
		fmt.Fprintf(&b, "  connectors:\n    - type: %s\n      id: %s\n      name: %s\n      config:\n", c.Type, c.ID, yamlQuote(c.Name))
		b.WriteString(renderDexConnectorConfig(c.Config))
	}
	return b.String()
}

// renderDexConnectorConfig renders a connector's config, with clientSecret
// read from the connector Secret, as YAML indented under "config:". yaml.v3
// sorts the keys and quotes a string that would read as another type.
func renderDexConnectorConfig(cfg DexConnectorConfig) string {
	m := map[string]any{"clientSecret": "$DEX_CONNECTOR_CLIENT_SECRET"}
	for k, v := range cfg {
		if k != "clientSecret" {
			m[k] = dexYAMLValue(v)
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	// The map holds only strings, numbers, bools, nil, lists and maps,
	// which always encode.
	_ = enc.Encode(m)
	_ = enc.Close()
	var b strings.Builder
	for _, line := range strings.SplitAfter(strings.TrimSuffix(out.String(), "\n"), "\n") {
		b.WriteString("        " + line)
	}
	return b.String() + "\n"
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
