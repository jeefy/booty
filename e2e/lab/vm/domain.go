// Package vm defines, starts, stops and checkpoints the lab's libvirt
// domains. It only ever touches domains named labenv.Prefix + "-<name>",
// whose disks, NVRAM and saved XML live under State.VMDir(<name>).
package vm

import (
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// File names inside State.VMDir(name).
const (
	rootDiskFile = "root.qcow2"
	nvramFile    = "OVMF_VARS.fd"
)

// sataDevs are the target names of the spare disks. q35 has one AHCI
// controller with six ports.
var sataDevs = []string{"sda", "sdb", "sdc", "sdd", "sde", "sdf"}

// SpareBytesPerSec caps each spare disk's reads and writes together
// (libvirt <iotune> total_bytes_sec, spec §4.5), so a ZFS scrub over a
// few GiB lasts long enough to restart the agent in the middle of it.
const SpareBytesPerSec = 20 << 20

// RootDisk is the machine's virtio root disk (/dev/vda in the guest).
func RootDisk(st labenv.State, m labenv.Machine) string {
	return filepath.Join(st.VMDir(m.Name), rootDiskFile)
}

// SpareDisk is the SATA disk for spare s, which the guest sees as
// /dev/disk/by-id/ata-QEMU_HARDDISK_<Serial>.
func SpareDisk(st labenv.State, m labenv.Machine, s labenv.Spare) string {
	return filepath.Join(st.VMDir(m.Name), s.Serial+".qcow2")
}

// NVRAM is the machine's UEFI variable store. Define copies it from the
// OVMF template so the user owns it.
func NVRAM(st labenv.State, m labenv.Machine) string {
	return filepath.Join(st.VMDir(m.Name), nvramFile)
}

// UUID is the machine's fixed domain UUID, derived from its domain name.
// Redefining the domain (SetBootDisk, Restore) therefore keeps the UUID,
// and with it libvirt's swtpm state directory.
func UUID(m labenv.Machine) string {
	sum := sha256.Sum256([]byte(m.Domain()))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x80 // RFC 9562 version 8 (custom)
	b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// firmware returns the OVMF code and the NVRAM template for m.
func firmware(m labenv.Machine) (code, vars string) {
	if m.SecureBoot {
		return labenv.OVMFCodeSecBoot, labenv.OVMFVarsSecBoot
	}
	return labenv.OVMFCode, labenv.OVMFVars
}

type spareView struct {
	Path, Dev, Serial string
	BytesPerSec       int
}

type domainView struct {
	Name, UUID          string
	MemoryMiB, VCPU     int
	SecureBoot, TPM     bool
	Code, Vars, NVRAM   string
	Root                string
	Spares              []spareView
	Network, MAC        string
	DiskOrder, NetOrder int
}

var domainTmpl = template.Must(template.New("domain").Funcs(template.FuncMap{"x": xmlText}).Parse(`<domain type='kvm'>
  <name>{{x .Name}}</name>
  <uuid>{{.UUID}}</uuid>
  <memory unit='MiB'>{{.MemoryMiB}}</memory>
  <vcpu>{{.VCPU}}</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <loader readonly='yes'{{if .SecureBoot}} secure='yes'{{end}} type='pflash'>{{x .Code}}</loader>
    <nvram template='{{x .Vars}}'>{{x .NVRAM}}</nvram>
  </os>
  <features>
    <acpi/>
    <apic/>{{if .SecureBoot}}
    <smm state='on'/>{{end}}
  </features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='{{x .Root}}'/>
      <target dev='vda' bus='virtio'/>
      <boot order='{{.DiskOrder}}'/>
    </disk>{{range .Spares}}
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='{{x .Path}}'/>
      <target dev='{{.Dev}}' bus='sata'/>
      <iotune>
        <total_bytes_sec>{{.BytesPerSec}}</total_bytes_sec>
      </iotune>
      <serial>{{x .Serial}}</serial>
    </disk>{{end}}
    <interface type='network'>
      <source network='{{x .Network}}'/>
      <mac address='{{x .MAC}}'/>
      <model type='virtio'/>
      <boot order='{{.NetOrder}}'/>
    </interface>{{if .TPM}}
    <tpm model='tpm-crb'>
      <backend type='emulator' version='2.0'/>
    </tpm>{{end}}
    <serial type='pty'/>
    <console type='pty'/>
    <rng model='virtio'>
      <backend model='random'>/dev/urandom</backend>
    </rng>
  </devices>
</domain>
`))

// xmlText escapes s for XML text and single-quoted attributes.
func xmlText(s string) (string, error) {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return "", err
	}
	return b.String(), nil
}

// DomainXML renders m's libvirt domain: q35 with OVMF (the Secure Boot
// build with SMM when m.SecureBoot), an emulated TPM 2.0 (tpm-crb) when
// m.TPM, a virtio root disk, one SATA disk per spare with its serial and
// SpareBytesPerSec as its I/O cap, a virtio NIC with m's MAC on the
// booty-lab network, and network-first boot.
func DomainXML(m labenv.Machine, st labenv.State) (string, error) {
	return domainXML(m, st, false)
}

// domainXML renders the domain with the root disk first when diskFirst.
func domainXML(m labenv.Machine, st labenv.State, diskFirst bool) (string, error) {
	switch {
	case m.Name == "" || m.MAC == "":
		return "", fmt.Errorf("machine %q: name and MAC are required", m.Name)
	case m.VCPU < 1 || m.MemoryMiB < 1 || m.RootGiB < 1:
		return "", fmt.Errorf("machine %s: vcpu, memory and root disk size must be positive", m.Name)
	case len(m.Spares) > len(sataDevs):
		return "", fmt.Errorf("machine %s: %d spare disks, at most %d fit on the SATA controller", m.Name, len(m.Spares), len(sataDevs))
	}
	code, vars := firmware(m)
	v := domainView{
		Name: m.Domain(), UUID: UUID(m),
		MemoryMiB: m.MemoryMiB, VCPU: m.VCPU,
		SecureBoot: m.SecureBoot, TPM: m.TPM,
		Code: code, Vars: vars, NVRAM: NVRAM(st, m),
		Root:    RootDisk(st, m),
		Network: labenv.NetworkName, MAC: m.MAC,
		DiskOrder: 2, NetOrder: 1,
	}
	if diskFirst {
		v.DiskOrder, v.NetOrder = 1, 2
	}
	for i, s := range m.Spares {
		v.Spares = append(v.Spares, spareView{Path: SpareDisk(st, m, s), Dev: sataDevs[i], Serial: s.Serial, BytesPerSec: SpareBytesPerSec})
	}
	var b strings.Builder
	if err := domainTmpl.Execute(&b, v); err != nil {
		return "", err
	}
	return b.String(), nil
}
