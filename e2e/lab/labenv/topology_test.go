package labenv

import (
	"net/netip"
	"strings"
	"testing"
)

func TestMachinesMatchSpec(t *testing.T) {
	want := []struct {
		name, mac, ip string
		kind          Kind
		vcpu, mem     int
		root          int
		secureBoot    bool
		spares        []Spare
	}{
		{"node1", "52:54:00:77:00:11", "10.77.0.11", KindNode, 8, 12288, 80, false,
			[]Spare{{"LABN1D1", 10}, {"LABN1D2", 10}, {"LABN1D3", 10}}},
		{"node2", "52:54:00:77:00:12", "10.77.0.12", KindNode, 4, 6144, 50, false,
			[]Spare{{"LABN2D1", 10}}},
		{"ws1", "52:54:00:77:00:21", "10.77.0.21", KindWorkstation, 4, 5120, 64, true, nil},
		{"ws2", "52:54:00:77:00:22", "10.77.0.22", KindWorkstation, 2, 3584, 64, true, nil},
	}
	ms := Machines()
	if len(ms) != len(want) {
		t.Fatalf("Machines() has %d entries, want %d", len(ms), len(want))
	}
	for i, w := range want {
		m := ms[i]
		if m.Name != w.name || m.MAC != w.mac || m.IP != w.ip || m.Kind != w.kind {
			t.Errorf("machine %d = %s %s %s %s, want %s %s %s %s", i, m.Name, m.MAC, m.IP, m.Kind, w.name, w.mac, w.ip, w.kind)
		}
		if m.VCPU != w.vcpu || m.MemoryMiB != w.mem || m.RootGiB != w.root {
			t.Errorf("%s: vcpu/mem/root = %d/%d/%d, want %d/%d/%d", m.Name, m.VCPU, m.MemoryMiB, m.RootGiB, w.vcpu, w.mem, w.root)
		}
		if m.SecureBoot != w.secureBoot || m.TPM != w.secureBoot {
			t.Errorf("%s: SecureBoot/TPM = %v/%v, want %v/%v", m.Name, m.SecureBoot, m.TPM, w.secureBoot, w.secureBoot)
		}
		if len(m.Spares) != len(w.spares) {
			t.Errorf("%s: %d spares, want %d", m.Name, len(m.Spares), len(w.spares))
			continue
		}
		for j := range w.spares {
			if m.Spares[j] != w.spares[j] {
				t.Errorf("%s: spare %d = %+v, want %+v", m.Name, j, m.Spares[j], w.spares[j])
			}
		}
	}
}

func TestMachinesFitTheLabSubnet(t *testing.T) {
	subnet := netip.MustParsePrefix(SubnetCIDR)
	pool := netip.MustParseAddr(GatewayIP)
	seenIP := map[string]bool{}
	seenMAC := map[string]bool{}
	for _, m := range Machines() {
		ip := netip.MustParseAddr(m.IP)
		if !subnet.Contains(ip) {
			t.Errorf("%s: %s is outside %s", m.Name, m.IP, SubnetCIDR)
		}
		if ip.Compare(pool) >= 0 {
			t.Errorf("%s: %s collides with the MetalLB pool %s", m.Name, m.IP, MetalLBPool)
		}
		if !strings.HasPrefix(m.MAC, "52:54:00:77:00:") {
			t.Errorf("%s: MAC %s is not in the lab range", m.Name, m.MAC)
		}
		if seenIP[m.IP] || seenMAC[m.MAC] {
			t.Errorf("%s: duplicate IP or MAC", m.Name)
		}
		seenIP[m.IP], seenMAC[m.MAC] = true, true
	}
}

func TestMachineByNameAndDomain(t *testing.T) {
	m, ok := MachineByName("node2")
	if !ok || m.IP != Node2.IP {
		t.Fatalf("MachineByName(node2) = %+v, %v", m, ok)
	}
	if _, ok := MachineByName("prod"); ok {
		t.Fatal("MachineByName(prod) found a machine")
	}
	if got := WS1.Domain(); got != "booty-lab-ws1" {
		t.Fatalf("WS1.Domain() = %q", got)
	}
}
