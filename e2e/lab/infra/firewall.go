package infra

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// NFTTable is the lab's own nftables table. `down` deletes it.
const NFTTable = "inet " + labenv.Prefix

// firewalldZone is the zone libvirt puts its bridges in when firewalld runs.
const firewalldZone = "libvirt"

// MinioPort is the host port MinIO publishes on 10.77.0.1 (labenv.MinioAddr).
const MinioPort = 19000

// proxyDHCPPort is ProxyDHCP's second port. VMs send to it by broadcast as
// well as unicast, so the table accepts it with DHCP whatever the address.
const proxyDHCPPort = 4011

// labPort is a host port lab VMs may reach on 10.77.0.1, besides DHCP, DNS
// and ICMP, which libvirt's firewalld zone already allows.
type labPort struct {
	Port  int
	Proto string
	What  string
}

// labPorts are opened from virbr-blab only.
var labPorts = []labPort{
	{proxyDHCPPort, "udp", "lab Booty ProxyDHCP"},
	{labenv.LabBootyTFTPPort, "udp", "lab Booty TFTP"},
	{labenv.LabBootyHTTPPort, "tcp", "lab Booty HTTP"},
	{5000, "tcp", "registry"},
	{5001, "tcp", "docker.io cache"},
	{MinioPort, "tcp", "MinIO"},
}

// blockedFromLab are the destinations lab VMs must never reach through the
// host: every RFC1918 range (home LANs, docker and the default libvirt
// network included), CGNAT (tailnets) and link-local.
// The lab's own subnet is exempt.
var blockedFromLab = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}

// hostPorts is the nft set of DNS plus the lab ports of proto on
// 10.77.0.1, without ProxyDHCP's port.
func hostPorts(proto string) string {
	ports := []string{"53"}
	for _, p := range labPorts {
		if p.Proto == proto && p.Port != proxyDHCPPort {
			ports = append(ports, fmt.Sprint(p.Port))
		}
	}
	return "{ " + strings.Join(ports, ", ") + " }"
}

// NFTRuleset renders the lab table. Its chains run before firewalld's
// (priority filter - 10), so its drops are final; its accepts are not,
// which is why ApplyFirewall also adds firewalld runtime rules.
//
//   - input from virbr-blab: established traffic, ICMP, DHCP and ProxyDHCP,
//     and the lab ports on 10.77.0.1; everything else is dropped, so VMs
//     cannot reach the workstation's other services or addresses.
//   - input from anywhere else (lo excepted): nothing to 10.77.0.1, and
//     nothing to the lab Booty's HTTP and TFTP ports, which listen on all
//     addresses.
//   - forward from virbr-blab: no RFC1918, CGNAT or link-local
//     destinations outside the lab subnet, and no IPv6 (the lab network is
//     IPv4-only, so this also covers ULA and link-local v6).
//   - forward into virbr-blab: no new connections from other interfaces.
func NFTRuleset() string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %s {\n", NFTTable)
	b.WriteString("\tchain input {\n")
	b.WriteString("\t\ttype filter hook input priority filter - 10; policy accept;\n")
	fmt.Fprintf(&b, "\t\tiifname %q jump from-lab\n", labenv.Bridge)
	fmt.Fprintf(&b, "\t\tiifname != { %q, \"lo\" } ip daddr %s drop\n", labenv.Bridge, labenv.HostIP)
	fmt.Fprintf(&b, "\t\tiifname != { %q, \"lo\" } tcp dport %d drop\n", labenv.Bridge, labenv.LabBootyHTTPPort)
	fmt.Fprintf(&b, "\t\tiifname != { %q, \"lo\" } udp dport %d drop\n", labenv.Bridge, labenv.LabBootyTFTPPort)
	b.WriteString("\t}\n")
	b.WriteString("\tchain from-lab {\n")
	b.WriteString("\t\tct state established,related accept\n")
	b.WriteString("\t\tmeta l4proto { icmp, ipv6-icmp } accept\n")
	fmt.Fprintf(&b, "\t\tudp dport { 67, %d } accept\n", proxyDHCPPort)
	fmt.Fprintf(&b, "\t\tip daddr %s udp dport %s accept\n", labenv.HostIP, hostPorts("udp"))
	fmt.Fprintf(&b, "\t\tip daddr %s tcp dport %s accept\n", labenv.HostIP, hostPorts("tcp"))
	b.WriteString("\t\tdrop\n")
	b.WriteString("\t}\n")
	b.WriteString("\tchain forward {\n")
	b.WriteString("\t\ttype filter hook forward priority filter - 10; policy accept;\n")
	fmt.Fprintf(&b, "\t\tiifname %q ip daddr != %s ip daddr { %s } drop\n", labenv.Bridge, labenv.SubnetCIDR, strings.Join(blockedFromLab, ", "))
	fmt.Fprintf(&b, "\t\tiifname %q meta nfproto ipv6 drop\n", labenv.Bridge)
	fmt.Fprintf(&b, "\t\toifname %q iifname != %q ct state new drop\n", labenv.Bridge, labenv.Bridge)
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String()
}

// RichRules are the firewalld runtime rules that let lab VMs reach the lab
// ports on 10.77.0.1 through the libvirt zone. They are never made
// permanent, so a firewalld reload or a reboot drops them.
func RichRules() []string {
	rules := make([]string, len(labPorts))
	for i, p := range labPorts {
		rules[i] = fmt.Sprintf(`rule family="ipv4" destination address="%s" port port="%d" protocol="%s" accept`, labenv.HostIP, p.Port, p.Proto)
	}
	return rules
}

// firewalldRunning reports whether firewalld answers. A stopped firewalld
// leaves the lab table as the only filter, which is still closed.
func firewalldRunning(ctx context.Context, env labenv.Env) bool {
	out, err := sudo(ctx, env, "firewall-cmd", "--state")
	return err == nil && strings.TrimSpace(out) == "running"
}

// ApplyFirewall (re)loads the lab nft table atomically and adds the
// firewalld runtime rules. The network must be up: it fails closed unless
// firewalld put virbr-blab in the libvirt zone.
func ApplyFirewall(ctx context.Context, env labenv.Env) error {
	f, err := writeTemp(env.State, "booty-lab-nft-*.nft", "table "+NFTTable+"\ndelete table "+NFTTable+"\n"+NFTRuleset())
	if err != nil {
		return err
	}
	defer removeQuietly(f)
	if _, err := sudo(ctx, env, "nft", "-f", f); err != nil {
		return fmt.Errorf("load nft table %s: %w", NFTTable, err)
	}
	if err := CheckNFT(ctx, env); err != nil {
		return err
	}
	if !firewalldRunning(ctx, env) {
		return nil
	}
	zone, err := sudo(ctx, env, "firewall-cmd", "--get-zone-of-interface="+labenv.Bridge)
	if strings.TrimSpace(zone) != firewalldZone {
		return fmt.Errorf("firewalld zone of %s is %q (%v), want %s", labenv.Bridge, strings.TrimSpace(zone), err, firewalldZone)
	}
	for _, r := range RichRules() {
		if _, err := sudo(ctx, env, "firewall-cmd", "--zone="+firewalldZone, "--query-rich-rule="+r); err == nil {
			continue
		}
		if _, err := sudo(ctx, env, "firewall-cmd", "--zone="+firewalldZone, "--add-rich-rule="+r); err != nil {
			return err
		}
	}
	return nil
}

// CheckNFT fails unless the kernel holds the lab table with its drop
// rules. StartLabBooty calls it before and after every start.
func CheckNFT(ctx context.Context, env labenv.Env) error {
	out, err := sudo(ctx, env, "nft", "list", "table", "inet", labenv.Prefix)
	if err != nil {
		return fmt.Errorf("nft table %s is not loaded: %w", NFTTable, err)
	}
	return checkNFTListing(out)
}

// checkNFTListing checks `nft list table` output for the rules that keep
// the lab Booty and the lab services off every other interface.
func checkNFTListing(out string) error {
	want := []string{
		fmt.Sprintf("iifname %q jump from-lab", labenv.Bridge),
		fmt.Sprintf("ip daddr %s drop", labenv.HostIP),
		fmt.Sprintf("tcp dport %d drop", labenv.LabBootyHTTPPort),
		fmt.Sprintf("udp dport %d drop", labenv.LabBootyTFTPPort),
		"type filter hook forward priority filter - 10; policy accept;",
	}
	var missing []string
	for _, w := range want {
		if !strings.Contains(out, w) {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("nft table %s lacks %q", NFTTable, missing)
	}
	return nil
}

// RemoveFirewall deletes the lab table and the firewalld runtime rules.
// Missing pieces are not an error.
func RemoveFirewall(ctx context.Context, env labenv.Env) error {
	var errs []error
	if _, err := sudo(ctx, env, "nft", "list", "table", "inet", labenv.Prefix); err == nil {
		if _, err := sudo(ctx, env, "nft", "delete", "table", "inet", labenv.Prefix); err != nil {
			errs = append(errs, err)
		}
	}
	if firewalldRunning(ctx, env) {
		for _, r := range RichRules() {
			if _, err := sudo(ctx, env, "firewall-cmd", "--zone="+firewalldZone, "--query-rich-rule="+r); err != nil {
				continue
			}
			if _, err := sudo(ctx, env, "firewall-cmd", "--zone="+firewalldZone, "--remove-rich-rule="+r); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// FirewallLeftovers lists lab firewall objects that still exist: the nft
// table and any firewalld runtime rule. `down` uses it to prove cleanup.
func FirewallLeftovers(ctx context.Context, env labenv.Env) ([]string, error) {
	var left []string
	tables, err := sudo(ctx, env, "nft", "list", "tables")
	if err != nil {
		return nil, err
	}
	if strings.Contains(tables, labenv.Prefix) {
		left = append(left, "nft table "+NFTTable)
	}
	if firewalldRunning(ctx, env) {
		rules, err := sudo(ctx, env, "firewall-cmd", "--zone="+firewalldZone, "--list-rich-rules")
		if err != nil {
			return left, err
		}
		for _, r := range RichRules() {
			if containsLine(rules, r) {
				left = append(left, "firewalld rule "+r)
			}
		}
	}
	return left, nil
}
