// Package infra brings up the lab's host side: the libvirt network, the
// nftables table and firewalld runtime rules, the lab CA, the podman
// services, the build artifacts, the Bluefin cache and the lab Booty unit.
package infra

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Lab DHCP: a dynamic range for anything unregistered, and fixed 24h leases
// for the lab machines (spec §4.2) and the smoke VM.
const (
	dhcpRangeStart = "10.77.0.100"
	dhcpRangeEnd   = "10.77.0.199"
	leaseHours     = 24
)

// ScratchMachine is the throwaway VM `lab smoke` boots. It is not one of
// labenv.Machines(), so the suite never touches it.
var ScratchMachine = labenv.Machine{
	Name: "scratch", MAC: "52:54:00:77:00:99", IP: "10.77.0.99", Kind: labenv.KindNode,
	VCPU: 4, MemoryMiB: 6 * 1024, RootGiB: 40,
}

// dhcpHosts are the machines with a fixed lease, in address order.
func dhcpHosts() []labenv.Machine {
	return append(labenv.Machines(), ScratchMachine)
}

// NetworkXML renders the libvirt definition of the booty-lab network: NAT
// on virbr-blab, 10.77.0.1/24, no autostart, no PXE or boot-file options
// (the lab Booty is the only source of boot files), and a dnsmasq wildcard
// that resolves every *.lab.booty.test name to the Envoy VIP.
func NetworkXML() string {
	var b strings.Builder
	b.WriteString("<network xmlns:dnsmasq='http://libvirt.org/schemas/network/dnsmasq/1.0'>\n")
	fmt.Fprintf(&b, "  <name>%s</name>\n", labenv.NetworkName)
	b.WriteString("  <forward mode='nat'/>\n")
	fmt.Fprintf(&b, "  <bridge name='%s' stp='on' delay='0'/>\n", labenv.Bridge)
	fmt.Fprintf(&b, "  <ip address='%s' netmask='255.255.255.0'>\n", labenv.HostIP)
	b.WriteString("    <dhcp>\n")
	fmt.Fprintf(&b, "      <range start='%s' end='%s'/>\n", dhcpRangeStart, dhcpRangeEnd)
	for _, m := range dhcpHosts() {
		fmt.Fprintf(&b, "      <host mac='%s' name='%s' ip='%s'>\n", m.MAC, m.Name, m.IP)
		fmt.Fprintf(&b, "        <lease expiry='%d' unit='hours'/>\n", leaseHours)
		b.WriteString("      </host>\n")
	}
	b.WriteString("    </dhcp>\n")
	b.WriteString("  </ip>\n")
	b.WriteString("  <dnsmasq:options>\n")
	fmt.Fprintf(&b, "    <dnsmasq:option value='address=/%s/%s'/>\n", labenv.LabDomain, labenv.GatewayIP)
	b.WriteString("  </dnsmasq:options>\n")
	b.WriteString("</network>\n")
	return b.String()
}

// netDoc is the part of `virsh net-dumpxml` EnsureNetwork checks.
type netDoc struct {
	Bridge struct {
		Name string `xml:"name,attr"`
	} `xml:"bridge"`
	IPs []struct {
		Address string `xml:"address,attr"`
	} `xml:"ip"`
}

// checkNetworkDoc fails unless doc puts the network on virbr-blab with
// 10.77.0.1, so a stale or foreign definition named booty-lab is never
// reused.
func checkNetworkDoc(doc []byte) error {
	var n netDoc
	if err := xml.Unmarshal(doc, &n); err != nil {
		return fmt.Errorf("parse network XML: %w", err)
	}
	if n.Bridge.Name != labenv.Bridge {
		return fmt.Errorf("network %s uses bridge %q, want %s; run `hack/lab/lab down`", labenv.NetworkName, n.Bridge.Name, labenv.Bridge)
	}
	for _, ip := range n.IPs {
		if ip.Address == labenv.HostIP {
			return nil
		}
	}
	return fmt.Errorf("network %s has no address %s; run `hack/lab/lab down`", labenv.NetworkName, labenv.HostIP)
}

// networkState reports whether the lab network is defined and active.
func networkState(ctx context.Context, env labenv.Env) (defined, active bool, err error) {
	out, err := virsh(ctx, env, "net-list", "--all", "--name")
	if err != nil {
		return false, false, err
	}
	if !containsLine(out, labenv.NetworkName) {
		return false, false, nil
	}
	out, err = virsh(ctx, env, "net-list", "--name")
	if err != nil {
		return true, false, err
	}
	return true, containsLine(out, labenv.NetworkName), nil
}

// EnsureNetwork defines the booty-lab network if it is missing, checks that
// an existing one is ours, and starts it. It never sets autostart.
func EnsureNetwork(ctx context.Context, env labenv.Env) error {
	defined, active, err := networkState(ctx, env)
	if err != nil {
		return err
	}
	if !defined {
		f, err := writeTemp(env.State, "booty-lab-net-*.xml", NetworkXML())
		if err != nil {
			return err
		}
		defer removeQuietly(f)
		if _, err := virsh(ctx, env, "net-define", f); err != nil {
			return err
		}
	}
	doc, err := virsh(ctx, env, "net-dumpxml", "--inactive", labenv.NetworkName)
	if err != nil {
		return err
	}
	if err := checkNetworkDoc([]byte(doc)); err != nil {
		return err
	}
	if !active {
		if _, err := virsh(ctx, env, "net-start", labenv.NetworkName); err != nil {
			return err
		}
	}
	return nil
}

// DestroyNetwork stops and undefines the booty-lab network. A missing
// network is not an error.
func DestroyNetwork(ctx context.Context, env labenv.Env) error {
	defined, active, err := networkState(ctx, env)
	if err != nil || !defined {
		return err
	}
	var errs []error
	if active {
		if _, err := virsh(ctx, env, "net-destroy", labenv.NetworkName); err != nil {
			errs = append(errs, err)
		}
	}
	if _, err := virsh(ctx, env, "net-undefine", labenv.NetworkName); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
