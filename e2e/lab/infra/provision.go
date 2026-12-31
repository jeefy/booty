package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/platform"
)

// NodeCAPath is where ProvisionNode installs the lab CA on a node. The OS
// trust store picks it up through update-ca-trust, and the containerd
// hosts.toml files name it.
const NodeCAPath = "/etc/pki/ca-trust/source/anchors/booty-lab-ca.crt"

// provisionSSHTimeout bounds the wait for root SSH on an installed node.
const provisionSSHTimeout = 10 * time.Minute

// zfsModuleDir exists while the zfs kernel module is loaded. The lab runs
// zfs on a node only once it exists, because zfs would otherwise load the
// module itself: libzfs (OpenZFS 2.2 and newer, libzfs_load_module in
// lib/libzfs/os/linux/libzfs_util_os.c) runs `modprobe zfs` whenever
// neither /dev/zfs nor this directory exists, and no setting turns that
// off (ZFS_MODULE_LOADING, which only ever opted in, is gone since 2.2).
// Opening a /dev/zfs that exists without the module would load it too,
// through the module's devname:zfs alias.
const zfsModuleDir = "/sys/module/zfs"

// settleScript waits until boot has finished and booty-sysext-zfs.service,
// the oneshot that fetches the ZFS sysext on an installed node (spec
// §4.5), is no longer running. The unit stays active once it succeeds
// (RemainAfterExit). When it merged the sysext during this boot it starts
// bluefin-sysext-activate.service with --no-block, so zfs-load-module may
// still be loading. The script then waits up to 2 minutes for moduleDir,
// zfsModuleDir on a node, to exist and `zfs version -j` to print JSON. It
// never loads ZFS itself, because the lab checks that #104's units do: it
// starts no unit, runs no modprobe and runs zfs only once moduleDir
// exists. If ZFS does not answer, the facts check reports it.
func settleScript(moduleDir string) string {
	dir := labenv.ShellQuote(moduleDir)
	return `timeout 600 systemctl is-system-running --wait >/dev/null || true
settled=
for _ in $(seq 60); do
  state=$(systemctl show -P ActiveState booty-sysext-zfs.service)
  case "$state" in
    activating|deactivating|reloading) sleep 10 ;;
    *) settled=1; break ;;
  esac
done
if [ -z "$settled" ]; then
  echo "booty-sysext-zfs.service is still $state after 10 minutes" >&2
  exit 1
fi
for _ in $(seq 60); do
  if [ -d ` + dir + ` ] && zfs version -j 2>/dev/null | jq -e . >/dev/null 2>&1; then
    exit 0
  fi
  sleep 2
done
if [ -d ` + dir + ` ]; then
  echo "zfs version -j printed no JSON within 2 minutes" >&2
else
  echo "the zfs module is not loaded after 2 minutes:" ` + dir + ` "is missing" >&2
fi
exit 0
`
}

// factsScript prints one key=value line per post-install check (spec
// §4.5); nodeProblems judges them. binDir is where the node's binaries go,
// platform.VarLib.BinDir; the probe creates it when it is missing.
// moduleDir is zfsModuleDir on a node: zfs runs only when it exists, so the
// probe does not load ZFS either. smartctl is only reported: Bluefin Server
// does not ship it, and the ZFS agent runs its own (Z13). So is
// zfs-load-module.service's ActiveState/Result, which shows whether the
// image's loader ran.
func factsScript(binDir, moduleDir string) string {
	dir, probe := labenv.ShellQuote(binDir), labenv.ShellQuote(filepath.Join(binDir, ".booty-lab-probe"))
	mod, notLoaded := labenv.ShellQuote(moduleDir), labenv.ShellQuote("not run: "+moduleDir+" is missing, so the zfs module is not loaded")
	return `fact() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ')"; }
fact hostname "$(hostname)"
fact sshd "$(systemctl is-enabled sshd.service 2>&1)/$(systemctl is-active sshd.service 2>&1)"
fact sysext_files "$(cd /var/lib/extensions 2>/dev/null && ls -1 zfs_*.raw 2>/dev/null | paste -sd, -)"
fact sysext_merged "$(systemd-sysext status --json=short 2>/dev/null | grep -o '"zfs_[^"]*"' | tr -d '"' | paste -sd, -)"
fact zfs_version "$(if [ -d ` + mod + ` ]; then zfs version -j 2>&1; else echo ` + notLoaded + `; fi)"
fact zfs_load_module "$(systemctl show -P ActiveState zfs-load-module.service 2>&1)/$(systemctl show -P Result zfs-load-module.service 2>&1)"
fact smartctl "$(command -v smartctl >/dev/null && smartctl --version 2>&1 | head -1 || echo absent)"
fact var_lib_booty_bin "$(mkdir -p ` + dir + ` 2>/dev/null && touch ` + probe + ` 2>/dev/null && rm -f ` + probe + ` && echo writable || echo read-only)"
exit 0
`
}

// infoFacts are the facts ProvisionNode reports but never requires.
// Bluefin Server has no smartctl, and none is needed: the ZFS agent image
// ships its own (Z13). zfs_load_module says whether the image's
// zfs-load-module.service ran and how it ended; a ZFS that does not answer
// fails the zfs_version check.
var infoFacts = []string{"smartctl", "zfs_load_module"}

// setupScript trusts the lab CA, turns zram swap off for good (an empty
// /etc/systemd/zram-generator.conf overrides the distribution's) and stops
// systemd-sysupdate from moving the node to a new image mid-run.
const setupScript = `set -euo pipefail
update-ca-trust
mkdir -p /etc/systemd
: > /etc/systemd/zram-generator.conf
systemctl daemon-reload
swapoff -a
if [ -n "$(swapon --noheadings)" ]; then
  echo "swap is still on: $(swapon --noheadings | tr '\n' ' ')" >&2
  exit 1
fi
for unit in systemd-sysupdate.timer systemd-sysupdate-reboot.timer; do
  if systemctl cat "$unit" >/dev/null 2>&1; then
    systemctl disable --now "$unit"
  fi
done
`

// nodePorts are the ports k0s, Cilium, MetalLB, Booty and the platform's
// LoadBalancer and NodePort services need on a node.
var nodePorts = []string{
	"6443/tcp",             // Kubernetes API
	"8132/tcp",             // konnectivity
	"9443/tcp",             // k0s join API
	"10250/tcp",            // kubelet
	"8080/tcp",             // Booty (bootyctl up --http-port default)
	"8472/udp",             // Cilium VXLAN
	"4240/tcp",             // Cilium health
	"7946/tcp", "7946/udp", // MetalLB memberlist
	"80/tcp", "443/tcp", // Envoy gateway
	"53/tcp", "53/udp", // AdGuard DNS
	"30000-32767/tcp", // NodePorts: Gitea 30300, Spegel 30020/30021
}

// firewallScript opens nodePorts permanently and trusts the pod and service
// CIDRs `bootyctl up` gives k0s, but only when firewalld runs on the node.
func firewallScript() string {
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	b.WriteString("if ! systemctl is-active --quiet firewalld; then\n  echo \"firewalld is not active; no ports to open\"\n  exit 0\nfi\n")
	fmt.Fprintf(&b, "for p in %s; do\n  firewall-cmd --permanent --add-port=\"$p\" >/dev/null\ndone\n", strings.Join(nodePorts, " "))
	fmt.Fprintf(&b, "for s in %s %s; do\n  firewall-cmd --permanent --zone=trusted --add-source=\"$s\" >/dev/null\ndone\n", config.DefaultPodCIDR, config.DefaultServiceCIDR)
	b.WriteString("firewall-cmd --reload >/dev/null\n")
	b.WriteString("echo \"firewalld: opened the node ports\"\n")
	return b.String()
}

// containerdFiles are the files that make k0s's containerd pull the #104
// image from the lab registry and docker.io images through the lab cache
// (spec §4.4). They are hosts.toml files only. k0s's containerd reads
// /etc/containerd/certs.d through the drop-in `bootyctl up` and `join`
// write, as on a user's host, so phase1/dockerio-cache and
// phase1/spegel-mirror test that drop-in (B24).
func containerdFiles() map[string]string {
	ca := fmt.Sprintf("  ca = %q\n", NodeCAPath)
	return map[string]string{
		"/etc/containerd/certs.d/docker.io/hosts.toml": "server = \"https://registry-1.docker.io\"\n\n" +
			fmt.Sprintf("[host.\"https://%s\"]\n  capabilities = [\"pull\", \"resolve\"]\n", labenv.CacheAddr) + ca,
		"/etc/containerd/certs.d/" + labenv.RegistryAddr + "/hosts.toml": fmt.Sprintf("server = \"https://%s\"\n\n", labenv.RegistryAddr) +
			fmt.Sprintf("[host.\"https://%s\"]\n  capabilities = [\"pull\", \"resolve\", \"push\"]\n", labenv.RegistryAddr) + ca,
	}
}

// CoredumpDropIn caps systemd-coredump on every lab VM: ProvisionNode
// writes it on the nodes, and the workstation image ships the same file
// (hack/lab/ws/files). By default systemd-coredump processes and keeps up
// to 32 GiB of a core, and in one run a crash of FRR's zebra in the MetalLB
// speaker, with 512 GiB of address space, wrote about 33 GiB to node1's
// disk. ProcessSizeMax alone only skips the stack trace of a larger core,
// which systemd-coredump still stores up to ExternalSizeMax, so the cap
// sets both. It is lab-only: Booty renders no such cap for its nodes.
const CoredumpDropIn = "/etc/systemd/coredump.conf.d/50-lab-cap.conf"

// coredumpCap is CoredumpDropIn's contents.
const coredumpCap = "# booty-lab: process and keep at most 2 GiB of a core (docs/lab.md).\n[Coredump]\nProcessSizeMax=2G\nExternalSizeMax=2G\n"

// nodeFiles are the files ProvisionNode writes on a node, by path:
// containerdFiles and CoredumpDropIn.
func nodeFiles() map[string]string {
	files := containerdFiles()
	files[CoredumpDropIn] = coredumpCap
	return files
}

// StaleContainerdDropIn is the k0s containerd drop-in that ProvisionNode
// wrote before B5's fix. It set config_path to /etc/containerd/certs.d,
// as Booty's own drop-in now does (B24). A phase 0 checkpoint taken before
// B5's fix still has it, so phase 1 removes it from each node before k0s
// first starts there, and the run tests Booty's drop-in alone.
const StaleContainerdDropIn = "/etc/k0s/containerd.d/booty-lab-registry.toml"

// writeScript writes stdin to path with mode 0644, creating the parent
// directory, and replaces path in one rename.
func writeScript(path string) string {
	q, tmp := labenv.ShellQuote(path), labenv.ShellQuote(path+".lab-new")
	return fmt.Sprintf("set -e; mkdir -p %s; cat > %s; chmod 0644 %s; mv -f %s %s", labenv.ShellQuote(filepath.Dir(path)), tmp, tmp, tmp, q)
}

// parseFacts reads factsScript's key=value lines.
func parseFacts(out string) map[string]string {
	f := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			f[k] = strings.TrimSpace(v)
		}
	}
	return f
}

// zfsVersionRe finds the userland release in `zfs version -j` output.
var zfsVersionRe = regexp.MustCompile(`zfs-(\d+)\.(\d+)`)

// checkZFSVersion fails unless out, the output of `zfs version -j`, is JSON
// naming ZFS 2.3 or newer: the agent parses `-j` output (checklist §0).
func checkZFSVersion(out string) error {
	if !json.Valid([]byte(out)) {
		return fmt.Errorf("`zfs version -j` did not print JSON: %.200q", out)
	}
	m := zfsVersionRe.FindStringSubmatch(out)
	if m == nil {
		return fmt.Errorf("`zfs version -j` names no zfs-X.Y version: %.200q", out)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 2 || major == 2 && minor < 3 {
		return fmt.Errorf("zfs %s.%s is older than 2.3", m[1], m[2])
	}
	return nil
}

// splitList splits a comma-separated fact, dropping empty entries.
func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// nodeProblems lists every post-install check the facts fail. infoFacts
// are never checked.
func nodeProblems(m labenv.Machine, f map[string]string) []string {
	var p []string
	if got := f["hostname"]; got != m.Name {
		p = append(p, fmt.Sprintf("hostname is %q, want %q", got, m.Name))
	}
	if got := f["sshd"]; got != "enabled/active" {
		p = append(p, fmt.Sprintf("sshd.service is %q, want enabled/active", got))
	}
	files := splitList(f["sysext_files"])
	if len(files) == 0 {
		p = append(p, "no zfs_*.raw in /var/lib/extensions (see journalctl -u booty-sysext-zfs.service)")
	}
	merged := splitList(f["sysext_merged"])
	for _, file := range files {
		if !slices.Contains(merged, strings.TrimSuffix(file, ".raw")) {
			p = append(p, fmt.Sprintf("%s is not merged (systemd-sysext status lists %q)", file, f["sysext_merged"]))
		}
	}
	if err := checkZFSVersion(f["zfs_version"]); err != nil {
		p = append(p, err.Error())
	}
	if got := f["var_lib_booty_bin"]; got != "writable" {
		p = append(p, fmt.Sprintf("%s is not writable (probe: %q), so the lab cannot install booty and bootyctl there and `bootyctl up` cannot install k0s", platform.VarLib.BinDir, got))
	}
	return p
}

// ForgetHost removes ip from the lab's known_hosts. The live system and the
// installed disk of one VM have different host keys.
func ForgetHost(ctx context.Context, env labenv.Env, ip string) error {
	if _, err := os.Stat(env.State.KnownHosts()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, err := labenv.Output(env.Command(ctx, "ssh-keygen", "-R", ip, "-f", env.State.KnownHosts()))
	return err
}

// writeRemote writes content to path on r through stdin.
func writeRemote(ctx context.Context, r labenv.Remote, path, content string) error {
	cmd := r.Command(ctx, writeScript(path))
	cmd.Stdin = strings.NewReader(content)
	if _, err := labenv.Output(cmd); err != nil {
		return fmt.Errorf("%s: write %s: %w", r.Machine.Name, path, err)
	}
	return nil
}

// ProvisionNode prepares an installed node for the suite (spec §4.5,
// §5.2 phase 0). It forgets the live system's host key, waits for root SSH,
// for booty-sysext-zfs.service and for ZFS, which it never loads itself
// (see zfsModuleDir), and fails with every problem it finds when the
// hostname, sshd, the merged ZFS sysext, `zfs version -j` >= 2.3 or a
// writable platform.VarLib.BinDir is missing; the failure also shows
// infoFacts as INFO lines. Then it installs the lab CA, the
// containerd registry and docker.io mirror config and the systemd-coredump
// cap (CoredumpDropIn), turns zram swap and systemd-sysupdate off, opens
// the node ports when firewalld runs, creates
// platform.VarLib.BinDir and copies b's booty and bootyctl into it. Every
// change survives a reboot, and running it again is harmless.
func ProvisionNode(ctx context.Context, env labenv.Env, m labenv.Machine, b Build, ca CA) error {
	if err := ForgetHost(ctx, env, m.IP); err != nil {
		return err
	}
	r := env.Remote(m)
	if err := r.WaitSSH(ctx, provisionSSHTimeout); err != nil {
		return fmt.Errorf("SSH as root to %s: %w", m.Name, err)
	}
	if _, err := r.Run(ctx, settleScript(zfsModuleDir)); err != nil {
		return err
	}
	out, err := r.Run(ctx, factsScript(platform.VarLib.BinDir, zfsModuleDir))
	if err != nil {
		return err
	}
	f := parseFacts(out)
	if p := nodeProblems(m, f); len(p) > 0 {
		for _, k := range infoFacts {
			p = append(p, fmt.Sprintf("INFO %s: %s", k, f[k]))
		}
		return fmt.Errorf("%s fails the post-install checks:\n  %s", m.Name, strings.Join(p, "\n  "))
	}
	if err := r.CopyTo(ctx, ca.CertPath, NodeCAPath, 0o644); err != nil {
		return err
	}
	files := nodeFiles()
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if err := writeRemote(ctx, r, path, files[path]); err != nil {
			return err
		}
	}
	if _, err := r.Run(ctx, setupScript); err != nil {
		return err
	}
	if _, err := r.Run(ctx, firewallScript()); err != nil {
		return err
	}
	// scp creates no directories, and the bin directory does not exist
	// before `bootyctl up` (unless the facts probe just made it).
	if _, err := r.Run(ctx, "install -d -m 0755 "+labenv.ShellQuote(platform.VarLib.BinDir)); err != nil {
		return err
	}
	bins := nodeBinaries(b)
	for _, path := range slices.Sorted(maps.Keys(bins)) {
		staged := path + ".lab-new"
		if err := r.CopyTo(ctx, bins[path], staged, 0o755); err != nil {
			return err
		}
		if _, err := r.Run(ctx, "mv -f "+labenv.ShellQuote(staged, path)); err != nil {
			return err
		}
	}
	return nil
}
