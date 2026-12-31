package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-co-op/gocron/v2"
	booty "github.com/jeefy/booty"
	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/catalog"
	"github.com/jeefy/booty/pkg/cluster"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/dhcp"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/ignition"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/monitor"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/power"
	"github.com/jeefy/booty/pkg/profile"
	"github.com/jeefy/booty/pkg/server"
	"github.com/jeefy/booty/pkg/state"
	"github.com/jeefy/booty/pkg/tftp"
	"github.com/jeefy/booty/pkg/versions"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var Cmd = &cobra.Command{
	Use:           "booty",
	Long:          "Easy iPXE server for Flatcar, CoreOS, Bluefin Server, and more",
	RunE:          run,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var (
	version   string
	timestamp string
)

func init() {
	flags := Cmd.Flags()

	flags.Int(config.HttpPort, 8080, "Port to use for the HTTP server")
	flags.Int(config.TFTPPort, 69, "UDP port to use for the TFTP server")
	flags.Int(config.TFTPBlockSize, 1468, "TFTP block size to negotiate with clients")
	flags.Bool(config.TFTP, true, "Serve the iPXE bootloaders and booty.ipxe over TFTP on --tftpPort; false starts no TFTP server (UEFI HTTP Boot only, or another TFTP server)")
	flags.Bool(config.Debug, false, "Enable debug logging")
	flags.String(config.UpdateSchedule, "*/5 * * * *", "Cron schedule for the Flatcar/CoreOS/Bluefin version checks")
	flags.String(config.DataDir, "/data", "Directory to store stateful data")
	flags.String(config.WebDir, "./web/dist", "Directory with the built Web UI, used when no UI is embedded in the binary")
	flags.String(config.FlatcarArchitecture, "amd64", "Architecture to use for the Flatcar downloads")
	flags.String(config.CoreOSArchitecture, "x86_64", "Architecture to use for CoreOS downloads")
	flags.String(config.FlatcarChannel, "stable", "Flatcar channel to look for updates, or 'none' to neither track nor download Flatcar (its hosts are refused)")
	flags.String(config.FlatcarVersion, "", "Pin a specific Flatcar version (e.g. 3815.2.0). When empty, tracks the latest version on the configured channel")
	flags.String(config.CoreOSChannel, "stable", "CoreOS channel to look for updates, or 'none' to neither track nor download CoreOS (its hosts are refused)")
	flags.String(config.BluefinRepo, config.DefaultBluefinRepo, "GitHub repository whose v<version> releases provide the Bluefin Server netboot UKI, OS DDI and sysexts")
	flags.String(config.BluefinVersion, "", "Pin a specific Bluefin Server release (e.g. 26.09.747, tag v26.09.747). When empty, tracks the newest v<version> release (or the OCI artifact's latest tag)")
	flags.String(config.BluefinKeyring, "", "OpenPGP public keyring (binary as for gpgv --keyring, or armored) that must have signed a Bluefin release's SHA256SUMS (SHA256SUMS.gpg); the sync fails closed when set. Empty trusts SHA256SUMS from the release as-is")
	flags.String(config.BluefinOCI, "", "Fetch the Bluefin Server release files from this ORAS OCI artifact repository instead of GitHub releases (e.g. ghcr.io/projectbluefin/bluefin-server; tags <version> and latest; http://host:port/repo for a plain-HTTP registry). --githubToken is sent to ghcr.io only")
	flags.String(config.GithubToken, "", "GitHub token sent as a bearer token to the releases API (raises the unauthenticated 60 requests/hour limit; no scopes needed) and, with --autopilotIssues, used to file autopilot reports as issues (needs issues:write on that repository)")
	flags.String(config.ServerIP, "", "IP address that clients can connect to; autodetected from the default route when empty (set explicitly behind a VIP/NAT)")
	flags.Int(config.ServerHttpPort, 0, "HTTP port clients use to reach Booty when it differs from --httpPort (port mapping); 0 means same as --httpPort")
	flags.String(config.Builtin, config.DefaultBuiltin, "Comma separated builtin Ignition fragments merged into every registered host's config (hostname, update, booted, sshkeys, health, wol), or 'none' to serve the user config as-is")
	flags.String(config.SSHAuthorizedKeysFl, "", "File with SSH public keys (one per line) added to the 'core' user by the sshkeys builtin")
	flags.StringSlice(config.SSHAuthorizedKeys, nil, "SSH public key added to the 'core' user by the sshkeys builtin (repeatable)")
	flags.Bool(config.OCIGC, true, "No-op kept so an old command line still starts")
	flags.Bool(config.OCIGCEmpty, false, "No-op kept so an old command line still starts")
	flags.String(config.DoInstallClearOn, config.ClearOnIgnition, "When to clear a host's pending doInstall: 'ignition' (first Ignition fetch; Bluefin: the bluefin-node.ign carrying the install unit), 'booted' (only on POST /booted from the installed system; Bluefin behaves like 'next-boot') or 'next-boot' (Bluefin: the install unit's success report, else the first netboot UKI fetch at least --installMinDuration after the install boot was served; other OSes behave like 'booted'). A Bluefin host whose doInstall clears becomes mode installed")
	flags.Duration(config.InstallMinDuration, config.DefaultInstallMinDuration, "Minimum time between a Bluefin install boot and the netboot UKI fetch that counts as 'install finished' for --doInstallClearOn=next-boot/booted when the install unit's success report did not arrive; earlier fetches install again")
	flags.Bool(config.ProxyDHCP, false, "EXPERIMENTAL: answer PXE clients as a ProxyDHCP server (UDP 67 + 4011) so the network's DHCP server needs no next-server/filename")
	flags.String(config.ProxyDHCPListen, "", "IP or interface name the ProxyDHCP server binds to (default all interfaces)")
	flags.Bool(config.ProxyDHCPRelay, false, "Answer relayed PXE requests (giaddr set) on the ProxyDHCP server")
	flags.String(config.JoinString, "", "The kubeadm join string to use to auto-join to a K8s cluster (kubeadm join 192.168.1.10:6443 --token TOKEN --discovery-token-ca-cert-hash sha256:SHA_HASH)")
	flags.String(config.AutoRegister, "", "Register unknown MACs on their first /booty.ipxe or /ignition.json fetch (bluefin: their first UEFI HTTP Boot netboot UKI fetch, which ProxyDHCP then offers every unknown x86-64 HTTP Boot client) as this OS (flatcar, coreos or bluefin) instead of sending them to the brig; empty disables")
	flags.String(config.HostnameTemplate, config.DefaultHostnameTemplate, "Go template for auto-registered hostnames; fields: .MAC, .MACSuffix (last 3 bytes hex), .MACFlat (12 hex), .IP")
	flags.String(config.JoinStringFile, "", "File holding the kubeadm join string (e.g. a mounted Secret); re-read on every render and wins over --joinString")
	flags.String(config.KubeadmJoin, config.KubeadmJoinStatic, "Where the kubeadm join string comes from: 'static' (--joinString/--joinStringFile) or 'auto' (mint a short-lived bootstrap token through the Kubernetes API on every boot: in-cluster, via --kubeconfig, or with Booty's own CA when --controlPlane=managed)")
	flags.Duration(config.JoinTokenTTL, config.DefaultJoinTokenTTL, "Lifetime of bootstrap tokens minted through the Kubernetes API (--kubeadmJoin=auto, k0s worker tokens); expired ones are deleted on the --updateSchedule tick")
	flags.String(config.Profile, "", "Node profile appended to the builtin Ignition fragment for flatcar/coreos hosts: '' or 'kubeadm-worker' (CNI plugins, kubeadm/kubelet/kubectl/crictl, kubelet units, kubeadm join on every boot); bluefin workers get the same join through the kubeadm sysext in their node Ignition")
	flags.String(config.K8sVersion, config.DefaultK8sVersion, "Kubernetes release installed by the kubeadm-worker profile")
	flags.String(config.CNIVersion, config.DefaultCNIVersion, "containernetworking/plugins release installed by the kubeadm-worker profile")
	flags.String(config.CrictlVersion, "", "cri-tools release installed by the kubeadm-worker profile; defaults to the --k8sVersion minor with patch 0 (cri-tools tags once per minor, e.g. v1.34.0)")
	flags.String(config.ContainerdDisk, "", "Block device PXE-booted nodes format (ext4, wiped on every boot) for their image cache: /var/lib/containerd under kubeadm, /var/lib/k0s on a k0s worker and /var/lib/k0s/containerd on a k0s controller, e.g. /dev/sda; Bluefin kubeadm workers format it ext4 once if it is blank (no filesystem, no partition table), never wipe one that carries anything, refuse their own stateDisk/installDisk, and mount it at /var/lib/containerd-disk with containerd in its bluefin/ directory; empty keeps it on the root filesystem")
	flags.String(config.KubeletUnitsURL, config.DefaultKubeletUnitsURL, "Base URL the kubeadm-worker profile fetches kubelet/kubelet.service and kubeadm/10-kubeadm.conf from (pin or mirror it)")
	flags.String(config.ClusterDistribution, config.DefaultClusterDistribution, "Kubernetes distribution of the cluster Booty provisions: 'kubeadm' or 'k0s' (Bluefin hosts: k0s, or kubeadm workers of an external cluster)")
	flags.String(config.ControlPlane, config.DefaultControlPlane, "Who runs the control plane: 'external' (join-only, today's behaviour) or 'managed' (Booty generates the cluster CA under --dataDir/cluster/ and renders the role: control-plane host)")
	flags.String(config.ControlPlaneEndpt, "", "host[:port] every node uses for the API server (VIP or DNS name for HA); with --controlPlane=managed it defaults to the single role: control-plane host's IP")
	flags.String(config.ClusterCADir, "", "Bring-your-own cluster CA directory for --controlPlane=managed (kubeadm: ca.crt/ca.key; k0s: also sa.key, sa.pub, etcd/ca.crt, etcd/ca.key), read-only; empty generates one under --dataDir/cluster/pki")
	flags.String(config.CNI, config.DefaultCNI, "Network plugin installed from the first control plane: 'cilium', 'calico', 'flannel' or 'none'")
	flags.String(config.CNIRelease, "", "Overrides the pinned release of the selected --cni (--cniVersion keeps meaning containernetworking/plugins)")
	flags.String(config.PodCIDR, config.DefaultPodCIDR, "Pod network CIDR of the cluster")
	flags.String(config.ServiceCIDR, config.DefaultServiceCIDR, "Service network CIDR of the cluster")
	flags.String(config.K0sTokenFile, "", "File holding a pre-made k0s worker join token for an external k0s control plane; the fallback when --kubeconfig is not set or minting fails")
	flags.String(config.Kubeconfig, "", "Kubeconfig for talking to an external control plane from outside the cluster: minting join tokens (kubeadm with --kubeadmJoin=auto, k0s worker tokens always) and the autopilot's cluster client")
	flags.String(config.ControlPlaneDisk, "", "Block device the managed control plane formats once (ext4, label booty-cp, never wiped) and keeps its state on (kubeadm: /etc/kubernetes, /var/lib/etcd, /var/lib/kubelet; k0s: /var/lib/k0s), e.g. /dev/vda; required for a role: control-plane host on PXE-booted Flatcar/CoreOS (Bluefin installs to disk) and must differ from --containerdDisk")
	flags.String(config.K0sVersion, config.DefaultK0sVersion, "k0s release Flatcar/CoreOS hosts download to /opt/bin/k0s under --clusterDistribution=k0s (sha256-verified; the default is pinned in code and matches Bluefin Server's /usr/bin/k0s, other versions, v1.36 or later, are checked against the release's sha256sums.txt)")
	flags.String(config.EFIBootloader, config.EFIBootloaderIPXE, "iPXE build ProxyDHCP hands x86-64 UEFI clients: 'ipxe' (ipxe.efi, iPXE's own NIC drivers) or 'snponly' (snponly.efi, the firmware's network stack); HTTP Boot clients get the matching signed shim (ipxe-shimx64.efi / snponly-shimx64.efi)")
	flags.Bool(config.SecureBoot, false, "Answer UEFI HTTP Boot clients (Secure Boot firmware) over ProxyDHCP with a Microsoft-signed iPXE shim and sync the signed boot artefacts into --dataDir/secureboot/; requires --proxyDHCP. Off: HTTP Boot clients other than Bluefin hosts (always offered their netboot UKI) are ignored and nothing is downloaded")
	flags.String(config.SecureBootIPXEShim, config.DefaultSecureBootIPXEShim, "ipxe/shim release providing the Microsoft-signed ipxe-shimx64.efi (sha256 pinned in code for the default, the release's asset digest otherwise)")
	flags.String(config.SecureBootIPXE, config.DefaultSecureBootIPXE, "ipxe/ipxe release whose ipxeboot.tar.gz provides the iPXE-CA-signed x86_64-sb/ipxe.efi and snponly.efi (sha256 pinned in code for the default)")
	flags.String(config.FedoraShimVersion, config.DefaultFedoraShimVersion, "Fedora shim-x64 package version (e.g. 16.1-7) whose shimx64.efi Secure-Boot CoreOS hosts chain through; sha256 pinned in code for the default")
	flags.String(config.FedoraGrubVersion, config.DefaultFedoraGrubVersion, "Fedora grub2-efi-x64 package version (e.g. 2.12-64.fc44) whose grubx64.efi is served next to the Fedora shim; sha256 pinned in code for the default")
	flags.String(config.GithubAPIURL, config.DefaultGithubAPIURL, "GitHub REST API base URL (GitHub Enterprise: https://host/api/v3)")
	flags.String(config.GithubDownloadURL, config.DefaultGithubDownloadURL, "Base URL GitHub release assets are downloaded from")
	flags.String(config.FedoraMirrorURL, config.DefaultFedoraMirrorURL, "Fedora mirror root (…/pub/fedora/linux) for shim/GRUB RPMs")
	flags.String(config.FedoraReleases, "", "Comma-separated Fedora releases to search for RPMs, newest first (default: derived from --fedoraGrubVersion)")
	flags.Bool(config.AllowUnverifiedFedoraRPMs, false, "Install unpinned Fedora RPMs even when their repository metadata cannot verify them")
	flags.String(config.CoreOSStreamsURL, config.DefaultCoreOSStreamsURL, "Fedora CoreOS streams JSON URL template (%s = channel)")
	flags.String(config.SecureBootTrusted, "", "Comma separated Secure Boot CAs the fleet's firmware db trusts besides the implied 'microsoft': 'flatcar' asserts the Flatcar CA (served at /boot/secureboot/flatcar-ca.der) is enrolled so Flatcar kernels may be booted under Secure Boot")
	flags.String(config.Autopilot, config.AutopilotOff, "Self-healing upgrades: 'off', 'guard' (health gate, retry, downgrade to lastGood and fleet hold for every OS; rollout order unchanged) or 'full' (guard plus the Bluefin canary-serial rollout, timeout/retry, quarantine and skip-to-next). Reboots go through kured when it runs in the cluster, else --rebootSSHKey, else the Kubernetes API")
	flags.Duration(config.AutopilotHealthWin, config.DefaultAutopilotHealthWindow, "Health-gate window: how long a host has, from its observed reboot (first kernel/UKI fetch), to come back Ready with its workloads healthy; the node must stay Ready for 5m or half the window, whichever is shorter")
	flags.Duration(config.AutopilotRetryAfter, config.DefaultAutopilotRetryAfter, "How long a release that a host rolled back from stays in TIMEOUT before the autopilot retries it once (on the Bluefin canary, or the same Flatcar/CoreOS host)")
	flags.Duration(config.AutopilotSoak, config.DefaultAutopilotSoak, "How long a release must have been healthy on a canary (a host with canary: true) before non-canary hosts may move to it; without a canary registered for an OS it has no effect on that OS. 0 disables the soak")
	flags.Duration(config.AutopilotCooldown, config.DefaultAutopilotCooldown, "Minimum time between the starts of two waves of the same OS (the non-canary hosts move together into the newest soaked release). 0 disables the cooldown")
	flags.String(config.AutopilotIssues, "", "GitHub owner/repo the autopilot files quarantined Bluefin releases to as issues (redacted report, deduplicated per release by a hidden marker; a second machine comments), with --githubToken (issues:write). Empty keeps the reports on disk only; try a fork or scratch repository before projectbluefin/server")
	flags.String(config.AutopilotIssueTitlePrefix, "", "Text put in front of the title of every issue --autopilotIssues files and of its comments' first line, verbatim (e.g. '[autopilot test] ' while testing against your own repository); the dedupe marker is unchanged")
	flags.String(config.AutopilotNamespace, "", "Namespace the autopilot's API actuator creates reboot Pods in; defaults to Booty's own (the POD_NAMESPACE downward-API variable), else kube-system")
	flags.String(config.AutopilotImage, "", "Image of the reboot Pods (must be Booty's own, it runs 'booty node-reboot'); defaults to the BOOTY_IMAGE environment variable, and the API actuator refuses to run without one")
	flags.Duration(config.AutopilotDrainTO, config.DefaultAutopilotDrainTimeout, "How long the API actuator keeps retrying evictions refused by a PodDisruptionBudget before it gives up on draining a node")
	flags.String(config.RebootSSHKey, "", "Private key for the SSH actuator (as core with sudo on every OS; host keys pinned on first use in --dataDir/autopilot/known_hosts); reboots go through kured when it runs in the cluster, else this key, else the Kubernetes API; empty disables it")
	flags.String(config.Platform, config.PlatformOff, "Homelab platform mode: 'off' (classic PXE server), 'solo' (single-node homelab), or 'fleet' (multi-node cluster). Solo -> fleet is one-way; persisted fleet state stays fleet when started with --platform=solo, and saved solo or fleet state stays on when started with --platform=off")
	flags.String(config.Auth, "", "API authentication: 'oidc' (login through --oidcIssuer; required roles enforced on every API route) or 'none' (anyone who reaches the port may do anything; logs a warning). Empty is 'oidc' when --oidcIssuer is set, else 'none'. See docs/auth.md")
	flags.String(config.OIDCIssuer, "", "OIDC issuer URL (Dex, Authentik, Keycloak, Google, ...)")
	flags.String(config.OIDCClientID, "", "OIDC client ID of the web UI (redirect URI <authPublicURL>/auth/callback)")
	flags.String(config.OIDCClientSecret, "", "OIDC client secret of the web UI client (prefer --oidcClientSecretFile)")
	flags.String(config.OIDCClientSecretFile, "", "File holding the OIDC client secret")
	flags.String(config.OIDCCAFile, "", "PEM file of CA certificates Booty trusts for --oidcIssuer on top of the system roots (an issuer behind a private CA, such as the bundled Dex)")
	flags.String(config.OIDCCLIClientID, "", "OIDC public client bootyctl uses for the device flow (default --oidcClientID); bearer ID tokens must be issued to one of the two")
	flags.StringSlice(config.OIDCScopes, nil, "Scopes requested at login (default openid,profile,email,groups)")
	flags.String(config.OIDCGroupsClaim, "groups", "ID token claim holding the user's groups")
	flags.String(config.OIDCUsernameClaim, "", "ID token claim used as the username (default email, then preferred_username, name, sub)")
	flags.String(config.AuthPublicURL, "", "External base URL of Booty (https://booty.example); sets the OIDC redirect URI and the Secure cookie flag. Empty derives it from each request")
	flags.Duration(config.AuthSessionTTL, 12*time.Hour, "Lifetime of a web UI login session")
	flags.StringSlice(config.AuthAdmins, nil, "Groups (or user:<name>, or *) mapped to the admin role")
	flags.StringSlice(config.AuthOperators, nil, "Groups (or user:<name>, or *) mapped to the operator role")
	flags.StringSlice(config.AuthViewers, nil, "Groups (or user:<name>, or *) mapped to the viewer role")
	flags.Duration(config.FleetConsoleIdleTimeout, 15*time.Minute, "Close a fleet device console after this long without input or output")
	flags.Duration(config.FleetConsoleMaxDuration, 2*time.Hour, "Close a fleet device console after this long regardless of activity")
	flags.String(config.AuthDefaultRole, "none", "Role of an authenticated user matching no mapping: none, viewer, operator or admin")

	for _, name := range []string{config.OCIGC, config.OCIGCEmpty} {
		if err := flags.MarkDeprecated(name, "the OCI image cache was removed; the flag does nothing and goes away in the next release"); err != nil {
			fmt.Fprintln(os.Stderr, "deprecating flag:", err)
			os.Exit(1)
		}
		flags.Lookup(name).Hidden = false
	}

	if err := viper.BindPFlags(flags); err != nil {
		fmt.Fprintln(os.Stderr, "binding flags:", err)
		os.Exit(1)
	}
	config.FlagChanged = flags.Changed
	Cmd.AddCommand(initCmd)
	Cmd.AddCommand(nodeRebootCmd)

	viper.SetDefault(config.Version, "dev")
	if version != "" {
		viper.Set(config.Version, version)
	}
	// A release build renders its own image by default (Z3).
	platform.SetBuildVersion(version)
	viper.SetDefault(config.Timestamp, time.Now().Format("2006-01-02 15:04:05.000000"))
	if timestamp != "" {
		viper.Set(config.Timestamp, timestamp)
	}
}

func main() {
	if err := Cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cmd *cobra.Command, argv []string) error {
	configureLogging(viper.GetBool(config.Debug))
	slog.Info("Starting Booty!", "version", viper.GetString(config.Version))
	config.LoadConfig()
	settings, err := validateFlags()
	if err != nil {
		return err
	}
	if err := config.ResolveServerAddress(); err != nil {
		return err
	}
	logStartupSettings(settings)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	subs, err := buildSubsystems(settings)
	if err != nil {
		return err
	}
	srv, err := startServers(ctx, subs)
	if err != nil {
		closeHardware()
		return err
	}
	bg := startBackground(ctx, subs)
	return waitForShutdown(ctx, cancel, srv, bg)
}

// startupSettings are the parsed flags the subsystems are built from.
type startupSettings struct {
	builtin   ignition.Features
	cluster   cluster.Settings
	autopilot autopilot.Settings
	platform  platform.Mode
}

// validateFlags checks every flag that can be checked without touching the
// network or the data directory, and returns the parsed settings.
func validateFlags() (startupSettings, error) {
	var s startupSettings
	if err := config.ValidateDoInstallClearOn(viper.GetString(config.DoInstallClearOn)); err != nil {
		return s, err
	}
	if err := hardware.ValidateAutoRegisterOS(viper.GetString(config.AutoRegister)); err != nil {
		return s, fmt.Errorf("--%s: %w", config.AutoRegister, err)
	}
	if autoOS := viper.GetString(config.AutoRegister); autoOS != "" && !versions.OSTracked(autoOS) {
		return s, fmt.Errorf("--%s: %s", config.AutoRegister, versions.UntrackedReason(autoOS))
	}
	if _, err := hardware.ParseHostnameTemplate(viper.GetString(config.HostnameTemplate)); err != nil {
		return s, fmt.Errorf("--%s: %w", config.HostnameTemplate, err)
	}
	builtin, err := ignition.ParseFeatures(viper.GetString(config.Builtin))
	if err != nil {
		return s, err
	}
	s.builtin = builtin
	if err := profile.Validate(viper.GetString(config.Profile)); err != nil {
		return s, err
	}
	if err := config.ValidateKubeadmJoin(viper.GetString(config.KubeadmJoin)); err != nil {
		return s, err
	}
	if viper.GetDuration(config.JoinTokenTTL) <= 0 {
		return s, fmt.Errorf("--%s must be positive, got %s", config.JoinTokenTTL, viper.GetDuration(config.JoinTokenTTL))
	}
	if viper.GetDuration(config.InstallMinDuration) <= 0 {
		return s, fmt.Errorf("--%s must be positive, got %s", config.InstallMinDuration, viper.GetDuration(config.InstallMinDuration))
	}
	if err := tftp.ValidateBlockSize(viper.GetInt(config.TFTPBlockSize)); err != nil {
		return s, fmt.Errorf("--%s: %w", config.TFTPBlockSize, err)
	}
	s.cluster = cluster.FromConfig()
	if err := s.cluster.Validate(); err != nil {
		return s, err
	}
	if err := config.ValidateEFIBootloader(viper.GetString(config.EFIBootloader)); err != nil {
		return s, err
	}
	if err := config.ValidateEndpoints(); err != nil {
		return s, err
	}
	if err := versions.ValidateSecureBootFlags(); err != nil {
		return s, err
	}
	if err := versions.ValidateBluefinFlags(); err != nil {
		return s, err
	}
	s.autopilot = autopilot.FromConfig()
	if err := s.autopilot.Validate(); err != nil {
		return s, err
	}
	if err := platform.ValidateMode(viper.GetString(config.Platform)); err != nil {
		return s, fmt.Errorf("--%s: %w", config.Platform, err)
	}
	s.platform = platform.Mode(viper.GetString(config.Platform))
	return s, nil
}

// logStartupSettings logs the effective settings and warns about
// combinations that are valid but probably not what the operator meant.
func logStartupSettings(s startupSettings) {
	clusterSettings := s.cluster
	slog.Info("Client-facing address", "server", config.ServerHostPort(), "builtin", viper.GetString(config.Builtin), "profile", viper.GetString(config.Profile), "kubeadmJoin", viper.GetString(config.KubeadmJoin))
	slog.Info("Cluster settings", "distribution", clusterSettings.Distribution, "controlPlane", clusterSettings.ControlPlane, "endpoint", clusterSettings.Endpoint, "cni", clusterSettings.CNI, "controlPlaneDisk", clusterSettings.ControlPlaneDisk)
	if clusterSettings.ManagedKubeadm() && clusterSettings.Profile == "" {
		slog.Info("Managed kubeadm control plane implies the kubeadm-worker profile for worker hosts")
	}
	if clusterSettings.Managed() && clusterSettings.ControlPlaneDisk == "" {
		slog.Warn("--controlPlaneDisk is not set; Flatcar/CoreOS control-plane hosts will be refused at render time (HTTP 400)")
	}
	if clusterSettings.Distribution == cluster.K0s {
		slog.Info("k0s nodes", "k0sVersion", clusterSettings.K0sVersion, "provider", k0s.Provider(string(clusterSettings.CNI)), "bluefinBinary", k0s.BluefinBinary, "pxeBinary", k0s.PXEBinary)
		if clusterSettings.ControlPlane == cluster.External && clusterSettings.K0sTokenFile == "" && clusterSettings.Kubeconfig == "" {
			slog.Warn("--clusterDistribution=k0s with an external control plane but neither --k0sTokenFile nor --kubeconfig; workers get no k0s units")
		}
	}
	if !s.builtin.Enabled() {
		slog.Info("Builtin Ignition fragment disabled; serving user configs as-is")
	}
	if keyring := viper.GetString(config.BluefinKeyring); keyring != "" {
		slog.Info("Bluefin releases must be signed by the keyring", "keyring", keyring, "repo", viper.GetString(config.BluefinRepo), "oci", viper.GetString(config.BluefinOCI))
	} else {
		slog.Info("Booty does not check Bluefin SHA256SUMS signatures (the netboot initrd does); set --bluefinKeyring to check them before serving", "repo", viper.GetString(config.BluefinRepo), "oci", viper.GetString(config.BluefinOCI))
	}
	if autoOS := viper.GetString(config.AutoRegister); autoOS != "" {
		slog.Warn("Auto-registration enabled: any unknown MAC that boots becomes a registered host", "os", autoOS, "hostnameTemplate", viper.GetString(config.HostnameTemplate))
	}
	if p := viper.GetString(config.Profile); p != "" && !s.builtin.Enabled() {
		slog.Warn("--profile has no effect with --builtin=none", "profile", p)
	}
	if viper.GetBool(config.SecureBoot) {
		trusted, _ := config.ParseSecureBootTrusted(viper.GetString(config.SecureBootTrusted))
		slog.Info("Secure Boot (UEFI HTTP Boot) enabled", "bootURL", config.SecureBootURL(), "bundle", versions.SecureBootBundleVersion(), "trusted", trusted, "efiBootloader", viper.GetString(config.EFIBootloader))
		if !viper.GetBool(config.ProxyDHCP) {
			slog.Warn("--secureBoot without --proxyDHCP: the signed shim is only ever handed out through the ProxyDHCP HTTP Boot OFFER, so no Secure Boot client will reach Booty")
		}
	}
	if viper.GetBool(config.ProxyDHCP) && !viper.GetBool(config.TFTP) {
		slog.Warn("--proxyDHCP with --tftp=false: ProxyDHCP still tells PXE clients to fetch their iPXE bootloader over TFTP from --serverIP, so only UEFI HTTP Boot clients boot unless another TFTP server answers there", "serverIP", viper.GetString(config.ServerIP))
	}
}

// subsystems is everything the servers and background loops share.
type subsystems struct {
	cluster   *cluster.Manager
	platform  *platform.Manager
	catalog   *catalog.Manager
	alerts    *alerts.Manager
	monitor   *monitor.Monitor
	minter    *kubeadm.Minter
	pilot     *autopilot.Autopilot
	tracker   *power.Tracker
	bootFiles fs.FS
}

// buildSubsystems prepares the data directory (layout migration, temp
// sweep, state, hardware map) and builds the cluster manager, token
// minter, autopilot and power tracker. Once the hardware map is loaded a
// later failure closes it again.
func buildSubsystems(s startupSettings) (*subsystems, error) {
	dataDir := viper.GetString(config.DataDir)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating data dir %s: %w", dataDir, err)
	}
	if keysFile := viper.GetString(config.SSHAuthorizedKeysFl); keysFile != "" {
		if _, err := ignition.LoadSSHKeys(keysFile, nil); err != nil {
			slog.Warn("SSH authorized keys file is not readable; sshkeys builtin will have no file keys", "file", keysFile, "error", err)
		}
	}
	versions.MigrateReleaseLayout()
	versions.SweepStaleTemp()
	versions.CleanupLegacyRegistry()
	state.Init()
	versions.VerifyLocalArtifacts()
	if err := hardware.Load(); err != nil {
		return nil, err
	}
	subs, err := buildClusterSubsystems(s)
	if err != nil {
		closeHardware()
		return nil, err
	}
	return subs, nil
}

func buildClusterSubsystems(s startupSettings) (*subsystems, error) {
	platformEndpoint := s.cluster.Endpoint
	if platformEndpoint == "" {
		platformEndpoint = viper.GetString(config.ServerIP)
	}
	platformManager, err := platform.Open(config.PlatformPath(), s.platform, platformEndpoint)
	if err != nil {
		return nil, fmt.Errorf("platform state: %w", err)
	}
	platformManager.SetClusterDistribution(viper.GetString(config.ClusterDistribution))
	if platformManager.Mode() != platform.ModeOff {
		slog.Info("Homelab platform mode active", "mode", platformManager.Mode(), "endpoint", platformManager.State().ControlPlaneEndpoint)
		if w := platform.GiteaDBStartupWarning(platformManager.State()); w != "" {
			slog.Warn(w)
		}
	}
	clusterManager, err := cluster.New(s.cluster)
	if err != nil {
		return nil, err
	}
	if clusterManager.PKI != nil {
		slog.Warn("Booty holds the cluster CA; --dataDir/cluster/ is cluster-admin material", "dir", clusterManager.PKI.Dir())
	}
	minter, err := newJoinMinter(clusterManager)
	if err != nil {
		return nil, err
	}
	if clusterManager.Settings.Distribution == cluster.K0s {
		clusterManager.Minter = minter
	}
	if minter == nil {
		if file := viper.GetString(config.JoinStringFile); file != "" {
			if _, err := config.StaticJoinString(); err != nil {
				slog.Warn("Join string file is not readable; hosts will get an empty JOIN_STRING until it is", "file", file, "error", err)
			}
		}
	}
	pilot, err := newAutopilot(s.autopilot, minter)
	if err != nil {
		return nil, err
	}
	tracker, err := newPowerTracker(pilot)
	if err != nil {
		return nil, err
	}
	if server.DefaultTemplateInUse() {
		slog.Info("No Butane template found; serving the embedded default", "path", config.DataPath(config.DefaultIgnitionFile))
	}
	bootFiles, err := fs.Sub(booty.BootFiles, "boot")
	if err != nil {
		return nil, fmt.Errorf("embedded boot files: %w", err)
	}
	ensureBootFilesInDataDir(bootFiles)
	catalogManager, err := catalog.Open(config.PlatformPath(), platformManager)
	if err != nil {
		return nil, fmt.Errorf("catalog state: %w", err)
	}
	if u := os.Getenv("BOOTY_GITEA_URL"); u != "" {
		catalogManager.GiteaURL = u
	} else {
		catalogManager.GiteaURL = platform.DefaultGiteaHostURL
	}
	alertsManager, err := alerts.Open(config.PlatformPath(), platformManager)
	if err != nil {
		return nil, fmt.Errorf("alerts state: %w", err)
	}
	if u := os.Getenv("BOOTY_GITEA_URL"); u != "" {
		alertsManager.GiteaURL = u
	} else {
		alertsManager.GiteaURL = platform.DefaultGiteaHostURL
	}
	if hp := strings.TrimSpace(config.ServerHostPort()); hp != "" && !strings.HasPrefix(hp, ":") {
		alertsManager.BootyURL = "http://" + hp
	} else if platformEndpoint != "" {
		alertsManager.BootyURL = fmt.Sprintf("http://%s:%d", platformEndpoint, viper.GetInt(config.HttpPort))
	}
	k8sProvider := func() *k8s.Client {
		if pilot != nil && pilot.Client != nil {
			return pilot.Client
		}
		if kcPath := viper.GetString(config.Kubeconfig); kcPath != "" {
			if raw, err := os.ReadFile(kcPath); err == nil {
				if cfg, err := kubeadm.ParseKubeconfig(raw, filepath.Dir(kcPath)); err == nil {
					return k8s.FromConfig(cfg)
				}
			}
		}
		if clusterManager != nil && clusterManager.PKI != nil {
			ep := platformManager.State().ControlPlaneEndpoint
			if ep == "" {
				ep = clusterManager.Settings.Endpoint
			}
			if ep != "" {
				if raw, err := clusterManager.PKI.AdminKubeconfig(ep); err == nil {
					if cfg, err := kubeadm.ParseKubeconfig(raw, ""); err == nil {
						return k8s.FromConfig(cfg)
					}
				}
			}
		}
		return nil
	}
	monitorService := monitor.New(platformManager, alertsManager, k8sProvider)
	return &subsystems{
		cluster:   clusterManager,
		platform:  platformManager,
		catalog:   catalogManager,
		alerts:    alertsManager,
		monitor:   monitorService,
		minter:    minter,
		pilot:     pilot,
		tracker:   tracker,
		bootFiles: bootFiles,
	}, nil
}

// runningServers are the listeners started by startServers; errCh carries
// their fatal errors.
type runningServers struct {
	tftp  *tftp.Server
	http  *http.Server
	dhcp  *dhcp.Server
	errCh chan error
}

// loadNotifyToken returns the /alerts/notify bearer token, creating
// <dataDir>/auth/notify.token on first use. Only the platform's in-cluster
// jobs present it, so with --platform=off (or no platform manager) it
// returns "" and neither reads nor creates the file (S1): an off start
// leaves auth/ alone, and a token an earlier start wrote stays as it is.
func loadNotifyToken(pm *platform.Manager) (string, error) {
	if pm == nil || pm.Mode() == platform.ModeOff {
		return "", nil
	}
	key, err := auth.LoadOrCreateKey(filepath.Join(viper.GetString(config.DataDir), config.AuthDir, "notify.token"))
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// startServers starts TFTP (unless --tftp=false, which leaves srv.tftp
// nil), HTTP and (with --proxyDHCP) ProxyDHCP, stopping the ones already
// running when a later one fails. ctx bounds background work the HTTP
// handlers start (the version check after a pin change).
func startServers(ctx context.Context, subs *subsystems) (*runningServers, error) {
	srv := &runningServers{errCh: make(chan error, 4)}
	var err error
	if viper.GetBool(config.TFTP) {
		srv.tftp, err = tftp.Start(tftp.Config{
			Port:      viper.GetInt(config.TFTPPort),
			BlockSize: viper.GetInt(config.TFTPBlockSize),
			BootFiles: subs.bootFiles,
		}, srv.errCh)
		if err != nil {
			return nil, err
		}
	} else {
		slog.Info("TFTP disabled (--tftp=false)")
	}

	webFS, err := fs.Sub(booty.WebDist, "web/dist")
	if err != nil {
		srv.tftp.Shutdown(5 * time.Second)
		return nil, fmt.Errorf("embedded web ui: %w", err)
	}
	authn, err := newAuthenticator()
	if err != nil {
		srv.tftp.Shutdown(5 * time.Second)
		return nil, err
	}
	notifyToken, err := loadNotifyToken(subs.platform)
	if err != nil {
		srv.tftp.Shutdown(5 * time.Second)
		return nil, fmt.Errorf("notify token: %w", err)
	}
	srv.http, err = server.Start(server.Options{
		Auth:        authn,
		NotifyToken: notifyToken,
		Context:     ctx,
		WebFS:       webFS,
		WebDir:      viper.GetString(config.WebDir),
		BootFiles:   subs.bootFiles,
		Minter:      subs.minter,
		Cluster:     subs.cluster,
		Platform:    subs.platform,
		Catalog:     subs.catalog,
		Alerts:      subs.alerts,
		Monitor:     subs.monitor,
		Autopilot:   subs.pilot,
		Power:       subs.tracker,
	}, srv.errCh)
	if err != nil {
		srv.tftp.Shutdown(5 * time.Second)
		return nil, err
	}

	if viper.GetBool(config.ProxyDHCP) {
		srv.dhcp, err = startProxyDHCP(srv.errCh)
		if err != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if herr := srv.http.Shutdown(shutdownCtx); herr != nil {
				slog.Warn("HTTP shutdown failed", "error", herr)
			}
			srv.tftp.Shutdown(5 * time.Second)
			return nil, err
		}
	}
	return srv, nil
}

// initialVersionChecks run once at startup, in order, before the scheduler
// takes over.
var initialVersionChecks = []versions.Job{
	{Name: "flatcar", Fn: versions.FlatcarVersionCheck},
	{Name: "coreos", Fn: versions.CoreOSVersionCheck},
	{Name: "bluefin", Fn: versions.BluefinVersionCheck},
	{Name: "secureboot", Fn: versions.SecureBootVersionCheck},
}

// background holds the scheduler, the long-running loops and the startup
// version checks so shutdown can stop the scheduler and wait for the rest.
type background struct {
	scheduler gocron.Scheduler
	// loops tracks the autopilot, controller and power tracker goroutines,
	// which write the hardware map; shutdown waits for them before
	// flushing it.
	loops         sync.WaitGroup
	initialChecks sync.WaitGroup
}

// goLoop runs fn in a goroutine tracked by bg.loops.
func (bg *background) goLoop(fn func()) {
	bg.loops.Add(1)
	go func() {
		defer bg.loops.Done()
		fn()
	}()
}

// startBackground starts the autopilot, power tracker, startup version
// checks and the update scheduler. A scheduler that fails to start is
// logged at error level and recorded as the "scheduler" sync error, which
// /info reports.
func startBackground(ctx context.Context, subs *subsystems) *background {
	bg := &background{}
	bg.goLoop(func() { subs.pilot.LogStatus(ctx) })
	if controller := subs.pilot.Controller; controller != nil {
		bg.goLoop(func() { controller.Run(ctx) })
	}
	bg.goLoop(func() { subs.tracker.Run(ctx) })
	if subs.monitor != nil && subs.platform != nil && subs.platform.Mode() != platform.ModeOff {
		bg.goLoop(func() { subs.monitor.Run(ctx) })
	}

	bg.initialChecks.Add(1)
	go func() {
		defer bg.initialChecks.Done()
		runVersionChecks(ctx, initialVersionChecks)
	}()

	extraJobs := []versions.Job{{Name: "secureboot", Fn: versions.SecureBootVersionCheck}}
	if subs.minter != nil {
		minter := subs.minter
		extraJobs = append(extraJobs, versions.Job{Name: "bootstrap-token-cleanup", Fn: func(ctx context.Context) { cleanupJoinTokens(ctx, minter) }})
	}
	bg.scheduler = startScheduler(ctx, viper.GetString(config.UpdateSchedule), extraJobs)
	return bg
}

// startScheduler starts the update scheduler, whose jobs run with ctx; on
// failure it returns nil after logging the error and recording it for /info.
func startScheduler(ctx context.Context, schedule string, extraJobs []versions.Job) gocron.Scheduler {
	scheduler, err := versions.StartScheduler(ctx, schedule, extraJobs...)
	if err != nil {
		slog.Error("Scheduler failed to start; periodic checks disabled", "schedule", schedule, "error", err)
		state.SetSyncError(schedulerSyncError, fmt.Errorf("periodic checks disabled: %w", err))
		return nil
	}
	state.ClearSyncError(schedulerSyncError)
	return scheduler
}

// schedulerSyncError is the /info syncErrors key of a scheduler that did
// not start.
const schedulerSyncError = "scheduler"

// runVersionChecks runs checks in order with ctx and stops early once ctx
// is done; cancelling ctx also cuts short the check already running.
func runVersionChecks(ctx context.Context, checks []versions.Job) {
	for _, check := range checks {
		if ctx.Err() != nil {
			slog.Info("Shutting down; skipping the remaining startup version checks", "next", check.Name)
			return
		}
		check.Fn(ctx)
	}
}

// initialChecksTimeout bounds how long shutdown waits for the startup
// version checks.
const initialChecksTimeout = 10 * time.Second

// loopsTimeout bounds how long shutdown waits for the background loops
// before flushing the hardware map without them.
const loopsTimeout = 10 * time.Second

// waitForShutdown blocks until a signal or a fatal server error, then
// stops everything: background loops (cancel), the scheduler, the HTTP
// server; waits (bounded) for the loops so their last hardware map updates
// are in, flushes the hardware map's pending writes, stops TFTP and
// ProxyDHCP, and waits (bounded) for the startup version checks.
func waitForShutdown(ctx context.Context, cancel context.CancelFunc, srv *runningServers, bg *background) error {
	var runErr error
	select {
	case <-ctx.Done():
		slog.Info("Shutdown signal received")
	case runErr = <-srv.errCh:
		slog.Error("Server failed", "error", runErr)
	}
	cancel()

	if bg.scheduler != nil {
		if err := bg.scheduler.Shutdown(); err != nil {
			slog.Warn("Scheduler shutdown failed", "error", err)
		}
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := srv.http.Shutdown(shutdownCtx); err != nil {
		slog.Error("HTTP shutdown failed", "error", err)
		runErr = errors.Join(runErr, err)
	} else {
		slog.Info("HTTP server stopped")
	}
	waitBounded(&bg.loops, loopsTimeout, "Background loops still running at shutdown; flushing the hardware map without their last updates")
	closeHardware()
	srv.tftp.Shutdown(10 * time.Second)
	if srv.dhcp != nil {
		srv.dhcp.Shutdown(10 * time.Second)
	}
	waitBounded(&bg.initialChecks, initialChecksTimeout, "Startup version checks still running at shutdown; exiting without them")
	slog.Info("Booty stopped")
	return runErr
}

// waitBounded waits for wg up to timeout, logging warning when it times
// out; it reports whether wg finished.
func waitBounded(wg *sync.WaitGroup, timeout time.Duration, warning string) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		slog.Warn(warning, "waited", timeout)
		return false
	}
}

// closeHardware flushes the hardware map's batched writes and stops its
// flush timer.
func closeHardware() {
	if err := hardware.Close(); err != nil {
		slog.Error("Flushing the hardware map failed", "error", err)
	}
}

// ensureBootFilesInDataDir copies the embedded iPXE binaries into DataDir when
// absent so DHCP setups pointing at /data/<name> keep working; the TFTP and
// /boot/ endpoints always serve the embedded copies.
func ensureBootFilesInDataDir(bootFiles fs.FS) {
	for _, name := range config.BootFileNames {
		data, err := fs.ReadFile(bootFiles, name)
		if err != nil {
			slog.Warn("Embedded boot file missing", "name", name, "error", err)
			continue
		}
		if err := config.EnsureFile(config.DataPath(name), data, 0o644); err != nil {
			slog.Warn("Could not write boot file to data dir", "name", name, "error", err)
		}
	}
}

func startProxyDHCP(errCh chan<- error) (*dhcp.Server, error) {
	port67, port4011, err := dhcp.ParsePorts(viper.GetString(config.ProxyDHCPPorts))
	if err != nil {
		return nil, err
	}
	efiFile, httpBootFile := dhcp.DefaultEFIFile, dhcp.DefaultHTTPBootEFIFile
	if viper.GetString(config.EFIBootloader) == config.EFIBootloaderSnponly {
		efiFile, httpBootFile = "snponly.efi", dhcp.SnponlyHTTPBootEFIFile
	}
	return dhcp.Start(dhcp.Config{
		Listen:          viper.GetString(config.ProxyDHCPListen),
		ServerIP:        net.ParseIP(viper.GetString(config.ServerIP)),
		Relay:           viper.GetBool(config.ProxyDHCPRelay),
		EFIFile:         efiFile,
		HTTPBoot:        viper.GetBool(config.SecureBoot),
		HTTPBootBase:    config.SecureBootURL(),
		HTTPBootEFIFile: httpBootFile,
		HostHTTPBoot:    server.BluefinHTTPBoot,
		Port67:          port67,
		Port4011:        port4011,
	}, errCh)
}

// newJoinMinter picks where bootstrap tokens are minted. Under kubeadm that
// is --kubeadmJoin=auto's business (nil in static mode): through
// --kubeconfig when set, with Booty's own CA for a managed control plane,
// otherwise in-cluster as before. Under k0s no flag is needed: workers get
// a per-boot token through --kubeconfig (external) or Booty's CA (managed)
// and fall back to the pre-shared token; nil when neither applies.
func newJoinMinter(m *cluster.Manager) (*kubeadm.Minter, error) {
	ttl := viper.GetDuration(config.JoinTokenTTL)
	if m.Settings.Distribution == cluster.K0s {
		return newK0sMinter(m, ttl)
	}
	if viper.GetString(config.KubeadmJoin) != config.KubeadmJoinAuto {
		return nil, nil
	}
	switch {
	case m.Settings.Kubeconfig != "":
		minter, err := kubeadm.FromKubeconfig(m.Settings.Kubeconfig, ttl)
		if err != nil {
			return nil, fmt.Errorf("--%s: %w", config.Kubeconfig, err)
		}
		slog.Info("Minting kubeadm join tokens through --kubeconfig", "apiServer", minter.APIServer(), "ttl", ttl)
		return minter, nil
	case m.Settings.Managed() && m.PKI != nil:
		endpoint, err := m.Endpoint(hardware.Snapshot().Hosts)
		if err != nil {
			slog.Warn("--kubeadmJoin=auto with a managed control plane but no endpoint yet; join tokens cannot be minted until it resolves", "error", err)
			return kubeadm.New(kubeadm.KubeConfig{}, ttl), nil
		}
		minter, err := kubeadm.FromCA(m.PKI, endpoint, ttl)
		if err != nil {
			return nil, err
		}
		slog.Info("Minting kubeadm join tokens with the Booty cluster CA", "apiServer", minter.APIServer(), "ttl", ttl)
		return minter, nil
	}
	minter := kubeadm.InCluster(ttl)
	if minter.APIServer() == "" {
		slog.Warn("--kubeadmJoin=auto but not running in a cluster; join tokens cannot be minted and workers will boot without joining")
	} else {
		slog.Info("Minting kubeadm join tokens through the Kubernetes API", "apiServer", minter.APIServer(), "ttl", ttl)
	}
	return minter, nil
}

func newK0sMinter(m *cluster.Manager, ttl time.Duration) (*kubeadm.Minter, error) {
	switch {
	case m.Settings.Kubeconfig != "":
		minter, err := kubeadm.FromKubeconfig(m.Settings.Kubeconfig, ttl)
		if err != nil {
			return nil, fmt.Errorf("--%s: %w", config.Kubeconfig, err)
		}
		if minter.CACert() == nil {
			return nil, fmt.Errorf("--%s: the cluster entry needs a certificate-authority(-data) for k0s worker tokens to embed", config.Kubeconfig)
		}
		slog.Info("Minting k0s worker join tokens through --kubeconfig", "apiServer", minter.APIServer(), "ttl", ttl)
		return minter, nil
	case m.Settings.Managed() && m.PKI != nil:
		endpoint, err := m.Endpoint(hardware.Snapshot().Hosts)
		if err != nil {
			slog.Warn("Managed k0s control plane without an endpoint yet; workers get the pre-shared token until Booty restarts with one", "error", err)
			return nil, nil
		}
		minter, err := kubeadm.FromCA(m.PKI, endpoint, ttl)
		if err != nil {
			return nil, err
		}
		slog.Info("Minting k0s worker join tokens with the Booty cluster CA; the pre-shared token stays the fallback while the controller is down", "apiServer", minter.APIServer(), "ttl", ttl)
		return minter, nil
	}
	return nil, nil
}

// newAutopilot builds the autopilot. With the mode off it still exists
// (GET /autopilot answers {mode:off}) but has no controller and never
// touches a cluster; otherwise the cluster client shares the minter's
// transport when there is one, else comes from --kubeconfig or the
// in-cluster environment, and the controller is started once the HTTP
// server is up.
// newAutopilot builds the autopilot (client, chooser and, unless the mode
// is off, the controller). The client and chooser are built even when the
// mode is off: the power buttons drain and reboot through them.
func newAutopilot(s autopilot.Settings, minter *kubeadm.Minter) (*autopilot.Autopilot, error) {
	var shared *kubeadm.Client
	if minter != nil {
		shared = minter.Client()
	}
	return autopilot.Setup(s, shared)
}

// newPowerTracker wires the power tracker to the hardware map, the
// autopilot's cluster client and chooser, and its controller when one
// runs (docs/plans/2026-09-30-power.md).
func newPowerTracker(a *autopilot.Autopilot) (*power.Tracker, error) {
	opts := power.Options{Fleet: power.LiveFleet{}}
	if a != nil {
		if a.Client != nil && a.Client.Configured() {
			opts.Cluster = a.Client
		}
		if a.Chooser != nil {
			opts.Actuators = a.Chooser
		}
		if a.Controller != nil {
			opts.Autopilot = a.Controller
		}
	}
	return power.New(opts)
}

func cleanupJoinTokens(ctx context.Context, minter *kubeadm.Minter) {
	deleted, err := minter.Cleanup(ctx)
	if err != nil {
		slog.Warn("Expired bootstrap token cleanup incomplete", "deleted", deleted, "error", err)
		return
	}
	slog.Debug("Expired bootstrap token cleanup done", "deleted", deleted)
}

func configureLogging(debug bool) {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}
