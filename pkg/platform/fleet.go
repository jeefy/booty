package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
)

// FleetChartVersion is the pinned Flight Control Helm chart
// (oci://quay.io/flightctl/charts/flightctl); Renovate bumps the Argo CD
// Application's targetRevision.
const FleetChartVersion = "1.4.1"

// Telemetry and image-check charts (Renovate bumps the Applications).
const (
	OTelCollectorChartVersion = "0.184.1"
	OTelCollectorImage        = "otel/opentelemetry-collector-contrib"
	TrivyChartVersion         = "0.29.0"
	// TelemetryNamespace runs the OpenTelemetry Collector.
	TelemetryNamespace = "fleet-telemetry"
	// TelemetryCollectorOTLP is the collector's OTLP/HTTP Service.
	TelemetryCollectorOTLP = "http://fleet-telemetry-opentelemetry-collector." + TelemetryNamespace + ".svc.cluster.local:4318"
)

// Flight Control deployment constants shared by the renderer, Booty's
// client discovery (pkg/fleet) and the docs.
const (
	FleetNamespace        = "flightctl"
	FleetDefaultClientID  = "flightctl"
	FleetDefaultDBSize    = "10Gi"
	FleetGatewayListener  = "fleet-tls"
	FleetOrganization     = "default"
	FleetServiceRoleGroup = "flightctl-operator"
	// FleetInstallerRoleGroup lets Booty create enrollment certificates
	// (certificatesigningrequests create), which flightctl-operator lacks.
	FleetInstallerRoleGroup = "flightctl-installer"
	// FleetOrgAdminRoleGroup is Flight Control's org-admin role: every
	// resource in the organization. Booty resumes and decommissions
	// devices and marks enrollment requests denied, which
	// flightctl-operator and flightctl-installer may not do (F16, F15).
	FleetOrgAdminRoleGroup = "flightctl-org-admin"
	// FleetClientSecretName (namespace flightctl, keys clientID and
	// clientSecret) is the OIDC client Booty uses (client_credentials).
	FleetClientSecretName = "booty-fleet-client"
	// FleetDexClientSecretName (namespace dex, key clientSecret) feeds the
	// bundled Dex's flightctl static client.
	FleetDexClientSecretName = "flightctl-oidc-client"
	// Secrets Booty creates once so Argo CD never regenerates the chart's
	// random database and KV passwords (its lookup() is empty under Argo CD).
	FleetDBMasterSecretName    = "booty-fleet-db-master"
	FleetDBAppSecretName       = "booty-fleet-db-app"
	FleetDBMigrationSecretName = "booty-fleet-db-migration"
	FleetKVSecretName          = "booty-fleet-kv"
)

// FleetConfig is the optional Flight Control (flightctl) addon: device
// management for workstations, proxied through Booty in later phases.
type FleetConfig struct {
	Enabled bool `json:"enabled"`
	// Domain is the base domain of the API endpoints: api.<Domain> and
	// agent-api.<Domain> (default fleet.<base domain>).
	Domain string `json:"domain,omitempty"`
	// Issuer is the OIDC issuer flightctl trusts. Empty means the bundled
	// Dex (addons.dex); Booty fills in its own --oidcIssuer otherwise.
	Issuer string `json:"issuer,omitempty"`
	// ClientID is the OIDC client (token audience) flightctl accepts
	// (default flightctl). Booty authenticates as it with client_credentials.
	ClientID string `json:"clientID,omitempty"`
	// IssuerCA is the PEM CA flightctl uses to reach the issuer; Booty fills
	// in its local CA for the bundled Dex.
	IssuerCA string `json:"issuerCA,omitempty"`
	// DBStorageSize sizes the bundled PostgreSQL volume (default 10Gi).
	DBStorageSize string `json:"dbStorageSize,omitempty"`
	// StorageClass for the PostgreSQL volume (default: cluster default).
	StorageClass string `json:"storageClass,omitempty"`
	// Telemetry turns on workstation telemetry: devices send OTLP to
	// telemetry.<Domain> (mTLS with their device certificates), the
	// flightctl telemetry gateway forwards it to an in-cluster OpenTelemetry
	// Collector that Prometheus scrapes. Needs monitoring: prometheus.
	Telemetry bool `json:"telemetry,omitempty"`
	// ImageChecks scans OS images (Trivy server + Cosign) before a fleet
	// rolls them out.
	ImageChecks ImageChecksConfig `json:"imageChecks,omitzero"`
}

// ImageChecksConfig deploys the Trivy server and sets the rollout policy.
type ImageChecksConfig struct {
	Enabled bool `json:"enabled"`
	imagecheck.Policy
}

var (
	dnsNameRe  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	quantityRe = regexp.MustCompile(`^[1-9][0-9]*(Mi|Gi|Ti)$`)
	k8sNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

// FleetDomain is the effective base domain of the flightctl endpoints.
func (st State) FleetDomain() string {
	if d := strings.Trim(strings.TrimSpace(st.Addons.Fleet.Domain), "."); d != "" {
		return d
	}
	return st.ServiceHost("fleet")
}

// FleetAPIURL is flightctl's user API (TLS passthrough via the Gateway).
func (st State) FleetAPIURL() string { return "https://api." + st.FleetDomain() }

// FleetAgentURL is the endpoint devices enroll and report to (mTLS).
func (st State) FleetAgentURL() string { return "https://agent-api." + st.FleetDomain() }

// FleetUsesBundledDex reports whether flightctl trusts the bundled Dex.
func (st State) FleetUsesBundledDex() bool {
	f := st.Addons.Fleet
	return st.Addons.Dex.Enabled && (f.Issuer == "" || strings.TrimRight(f.Issuer, "/") == st.DexIssuer())
}

// FleetIssuer is the effective issuer flightctl trusts.
func (st State) FleetIssuer() string {
	if i := strings.TrimRight(st.Addons.Fleet.Issuer, "/"); i != "" {
		return i
	}
	if st.Addons.Dex.Enabled {
		return st.DexIssuer()
	}
	return ""
}

// FleetClientID is the effective OIDC client ID.
func (st State) FleetClientID() string {
	if st.Addons.Fleet.ClientID != "" {
		return st.Addons.Fleet.ClientID
	}
	return FleetDefaultClientID
}

func validateFleet(a AddonsConfig) error {
	f := a.Fleet
	for _, kv := range [][2]string{{"fleet.domain", f.Domain}, {"fleet.issuer", f.Issuer}, {"fleet.clientID", f.ClientID}, {"fleet.dbStorageSize", f.DBStorageSize}, {"fleet.storageClass", f.StorageClass}} {
		if err := rejectControlChars(kv[0], kv[1]); err != nil {
			return err
		}
	}
	if !f.Enabled {
		return nil
	}
	if f.ImageChecks.Enabled {
		if err := f.ImageChecks.Validate(); err != nil {
			return fmt.Errorf("fleet.%w", err)
		}
	}
	if f.Domain != "" && !dnsNameRe.MatchString(strings.Trim(f.Domain, ".")) {
		return fmt.Errorf("fleet.domain %q is not a DNS name", f.Domain)
	}
	if f.Issuer != "" {
		if u, err := url.Parse(f.Issuer); err != nil || u.Host == "" || u.Scheme != "https" {
			return fmt.Errorf("fleet.issuer %q must be an https URL", f.Issuer)
		}
	} else if !a.Dex.Enabled {
		return errors.New("fleet needs an OIDC issuer: enable the dex addon or set fleet.issuer (Booty's --oidcIssuer)")
	}
	if f.ClientID != "" && !clientIDRe.MatchString(f.ClientID) {
		return fmt.Errorf("fleet.clientID %q is invalid", f.ClientID)
	}
	if f.IssuerCA != "" {
		if b, _ := pem.Decode([]byte(f.IssuerCA)); b == nil || b.Type != "CERTIFICATE" {
			return errors.New("fleet.issuerCA must be a PEM certificate")
		}
	}
	if f.DBStorageSize != "" && !quantityRe.MatchString(f.DBStorageSize) {
		return fmt.Errorf("fleet.dbStorageSize %q must look like 10Gi", f.DBStorageSize)
	}
	if f.StorageClass != "" && !k8sNameRe.MatchString(f.StorageClass) {
		return fmt.Errorf("fleet.storageClass %q is not a valid name", f.StorageClass)
	}
	return nil
}

func renderFleetValues(st State) string {
	f := st.Addons.Fleet
	size := f.DBStorageSize
	if size == "" {
		size = FleetDefaultDBSize
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Rendered by Booty (addons.fleet). Edits are overwritten on the next sync.
global:
  baseDomain: %s
  enableOpenShiftExtensions: "false"
  enableMulticlusterExtensions: "false"
  # cert-manager is part of every Booty platform; the chart builds its own
  # CA (flightctl-ca) with it, which also signs device client certificates.
  generateCertificates: cert-manager
  # Booty exposes the API through homelab-gateway (TLS passthrough routes in
  # envoy-gateway/routes/fleet.yaml) instead of a second Gateway.
  exposeServicesMethod: none
  storageClassName: %s
  auth:
    type: oidc
    caCert: %s
    oidc:
      issuer: %s
      clientId: %s
      scopes: ["openid", "profile", "email", "groups", "offline_access"]
      organizationAssignment:
        type: static
        organizationName: %s
      usernameClaim: ["preferred_username"]
      # Group names flightctl-admin|org-admin|operator|viewer|installer
      # become roles.
      roleAssignment:
        type: dynamic
        claimPath: ["groups"]
db:
  type: builtin
  builtin:
    # F14: the chart's PostgreSQL image (quay.io/sclorg/postgresql-16-c9s)
    # runs as UID and GID 26. With this fsGroup the kubelet makes a new
    # volume writable for it, so PostgreSQL can create its data directory
    # on a zfs-dataset volume. A string: the chart's schema wants one.
    fsGroup: "26"
    masterUserSecretName: %s
    applicationUserSecretName: %s
    migrationUserSecretName: %s
    storage:
      size: %s
kv:
  passwordSecretName: %s
# F13: Argo CD runs the chart's Helm hooks on every sync, the first one
# too. The migration dry run is a PreSync hook that needs the Sync phase's
# ServiceAccount and database, and the scale-to-zero hook decides with
# lookup(), which is empty under Argo CD, so it would stop the workers on
# every sync. The migration Job itself still runs in the Sync phase.
upgradeHooks:
  databaseMigrationDryRun: false
  scaleDown:
    condition: never
%s# Remote console (F4): flightctl-remote-access relays console sessions;
# devices dial agent-remote-access.<domain>, derived by the agent from its
# agent-api URL. On by default in the chart; pinned here so a chart default
# change cannot silently break the console.
remoteAccess:
  enabled: true
ui:
  enabled: false
cliArtifacts:
  enabled: false
imageBuilderApi:
  enabled: false
imageBuilderWorker:
  enabled: false
alertmanager:
  enabled: false
alertExporter:
  enabled: false
alertmanagerProxy:
  enabled: false
`, yamlQuote(st.FleetDomain()), yamlQuote(f.StorageClass), yamlQuote(f.IssuerCA), yamlQuote(st.FleetIssuer()),
		yamlQuote(st.FleetClientID()), yamlQuote(FleetOrganization),
		FleetDBMasterSecretName, FleetDBAppSecretName, FleetDBMigrationSecretName, yamlQuote(size), FleetKVSecretName, telemetryGatewayValues(st))
	return b.String()
}

// renderFleetRoutes exposes the user API and the device (agent) API as TLS
// passthrough: flightctl terminates TLS itself and devices authenticate
// with client certificates.
func renderFleetRoutes(st State) string {
	var b strings.Builder
	for i, r := range fleetRoutes(st) {
		if i > 0 {
			b.WriteString("---\n")
		}
		fmt.Fprintf(&b, `apiVersion: gateway.networking.k8s.io/v1alpha2
kind: TLSRoute
metadata:
  name: %s
  namespace: %s
spec:
  parentRefs:
    - name: homelab-gateway
      namespace: envoy-gateway-system
      sectionName: %s
  hostnames:
    - %q
  rules:
    - backendRefs:
        - name: %s
          port: %d
`, r.name, FleetNamespace, FleetGatewayListener, r.host, r.svc, r.port)
	}
	return b.String()
}

type fleetRoute struct {
	name, host, svc string
	port            int
}

// fleetRoutes are the passthrough hosts: the user API, the device API,
// the device side of the remote console and (with telemetry) the
// telemetry gateway, all under the fleet domain's wildcard listener.
func fleetRoutes(st State) []fleetRoute {
	d := st.FleetDomain()
	rs := []fleetRoute{
		{"flightctl-api", "api." + d, "flightctl-api", 3443},
		{"flightctl-agent-api", "agent-api." + d, "flightctl-api-agent", 7443},
		{"flightctl-agent-remote-access", "agent-remote-access." + d, "flightctl-remote-access-agent", 7444},
	}
	if st.Addons.Fleet.Telemetry {
		rs = append(rs, fleetRoute{"flightctl-telemetry", "telemetry." + d, "flightctl-telemetry-gateway", 4317})
	}
	return rs
}

// renderFleetGatewayListener is the passthrough listener appended to
// homelab-gateway while the fleet addon is on. Its port is the one devices
// send telemetry to (fleet.TelemetryEndpoint).
func renderFleetGatewayListener(st State) string {
	return fmt.Sprintf(`    - name: %s
      protocol: TLS
      port: %d
      hostname: %q
      allowedRoutes:
        namespaces:
          from: All
        kinds:
          - kind: TLSRoute
      tls:
        mode: Passthrough
`, FleetGatewayListener, fleet.GatewayPort, "*."+st.FleetDomain())
}

func renderFleetFiles(repoURL string, st State) map[string][]byte {
	files := map[string][]byte{
		"argocd-apps/flightctl.yaml":          []byte(renderMultiSourceWithDirApp("flightctl", FleetNamespace, "quay.io/flightctl/charts", "flightctl", FleetChartVersion, repoURL, "flightctl/values.yaml", "flightctl/extra", "", false)),
		"flightctl/values.yaml":               []byte(renderFleetValues(st)),
		"flightctl/extra/ca-bundle-hook.yaml": []byte(renderFleetCABundleHook()),
		"envoy-gateway/routes/flightctl.yaml": []byte(renderFleetRoutes(st)),
	}
	if st.Addons.Fleet.Telemetry {
		files["argocd-apps/fleet-telemetry.yaml"] = []byte(renderMultiSourceApp("fleet-telemetry", TelemetryNamespace, "https://open-telemetry.github.io/opentelemetry-helm-charts", "opentelemetry-collector", OTelCollectorChartVersion, repoURL, "fleet-telemetry/values.yaml"))
		files["fleet-telemetry/values.yaml"] = []byte(renderTelemetryValues())
		files["monitoring/rules/fleet-telemetry.yaml"] = []byte(renderTelemetryRules())
	}
	if st.Addons.Fleet.ImageChecks.Enabled {
		files["argocd-apps/trivy.yaml"] = []byte(renderMultiSourceWithDirApp("trivy", imagecheck.Namespace, "https://aquasecurity.github.io/helm-charts", "trivy", TrivyChartVersion, repoURL, "trivy/values.yaml", "trivy/extra", "", false))
		files["trivy/values.yaml"] = []byte(renderTrivyValues())
		files["trivy/extra/imagecheck-podtemplate.yaml"] = []byte(renderImageCheckPodTemplate())
	}
	return files
}

var fleetFiles = []string{"argocd-apps/flightctl.yaml", "flightctl/values.yaml", "flightctl/extra/ca-bundle-hook.yaml", "envoy-gateway/routes/flightctl.yaml"}

// Booty's CA bundle Sync hook (flightctl/extra/ca-bundle-hook.yaml), which
// runs on every Argo CD sync.
const (
	fleetCABundleHook = "booty-ca-bundle"
	// fleetCLIImage is the chart's clusterCli image at FleetChartVersion
	// (values.yaml clusterCli.image). TestFleetFirstArgoSync fails when a
	// chart bump changes it.
	fleetCLIImage = "quay.io/openshift/origin-cli:4.20.0"
)

// renderFleetCABundleHook is F13's other half. The API, the remote console
// and the telemetry gateway mount Secret flightctl-ca-bundle, which the
// chart makes only in a post-install hook. Argo CD runs that hook as
// PostSync, once those Deployments are healthy, which they never are
// without the Secret. This Sync hook makes the same Secret during the
// sync, from the two CA certificates cert-manager issues in the same wave;
// the chart's PostSync hook later applies identical data, and renewals
// still go through cert-manager.
func renderFleetCABundleHook() string {
	return fmt.Sprintf(`# Rendered by Booty (addons.fleet). Edits are overwritten on the next sync.
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[1]s
  namespace: %[2]s
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s
  namespace: %[2]s
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["flightctl-ca", "flightctl-client-signer-ca"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["flightctl-ca-bundle"]
    verbs: ["get", "patch"]
  # create cannot be limited to a name.
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[1]s
  namespace: %[2]s
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: %[1]s
subjects:
  - kind: ServiceAccount
    name: %[1]s
    namespace: %[2]s
---
apiVersion: batch/v1
kind: Job
metadata:
  name: %[1]s
  namespace: %[2]s
  annotations:
    argocd.argoproj.io/hook: Sync
    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation
spec:
  backoffLimit: 3
  template:
    spec:
      serviceAccountName: %[1]s
      restartPolicy: Never
      containers:
        - name: ca-bundle
          image: %[3]s
          command: ["/bin/bash", "-c"]
          args:
            - |
              set -euo pipefail
              NS=%[2]s
              # The chart's own choice: oc if the image has it, else kubectl.
              K=kubectl
              if command -v oc >/dev/null 2>&1; then K=oc; fi
              crt() { "$K" get secret -n "$NS" "$1" -o jsonpath='{.data.tls\.crt}' 2>/dev/null | base64 -d; }
              # cert-manager issues both CAs in this sync: wait up to 10 minutes.
              for i in $(seq 1 120); do
                if crt flightctl-ca | openssl x509 -noout 2>/dev/null &&
                  crt flightctl-client-signer-ca | openssl x509 -noout 2>/dev/null; then
                  break
                fi
                if [ "$i" = 120 ]; then
                  "$K" get secret -n "$NS" flightctl-ca flightctl-client-signer-ca -o name >&2 || true
                  echo "cert-manager has not issued flightctl-ca and flightctl-client-signer-ca" >&2
                  exit 1
                fi
                sleep 5
              done
              # The same data as the chart's flightctl-ca-bundle-creator hook.
              CA=$(crt flightctl-ca)
              SIGNER=$(crt flightctl-client-signer-ca)
              DATA=$(printf '%%s\n%%s' "$CA" "$SIGNER" | base64 -w 0)
              "$K" apply -f - <<EOF
              apiVersion: v1
              kind: Secret
              metadata:
                name: flightctl-ca-bundle
                namespace: $NS
              data:
                ca-bundle.crt: $DATA
              EOF
`, fleetCABundleHook, FleetNamespace, fleetCLIImage)
}

// TelemetryFiles and ImageCheckFiles are pruned when their toggle is off.
var (
	TelemetryFiles  = []string{"argocd-apps/fleet-telemetry.yaml", "fleet-telemetry/values.yaml", "monitoring/rules/fleet-telemetry.yaml"}
	ImageCheckFiles = []string{"argocd-apps/trivy.yaml", "trivy/values.yaml", "trivy/extra/imagecheck-podtemplate.yaml"}
)

// renderDexFleetClient adds the flightctl static client to the bundled Dex:
// confidential, client_credentials for Booty's service identity (tokens
// carry the flightctl-org-admin, flightctl-operator and flightctl-installer
// groups).
func renderDexFleetClient(st State) string {
	return fmt.Sprintf(`    - id: %s
      name: Flight Control
      secretEnv: FLIGHTCTL_OIDC_CLIENT_SECRET
      clientCredentialsClaims:
        groups:
          - %s
          - %s
          - %s
`, yamlQuote(st.FleetClientID()), FleetOrgAdminRoleGroup, FleetServiceRoleGroup, FleetInstallerRoleGroup)
}

// FleetSecretsInput are the credentials SyncFleetSecrets stores.
type FleetSecretsInput struct {
	ClientID string
	// ClientSecret is the OIDC client secret; empty keeps the stored one or,
	// with the bundled Dex, generates one.
	ClientSecret string
	BundledDex   bool
}

func randomSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// SyncFleetSecrets creates the flightctl namespace, the database and KV
// passwords (once; never rotated) and Booty's OIDC client credentials, and
// for the bundled Dex the matching secret in the dex namespace.
func SyncFleetSecrets(ctx context.Context, client *k8s.Client, in FleetSecretsInput) error {
	if client == nil {
		return errors.New("kubernetes client unavailable for Flight Control secrets")
	}
	nss := []string{FleetNamespace}
	if in.BundledDex {
		nss = append(nss, "dex")
	}
	for _, ns := range nss {
		if err := client.ApplyYAML(ctx, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: "+ns+"\n"), "booty"); err != nil {
			return fmt.Errorf("ensuring %s namespace: %w", ns, err)
		}
	}
	once := []struct {
		name, userKey, user, passKey string
	}{
		{FleetDBMasterSecretName, "masterUser", "admin", "masterPassword"},
		{FleetDBAppSecretName, "user", "flightctl_app", "userPassword"},
		{FleetDBMigrationSecretName, "migrationUser", "flightctl_migrator", "migrationPassword"},
		{FleetKVSecretName, "", "", "password"},
	}
	for _, s := range once {
		if _, err := client.GetSecret(ctx, FleetNamespace, s.name); err == nil {
			continue
		} else if !k8s.IsNotFound(err) {
			return fmt.Errorf("reading %s/%s: %w", FleetNamespace, s.name, err)
		}
		pw, err := randomSecret()
		if err != nil {
			return err
		}
		data := map[string][]byte{s.passKey: []byte(pw)}
		if s.userKey != "" {
			data[s.userKey] = []byte(s.user)
		}
		if err := client.UpsertSecret(ctx, k8s.Secret{Namespace: FleetNamespace, Name: s.name, Data: data}); err != nil {
			return fmt.Errorf("creating %s/%s: %w", FleetNamespace, s.name, err)
		}
	}
	secret := strings.TrimSpace(in.ClientSecret)
	if secret == "" {
		if cur, err := client.GetSecret(ctx, FleetNamespace, FleetClientSecretName); err == nil && len(cur.Data["clientSecret"]) > 0 {
			secret = string(cur.Data["clientSecret"])
		} else if err != nil && !k8s.IsNotFound(err) {
			return fmt.Errorf("reading %s/%s: %w", FleetNamespace, FleetClientSecretName, err)
		}
	}
	if secret == "" {
		if !in.BundledDex {
			return errors.New("fleet clientSecret is required with an external issuer (the secret of the flightctl client at your IdP)")
		}
		var err error
		if secret, err = randomSecret(); err != nil {
			return err
		}
	}
	clientID := in.ClientID
	if clientID == "" {
		clientID = FleetDefaultClientID
	}
	if err := client.UpsertSecret(ctx, k8s.Secret{Namespace: FleetNamespace, Name: FleetClientSecretName,
		Data: map[string][]byte{"clientID": []byte(clientID), "clientSecret": []byte(secret)}}); err != nil {
		return fmt.Errorf("upserting %s/%s: %w", FleetNamespace, FleetClientSecretName, err)
	}
	if in.BundledDex {
		if err := client.UpsertSecret(ctx, k8s.Secret{Namespace: "dex", Name: FleetDexClientSecretName,
			Data: map[string][]byte{"clientSecret": []byte(secret)}}); err != nil {
			return fmt.Errorf("upserting dex/%s: %w", FleetDexClientSecretName, err)
		}
	}
	return nil
}

// LocalCAPEM reads the platform CA (cert-manager/booty-local-ca-secret)
// that signs the Gateway's wildcard certificate, i.e. the bundled Dex's.
func LocalCAPEM(ctx context.Context, client *k8s.Client) (string, error) {
	if client == nil {
		return "", errors.New("kubernetes client unavailable")
	}
	s, err := client.GetSecret(ctx, "cert-manager", "booty-local-ca-secret")
	if err != nil {
		return "", fmt.Errorf("reading cert-manager/booty-local-ca-secret: %w", err)
	}
	ca := s.Data["ca.crt"]
	if len(ca) == 0 {
		ca = s.Data["tls.crt"]
	}
	if len(ca) == 0 {
		return "", errors.New("cert-manager/booty-local-ca-secret has no ca.crt")
	}
	return string(ca), nil
}
