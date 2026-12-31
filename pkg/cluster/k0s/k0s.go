// Package k0s renders what a k0s node needs from Booty, independently of
// how it gets there: the Ignition fragment for Flatcar/Fedora CoreOS
// (pkg/profile) and the Bluefin Server node config (pkg/server) both write
// the same files and units, so /etc/k0s/k0s.yaml, the six PKI files, the
// join token, the bootstrap Secret manifest and the ready/CNI scripts have
// exactly one source.
//
// A controller gets the cluster CA, service-account keys and etcd CA under
// /var/lib/k0s/pki before k0s starts for the first time (k0s then signs
// everything else with them), a ClusterConfig with the endpoint and the
// networks, and the pre-shared bootstrap tokens as a Secret manifest that
// k0s applies from /var/lib/k0s/manifests. A worker gets the encoded join
// token at /etc/k0s/token. Every node also gets the containerd registry
// drop-in (ContainerdRegistryFile) in /etc/k0s/containerd.d and the inotify
// sysctl drop-in (InotifySysctlFile) in /etc/sysctl.d. On a PXE-booted OS
// Booty ships its own k0scontroller.service/k0sworker.service around
// /opt/bin/k0s; on Bluefin the k0s sysext brings both units and the
// image's k0s-first-boot.service starts k0sworker.service when
// /etc/k0s/token exists and k0scontroller.service otherwise, so Booty only
// adds the token or /etc/sysconfig/k0s with the controller flags.
package k0s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/cluster/pki"
	"github.com/jeefy/booty/pkg/cluster/token"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/config"
	"gopkg.in/yaml.v3"
)

// Pinned release. Checked against the GitHub releases API on 2026-09-26:
// https://github.com/k0sproject/k0s/releases/tag/v1.36.4%2Bk0s.0 ships
// k0s-v1.36.4+k0s.0-amd64 (262445792 bytes) with this sha256 both in the
// release's sha256sums.txt and as the asset digest. Bluefin Server 26.08.0
// runs the same version as /usr/bin/k0s.
const (
	DefaultVersion = config.DefaultK0sVersion
	DefaultSHA256  = "ca1e9e68107335846e8296777fce2ccd654284e6265b4b5d32c34ead872af98f"
)

// Paths on the node.
const (
	PXEBinary     = "/opt/bin/k0s"
	BluefinBinary = "/usr/bin/k0s"

	ConfigDir       = "/etc/k0s"
	ConfigPath      = ConfigDir + "/k0s.yaml"
	TokenPath       = ConfigDir + "/token"
	DataDir         = "/var/lib/k0s"
	PKIDir          = DataDir + "/pki"
	AdminKubeconfig = PKIDir + "/admin.conf"
	ManifestsDir    = DataDir + "/manifests/booty"
	TokensManifest  = ManifestsDir + "/tokens.yaml"
	ContainerdDir   = DataDir + "/containerd"

	// ContainerdSocket and ContainerdContentDir are the socket and the
	// content store of the containerd k0s runs. Stock containerd's are
	// /run/containerd/containerd.sock and
	// /var/lib/containerd/io.containerd.content.v1.content.
	ContainerdSocket     = "/run/k0s/containerd.sock"
	ContainerdContentDir = ContainerdDir + "/io.containerd.content.v1.content"

	// ContainerdDropInDir is where k0s's containerd.toml imports extra
	// containerd config from; k0s restarts containerd on every create,
	// write, remove or rename there, even a write of the same bytes.
	// ContainerdRegistryDropIn is Booty's file in it.
	ContainerdDropInDir      = ConfigDir + "/containerd.d"
	ContainerdRegistryDropIn = ContainerdDropInDir + "/booty-registry.toml"
	// RegistryConfigDir is the registry host directory (hosts.toml per
	// registry) containerd reads on every k0s node, and the one Spegel
	// writes its mirror config into.
	RegistryConfigDir = "/etc/containerd/certs.d"

	// SysctlDir is where systemd-sysctl.service reads the local sysctl
	// drop-ins from; InotifySysctlDropIn is Booty's file in it.
	SysctlDir           = "/etc/sysctl.d"
	InotifySysctlDropIn = SysctlDir + "/60-booty-inotify.conf"

	ScriptDir          = "/opt/booty"
	ClusterReadyScript = ScriptDir + "/cluster-ready.sh"

	// PXEMarker and BluefinMarker are where the CNI install leaves its
	// done-marker: the control-plane disk on a PXE host (RAM root), /var on
	// Bluefin (persistent with a stateDisk or once installed).
	PXEMarker     = cni.MarkerPath
	BluefinMarker = "/var/lib/booty/cni-applied"

	// BluefinSysconfig is the EnvironmentFile of the k0s sysext's
	// k0scontroller.service; K0S_CONTROLLER_ARGS replaces its single-node
	// default.
	BluefinSysconfig = "/etc/sysconfig/k0s"
	// BluefinWorkerDropIn adds node labels to the sysext's worker unit.
	BluefinWorkerDropIn = "/etc/systemd/system/k0sworker.service.d/10-booty-labels.conf"
)

// Unit names. ControllerUnit and WorkerUnit are also the names of the
// units Bluefin's k0s sysext ships.
const (
	ControllerUnit   = "k0scontroller.service"
	WorkerUnit       = "k0sworker.service"
	InstallUnit      = "booty-k0s-install.service"
	UnitClusterReady = "booty-cluster-ready.service"

	// ControllerFlags are the k0s controller flags on every OS: the
	// controller also runs a worker, and helm/autopilot are disabled as in
	// Bluefin's stock unit (whose --single is dropped so the node can be
	// joined).
	ControllerFlags = "-c " + ConfigPath + " --enable-worker --disable-components=helm,autopilot"
	ControllerArgs  = "controller " + ControllerFlags
	WorkerArgs      = "worker --token-file " + TokenPath
)

type Role = token.K0sRole

const (
	Controller = token.K0sController
	Worker     = token.K0sWorker
)

// VersionPattern is what --k0sVersion must look like: a k0s release tag.
var VersionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.[0-9]+\+k0s\.[0-9]+$`)

// ValidateVersion rejects anything but a k0s release tag of v1.36 or
// later. Older k0s releases bundle containerd 1.7, which refuses to start
// with the version 3 config in ContainerdRegistryFile.
func ValidateVersion(v string) error {
	m := VersionPattern.FindStringSubmatch(v)
	if m == nil {
		return fmt.Errorf("invalid --%s %q: must be a k0s release tag such as %s", config.K0sVersion, v, DefaultVersion)
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	if errMajor != nil || errMinor != nil || major < 1 || major == 1 && minor < 36 {
		return fmt.Errorf("unsupported --%s %q: Booty needs k0s v1.36 or later, the first with containerd 2", config.K0sVersion, v)
	}
	return nil
}

// NormalizeArch maps common architecture aliases to k0s release asset suffixes.
func NormalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "", "amd64", "x86_64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

// DownloadURL is the amd64 binary of version on GitHub; the tag's '+' is
// percent-encoded as the releases API does.
func DownloadURL(version string) string {
	return DownloadURLForArch(version, "amd64")
}

// DownloadURLForArch returns the k0s release binary URL for version and arch.
func DownloadURLForArch(version, arch string) string {
	return releaseBase(version) + "/k0s-" + escape(version) + "-" + NormalizeArch(arch)
}

// ChecksumsURL is the release's sha256sums.txt, used when version is not
// the pinned one.
func ChecksumsURL(version string) string {
	return releaseBase(version) + "/sha256sums.txt"
}

// PinnedSHA256 is the checksum baked into Booty for version on amd64, empty
// for any other version (the install script then verifies against sha256sums.txt).
func PinnedSHA256(version string) string {
	return PinnedSHA256ForArch(version, "amd64")
}

// PinnedSHA256ForArch returns the baked-in checksum for (version, arch), or
// empty when not pinned.
func PinnedSHA256ForArch(version, arch string) string {
	if version == DefaultVersion && NormalizeArch(arch) == "amd64" {
		return DefaultSHA256
	}
	return ""
}

func releaseBase(version string) string {
	return "https://github.com/k0sproject/k0s/releases/download/" + escape(version)
}

func escape(version string) string { return strings.ReplaceAll(version, "+", "%2B") }

// Provider maps --cni to spec.network.provider: calico is k0s's built-in
// Calico, none keeps k0s's default kube-router (the node is Ready out of
// the box), cilium and flannel are installed by Booty's CNI oneshot on top
// of provider custom.
func Provider(cniName string) string {
	switch cniName {
	case cni.Calico:
		return "calico"
	case cni.None:
		return "kuberouter"
	}
	return "custom"
}

// Custom reports whether Booty installs the CNI itself (provider custom).
func Custom(cniName string) bool { return Provider(cniName) == "custom" }

// File and Unit are the renderer-agnostic outputs.
type File struct {
	Path     string
	Mode     int
	Contents string
}

// Unit is a whole unit file; WantedBy is the target it is enabled into
// (empty: installed but not enabled).
type Unit struct {
	Name     string
	Contents string
	WantedBy string
}

// Node is everything a k0s node gets from Booty. Files are sorted by path,
// so two renders of the same input compare equal.
type Node struct {
	Role  Role
	OS    string
	Files []File
	Units []Unit
}

// Options is what Render needs. Endpoint is host[:port] (port defaults to
// 6443); Server is Booty's host[:port] for POST /cluster/ready. A
// controller needs PKI (the six files) and Secrets (the bootstrap Secret
// manifest); a worker needs WorkerToken (the encoded join token).
type Options struct {
	Role        Role
	OS          string
	Server      string
	Endpoint    string
	PodCIDR     string
	ServiceCIDR string
	CNI         string
	CNIRelease  string
	PKI         map[string][]byte
	Secrets     []byte
	WorkerToken string
	// Labels are node labels (k=v) the kubelet registers with, passed
	// as k0s --labels.
	Labels []string
}

// PKIFiles are the six files k0s reads from /var/lib/k0s/pki, keyed by
// their path relative to it; the order is the order they are rendered in.
var PKIFiles = []string{pki.CACertFile, pki.CAKeyFile, pki.SAKeyFile, pki.SAPubFile, pki.EtcdCACertFile, pki.EtcdCAKeyFile}

// platform is what differs between a PXE-booted OS and Bluefin.
type platform struct {
	binary  string
	pxe     bool
	marker  string
	install string // unit the k0s service waits for; empty when the binary is in the image
}

func platformFor(os string) (platform, error) {
	switch os {
	case "", "flatcar", "coreos":
		return platform{binary: PXEBinary, pxe: true, marker: PXEMarker, install: InstallUnit}, nil
	case "bluefin":
		return platform{binary: BluefinBinary, marker: BluefinMarker}, nil
	}
	return platform{}, fmt.Errorf("k0s: unsupported os %q", os)
}

// Render builds the Node for o.
func Render(o Options) (*Node, error) {
	p, err := platformFor(o.OS)
	if err != nil {
		return nil, err
	}
	if o.Role != Controller && o.Role != Worker {
		return nil, fmt.Errorf("k0s: unsupported role %q", o.Role)
	}
	if strings.ContainsAny(o.Server+o.Endpoint, " \t\r\n\"'`$\\") {
		return nil, errors.New("k0s: server and endpoint must not contain whitespace or quotes")
	}
	for _, l := range o.Labels {
		if !labelRe.MatchString(l) {
			return nil, fmt.Errorf("k0s: invalid node label %q", l)
		}
	}
	n := &Node{Role: o.Role, OS: o.OS}
	if o.Role == Worker {
		err = n.worker(o, p)
	} else {
		err = n.controller(o, p)
	}
	if err != nil {
		return nil, err
	}
	n.Files = append(n.Files, ContainerdRegistryFile(), InotifySysctlFile())
	sort.Slice(n.Files, func(i, j int) bool { return n.Files[i].Path < n.Files[j].Path })
	return n, nil
}

// containerdRegistryDropInContents sets the CRI registry config_path to the
// single directory RegistryConfigDir. containerd 2.x defaults config_path
// to "/etc/containerd/certs.d:/etc/docker/certs.d", but the transfer
// service it pulls images with since 2.1 treats config_path as one
// directory, so with the default no hosts.toml applies and every pull goes
// straight to the upstream registry (containerd#14747). version = 3 matches
// k0s's own containerd.toml; k0s refuses to start with an older-version
// drop-in.
const containerdRegistryDropInContents = `version = 3

[plugins."io.containerd.cri.v1.images".registry]
  config_path = "` + RegistryConfigDir + `"
`

// ContainerdRegistryFile is the containerd drop-in every k0s node gets,
// written before k0s starts so that containerd's first pull already reads
// RegistryConfigDir.
func ContainerdRegistryFile() File {
	return File{Path: ContainerdRegistryDropIn, Mode: 0o644, Contents: containerdRegistryDropInContents}
}

// inotifySysctlDropInContents raises the per-user inotify limits. The
// kernel allows 128 instances per uid (fs.inotify.max_user_instances) and
// sizes fs.inotify.max_user_watches from RAM. On a k0s controller with its
// worker, root alone holds more than 128 instances: k0s, containerd and
// its shims, the kubelet, the control plane, systemd and the containers
// that run as root. Past the limit inotify_init1 fails with EMFILE and
// systemd cannot start root's user manager. The file name's 60 is the
// start of the range sysctl.d(5) recommends for /etc: it overrides the
// OS's own drop-ins and yields to an administrator's later file.
const inotifySysctlDropInContents = `# Written by Booty: a k0s node needs more inotify instances and watches per user than the kernel's defaults.
fs.inotify.max_user_instances = 8192
fs.inotify.max_user_watches = 524288
`

// InotifySysctlFile is the sysctl drop-in every k0s node gets.
// systemd-sysctl.service applies it at boot, before k0s starts; bootyctl up
// and join, which run on a booted host, apply it themselves.
func InotifySysctlFile() File {
	return File{Path: InotifySysctlDropIn, Mode: 0o644, Contents: inotifySysctlDropInContents}
}

func (n *Node) worker(o Options, p platform) error {
	join, err := token.ParseK0s(o.WorkerToken)
	if err != nil {
		return fmt.Errorf("k0s worker: %w", err)
	}
	if join.Role != Worker {
		return fmt.Errorf("k0s worker: token is a %s token", join.Role)
	}
	n.Files = append(n.Files, File{Path: TokenPath, Mode: 0o600, Contents: o.WorkerToken + "\n"})
	n.service(p, WorkerUnit, "k0s worker", WorkerArgs+LabelFlag(o.Labels))
	if !p.pxe && len(o.Labels) > 0 {
		// The sysext's worker unit takes no extra flags; a drop-in
		// replaces its ExecStart with the same command plus --labels.
		n.Files = append(n.Files, File{Path: BluefinWorkerDropIn, Mode: 0o644, Contents: "[Service]\nExecStart=\nExecStart=" + p.binary + " " + WorkerArgs + LabelFlag(o.Labels) + "\n"})
	}
	return nil
}

func (n *Node) controller(o Options, p platform) error {
	if o.Server == "" || o.Endpoint == "" {
		return errors.New("k0s controller: Server and Endpoint are required")
	}
	for _, name := range PKIFiles {
		data, ok := o.PKI[name]
		if !ok || len(data) == 0 {
			return fmt.Errorf("k0s controller: PKI file %s missing", name)
		}
		n.Files = append(n.Files, File{Path: PKIDir + "/" + name, Mode: 0o600, Contents: string(data)})
	}
	if len(o.Secrets) == 0 {
		return errors.New("k0s controller: bootstrap Secret manifest missing")
	}
	cfg, err := ConfigYAML(o.Endpoint, o.PodCIDR, o.ServiceCIDR, o.CNI)
	if err != nil {
		return err
	}
	n.Files = append(n.Files,
		File{Path: ConfigPath, Mode: 0o600, Contents: string(cfg)},
		File{Path: TokensManifest, Mode: 0o600, Contents: string(o.Secrets)},
		File{Path: ClusterReadyScript, Mode: 0o755, Contents: clusterReadyScript(p.binary, o.Server)},
	)
	n.service(p, ControllerUnit, "k0s controller (with embedded worker)", ControllerArgs+LabelFlag(o.Labels))
	n.Units = append(n.Units, Unit{Name: UnitClusterReady, Contents: clusterReadyUnit, WantedBy: "multi-user.target"})
	if Custom(o.CNI) {
		install, err := cni.Render(o.CNI, o.CNIRelease, o.PodCIDR, cni.Target{
			After:      ControllerUnit,
			Weak:       true,
			Kubectl:    p.binary + " kubectl",
			Kubeconfig: AdminKubeconfig,
			Marker:     p.marker,
		})
		if err != nil {
			return err
		}
		n.Files = append(n.Files, File{Path: cni.ScriptPath, Mode: 0o755, Contents: install.Script})
		n.Units = append(n.Units, Unit{Name: cni.UnitName, Contents: install.Unit, WantedBy: "multi-user.target"})
	}
	return nil
}

// service adds the k0s service itself: a whole unit on a PXE-booted OS.
// On Bluefin the sysext's units run k0s; a controller gets its flags
// through /etc/sysconfig/k0s, a worker needs nothing beyond the token.
func (n *Node) service(p platform, name, description, args string) {
	if !p.pxe {
		if name == ControllerUnit {
			n.Files = append(n.Files, File{Path: BluefinSysconfig, Mode: 0o644, Contents: "K0S_CONTROLLER_ARGS=" + strings.TrimPrefix(args, "controller ") + "\n"})
		}
		return
	}
	n.Units = append(n.Units, Unit{Name: name, Contents: pxeUnit(p, description, args), WantedBy: "multi-user.target"})
}

// pxeUnit follows the unit `k0s install` writes (Delegate, KillMode,
// limits, Restart=always), ordered after Booty's install oneshot and the
// state mounts.
func pxeUnit(p platform, description, args string) string {
	return `[Unit]
Description=` + description + `
Documentation=https://docs.k0sproject.io
Wants=network-online.target
After=network-online.target ` + p.install + `
Requires=` + p.install + `
RequiresMountsFor=` + DataDir + `

[Service]
ExecStart=` + p.binary + ` ` + args + `
RestartSec=10
Delegate=yes
KillMode=process
LimitCORE=infinity
TasksMax=infinity
TimeoutStartSec=0
LimitNOFILE=999999
Restart=always

[Install]
WantedBy=multi-user.target
`
}

// clusterReadyUnit only Wants= the controller: k0scontroller.service is a
// long-running service with Restart=always, and this oneshot has its own
// retry loop until admin.conf exists and /readyz answers.
const clusterReadyUnit = `[Unit]
Description=Tell Booty the control plane answers (POST /cluster/ready)
Wants=` + ControllerUnit + ` network-online.target
After=` + ControllerUnit + ` network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
Restart=on-failure
RestartSec=30s
ExecStart=` + ClusterReadyScript + `

[Install]
WantedBy=multi-user.target
`

func clusterReadyScript(binary, server string) string {
	return `#!/bin/bash
set -euo pipefail
if [ ! -f ` + AdminKubeconfig + ` ]; then
  echo "k0s controller has not written ` + AdminKubeconfig + ` yet" >&2
  exit 1
fi
KUBECONFIG=` + AdminKubeconfig + ` ` + binary + ` kubectl get --raw /readyz >/dev/null
set -- $(ip -o route get 1); while [ $# -gt 1 ] && [ "$1" != dev ]; do shift; done; MAC=$(cat /sys/class/net/$2/address)
curl -fsS --retry 5 --retry-connrefused -X POST "http://` + server + `/cluster/ready?mac=$MAC"
echo
`
}

type clusterConfig struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		API struct {
			ExternalAddress string `yaml:"externalAddress"`
			Port            int    `yaml:"port,omitempty"`
		} `yaml:"api"`
		Network struct {
			PodCIDR     string `yaml:"podCIDR"`
			ServiceCIDR string `yaml:"serviceCIDR"`
			Provider    string `yaml:"provider"`
		} `yaml:"network"`
	} `yaml:"spec"`
}

// ConfigYAML renders /etc/k0s/k0s.yaml: a v1beta1 ClusterConfig whose
// spec.api.externalAddress is the endpoint host (its port, when not 6443,
// becomes spec.api.port) and whose network carries the cluster CIDRs and
// the provider for cniName. Everything else keeps k0s's defaults (etcd,
// kube-proxy in iptables mode, konnectivity). Validates with
// `k0s config validate`.
func ConfigYAML(endpoint, podCIDR, serviceCIDR, cniName string) ([]byte, error) {
	host, port, err := config.ParseHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("k0s config: %w", err)
	}
	if podCIDR == "" || serviceCIDR == "" {
		return nil, errors.New("k0s config: podCIDR and serviceCIDR are required")
	}
	var c clusterConfig
	c.APIVersion = "k0s.k0sproject.io/v1beta1"
	c.Kind = "ClusterConfig"
	c.Metadata.Name = "k0s"
	c.Spec.API.ExternalAddress = host
	if port != 0 && port != 6443 {
		c.Spec.API.Port = port
	}
	c.Spec.Network.PodCIDR = podCIDR
	c.Spec.Network.ServiceCIDR = serviceCIDR
	c.Spec.Network.Provider = Provider(cniName)
	out, err := yaml.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("k0s config: %w", err)
	}
	return out, nil
}

// ParseChecksum finds the checksum for the release asset of (version, arch)
// in a sha256sums.txt body ("<hex>  <file>" lines).
func ParseChecksum(sums []byte, version, arch string) string {
	want := "k0s-" + version + "-" + NormalizeArch(arch)
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == want && len(f[0]) == 64 {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

// ResolveSHA256 returns the pinned checksum for (version, arch) or, when not
// pinned, the one published in the release's sha256sums.txt over HTTPS.
func ResolveSHA256(ctx context.Context, client *http.Client, version, arch string) (string, error) {
	if sum := PinnedSHA256ForArch(version, arch); sum != "" {
		return sum, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ChecksumsURL(version), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching k0s checksums: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching k0s checksums: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	sum := ParseChecksum(body, version, arch)
	if sum == "" {
		return "", fmt.Errorf("no checksum for k0s %s %s in %s", version, NormalizeArch(arch), ChecksumsURL(version))
	}
	return sum, nil
}

var labelRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?=([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`)

// LabelFlag is the k0s --labels flag for labels ("" without any). It does
// not check them: Render does, and the other callers pass fixed labels.
func LabelFlag(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	return " --labels=" + strings.Join(labels, ",")
}
