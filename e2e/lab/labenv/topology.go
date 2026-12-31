// Package labenv holds the homelab lab's fixed topology, its state directory,
// the pinned versions, and the scrubbed exec, SSH, polling and HTTP helpers
// every other lab package goes through.
package labenv

// Names, addresses and ports of the lab (spec §4.2-§4.4).
const (
	Prefix           = "booty-lab" // every libvirt/podman/nft/systemd object name starts with this
	NetworkName      = "booty-lab"
	Bridge           = "virbr-blab"
	HostIP           = "10.77.0.1"
	SubnetCIDR       = "10.77.0.0/24"
	LabDomain        = "lab.booty.test"
	GatewayIP        = "10.77.0.200" // Envoy VIP; dnsmasq wildcard *.lab.booty.test -> here
	AdGuardIP        = "10.77.0.201"
	MetalLBPool      = "10.77.0.200-10.77.0.220"
	LabBootyHTTPPort = 18080
	LabBootyTFTPPort = 16969
	RegistryAddr     = "10.77.0.1:5000" // TLS, lab CA
	CacheAddr        = "10.77.0.1:5001" // docker.io pull-through cache, TLS, lab CA
	MinioAddr        = "10.77.0.1:19000"
	Node1Booty       = "http://10.77.0.11:8080" // Booty installed by `bootyctl up` on node1
	RemoteBootyctl   = "/var/lib/booty/bin/bootyctl"
	RemoteTokenCache = "/root/.config/booty-lab/tokens.json"

	// LabBootyUnit is the transient system unit that runs the lab Booty.
	LabBootyUnit = "booty-lab-booty.service"
)

// OVMF firmware from the edk2-ovmf package, as named by its firmware
// descriptors 51-edk2-ovmf-2m-raw-x64-nosb.json (nodes, Secure Boot off) and
// 31-edk2-ovmf-2m-raw-x64-sb-enrolled.json (workstations, Secure Boot on with
// the Microsoft keys enrolled; needs SMM).
const (
	OVMFCode        = "/usr/share/edk2/ovmf/OVMF_CODE.fd"
	OVMFVars        = "/usr/share/edk2/ovmf/OVMF_VARS.fd"
	OVMFCodeSecBoot = "/usr/share/edk2/ovmf/OVMF_CODE.secboot.fd"
	OVMFVarsSecBoot = "/usr/share/edk2/ovmf/OVMF_VARS.secboot.fd"
)

// Kind says what a lab machine stands in for.
type Kind string

// Machine kinds.
const (
	KindNode        Kind = "node"
	KindWorkstation Kind = "workstation"
)

// Spare is an extra SATA disk whose serial shows up as
// /dev/disk/by-id/ata-QEMU_HARDDISK_<Serial>.
type Spare struct {
	Serial string
	GiB    int
}

// Machine is one lab VM with a fixed MAC and DHCP lease.
type Machine struct {
	Name       string
	MAC        string
	IP         string
	Kind       Kind
	VCPU       int
	MemoryMiB  int
	RootGiB    int
	SecureBoot bool
	TPM        bool
	Spares     []Spare
}

// The lab machines (spec §4.5 and §4.6).
var (
	Node1 = Machine{
		Name: "node1", MAC: "52:54:00:77:00:11", IP: "10.77.0.11", Kind: KindNode,
		VCPU: 8, MemoryMiB: 12 * 1024, RootGiB: 80,
		Spares: []Spare{{"LABN1D1", 10}, {"LABN1D2", 10}, {"LABN1D3", 10}},
	}
	Node2 = Machine{
		Name: "node2", MAC: "52:54:00:77:00:12", IP: "10.77.0.12", Kind: KindNode,
		VCPU: 4, MemoryMiB: 6 * 1024, RootGiB: 50,
		Spares: []Spare{{"LABN2D1", 10}},
	}
	WS1 = Machine{
		Name: "ws1", MAC: "52:54:00:77:00:21", IP: "10.77.0.21", Kind: KindWorkstation,
		VCPU: 4, MemoryMiB: 5 * 1024, RootGiB: 64, SecureBoot: true, TPM: true,
	}
	WS2 = Machine{
		Name: "ws2", MAC: "52:54:00:77:00:22", IP: "10.77.0.22", Kind: KindWorkstation,
		VCPU: 2, MemoryMiB: 3584, RootGiB: 64, SecureBoot: true, TPM: true,
	}
)

// Machines returns node1, node2, ws1 and ws2 in that order.
func Machines() []Machine {
	return []Machine{Node1, Node2, WS1, WS2}
}

// MachineByName finds a lab machine by its short name, e.g. "node1".
func MachineByName(name string) (Machine, bool) {
	for _, m := range Machines() {
		if m.Name == name {
			return m, true
		}
	}
	return Machine{}, false
}

// Domain is the libvirt domain name of the machine, e.g. "booty-lab-node1".
func (m Machine) Domain() string {
	return Prefix + "-" + m.Name
}
