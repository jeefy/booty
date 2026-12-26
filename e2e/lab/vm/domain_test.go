package vm

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

const node1XML = `<domain type='kvm'>
  <name>booty-lab-node1</name>
  <uuid>c5041826-663e-8c9e-b61f-e506889d9085</uuid>
  <memory unit='MiB'>12288</memory>
  <vcpu>8</vcpu>
  <os>
    <type arch='x86_64' machine='q35'>hvm</type>
    <loader readonly='yes' type='pflash'>/usr/share/edk2/ovmf/OVMF_CODE.fd</loader>
    <nvram template='/usr/share/edk2/ovmf/OVMF_VARS.fd'>/lab/vms/node1/OVMF_VARS.fd</nvram>
  </os>
  <features>
    <acpi/>
    <apic/>
  </features>
  <cpu mode='host-passthrough'/>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='/lab/vms/node1/root.qcow2'/>
      <target dev='vda' bus='virtio'/>
      <boot order='2'/>
    </disk>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='/lab/vms/node1/LABN1D1.qcow2'/>
      <target dev='sda' bus='sata'/>
      <iotune>
        <total_bytes_sec>20971520</total_bytes_sec>
      </iotune>
      <serial>LABN1D1</serial>
    </disk>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='/lab/vms/node1/LABN1D2.qcow2'/>
      <target dev='sdb' bus='sata'/>
      <iotune>
        <total_bytes_sec>20971520</total_bytes_sec>
      </iotune>
      <serial>LABN1D2</serial>
    </disk>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='/lab/vms/node1/LABN1D3.qcow2'/>
      <target dev='sdc' bus='sata'/>
      <iotune>
        <total_bytes_sec>20971520</total_bytes_sec>
      </iotune>
      <serial>LABN1D3</serial>
    </disk>
    <interface type='network'>
      <source network='booty-lab'/>
      <mac address='52:54:00:77:00:11'/>
      <model type='virtio'/>
      <boot order='1'/>
    </interface>
    <serial type='pty'/>
    <console type='pty'/>
    <rng model='virtio'>
      <backend model='random'>/dev/urandom</backend>
    </rng>
  </devices>
</domain>
`

func TestDomainXMLNode1(t *testing.T) {
	got, err := DomainXML(labenv.Node1, labenv.State{Root: "/lab"})
	if err != nil {
		t.Fatal(err)
	}
	if got != node1XML {
		t.Errorf("DomainXML(node1) =\n%s\nwant\n%s", got, node1XML)
	}
}

func TestDomainXMLWorkstation(t *testing.T) {
	got, err := DomainXML(labenv.WS1, labenv.State{Root: "/lab"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<loader readonly='yes' secure='yes' type='pflash'>/usr/share/edk2/ovmf/OVMF_CODE.secboot.fd</loader>",
		"<nvram template='/usr/share/edk2/ovmf/OVMF_VARS.secboot.fd'>/lab/vms/ws1/OVMF_VARS.fd</nvram>",
		"<smm state='on'/>",
		"<tpm model='tpm-crb'>\n      <backend type='emulator' version='2.0'/>\n    </tpm>",
		"<mac address='52:54:00:77:00:21'/>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ws1 domain lacks %q", want)
		}
	}
	if strings.Contains(got, "bus='sata'") {
		t.Error("ws1 has no spare disks")
	}
	node, _ := DomainXML(labenv.Node1, labenv.State{Root: "/lab"})
	for _, absent := range []string{"<tpm", "<smm", "secure="} {
		if strings.Contains(node, absent) {
			t.Errorf("node1 domain has %q", absent)
		}
	}
}

func TestDomainXMLBootOrder(t *testing.T) {
	st := labenv.State{Root: "/lab"}
	netFirst, err := DomainXML(labenv.Node2, st)
	if err != nil {
		t.Fatal(err)
	}
	diskFirst, err := domainXML(labenv.Node2, st, true)
	if err != nil {
		t.Fatal(err)
	}
	order := regexp.MustCompile(`(?s)<target dev='vda' bus='virtio'/>\s*<boot order='(\d)'/>.*<model type='virtio'/>\s*<boot order='(\d)'/>`)
	for _, c := range []struct {
		doc, disk, net string
	}{{netFirst, "2", "1"}, {diskFirst, "1", "2"}} {
		m := order.FindStringSubmatch(c.doc)
		if m == nil || m[1] != c.disk || m[2] != c.net {
			t.Errorf("boot orders %v, want disk %s and network %s", m, c.disk, c.net)
		}
	}

	// SetBootDisk defines the disk-first domain.
	defined, dst := setBootDiskXML(t, labenv.Node2)
	if want, err := domainXML(labenv.Node2, dst, true); err != nil || defined != want {
		t.Errorf("SetBootDisk defined\n%s\nwant (err %v)\n%s", defined, err, want)
	}
}

// setBootDiskXML runs SetBootDisk for m on a fresh state, with a virsh that
// keeps a copy of the file it is asked to define. It returns that copy and
// the state.
func setBootDiskXML(t *testing.T, m labenv.Machine) (string, labenv.State) {
	t.Helper()
	bin := t.TempDir()
	virsh := "#!/bin/sh\n[ \"$1 $2 $3\" = \"-c qemu:///system define\" ] && cp \"$4\" \"$DEFINED\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "virsh"), []byte(virsh), 0o755); err != nil {
		t.Fatal(err)
	}
	st := labenv.State{Root: t.TempDir()}
	if err := os.MkdirAll(st.VMDir(m.Name), 0o755); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(st)
	defined := filepath.Join(bin, "defined.xml")
	env.Extra = map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "DEFINED": defined}
	if err := SetBootDisk(context.Background(), env, m.Domain()); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(defined)
	if err != nil {
		t.Fatalf("SetBootDisk defined nothing: %v", err)
	}
	return string(doc), st
}

func TestDomainXMLEscapes(t *testing.T) {
	got, err := DomainXML(labenv.Node2, labenv.State{Root: "/tmp/a'b&c"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "<source file='/tmp/a&#39;b&amp;c/vms/node2/root.qcow2'/>") {
		t.Errorf("state root not escaped:\n%s", got)
	}

	// Every value that comes from the machine or the state reads back
	// unchanged. An unescaped ', & or < breaks the document.
	const bad = `'&<"`
	m := labenv.Node2
	m.Name, m.MAC = "n2"+bad, labenv.Node2.MAC+bad
	m.Spares = []labenv.Spare{{Serial: "S1" + bad, GiB: 1}}
	st := labenv.State{Root: "/tmp/r" + bad}
	doc, err := DomainXML(m, st)
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Name  string `xml:"name"`
		NVRAM string `xml:"os>nvram"`
		Disks []struct {
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
			Serial string `xml:"serial"`
		} `xml:"devices>disk"`
		MAC struct {
			Address string `xml:"address,attr"`
		} `xml:"devices>interface>mac"`
	}
	if err := xml.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatalf("values with %s break the document: %v\n%s", bad, err, doc)
	}
	if len(d.Disks) != 2 {
		t.Fatalf("%d disks, want root and one spare:\n%s", len(d.Disks), doc)
	}
	for _, c := range []struct{ what, got, want string }{
		{"name", d.Name, m.Domain()},
		{"nvram", d.NVRAM, NVRAM(st, m)},
		{"root disk", d.Disks[0].Source.File, RootDisk(st, m)},
		{"spare disk", d.Disks[1].Source.File, SpareDisk(st, m, m.Spares[0])},
		{"spare serial", d.Disks[1].Serial, m.Spares[0].Serial},
		{"mac", d.MAC.Address, m.MAC},
	} {
		if c.got != c.want {
			t.Errorf("%s reads back as %q, want %q", c.what, c.got, c.want)
		}
	}
}

func TestDomainXMLRejects(t *testing.T) {
	tooMany := labenv.Node1
	for i := 0; i < 7; i++ {
		tooMany.Spares = append(tooMany.Spares, labenv.Spare{Serial: "X", GiB: 1})
	}
	noMem := labenv.Node2
	noMem.MemoryMiB = 0
	noMAC := labenv.Node2
	noMAC.MAC = ""
	for _, m := range []labenv.Machine{tooMany, noMem, noMAC} {
		if _, err := DomainXML(m, labenv.State{Root: "/lab"}); err == nil {
			t.Errorf("DomainXML(%+v) succeeded", m)
		}
	}

	for name, edit := range map[string]func(m *labenv.Machine){
		"no name":            func(m *labenv.Machine) { m.Name = "" },
		"no vCPU":            func(m *labenv.Machine) { m.VCPU = 0 },
		"negative vCPU":      func(m *labenv.Machine) { m.VCPU = -1 },
		"negative memory":    func(m *labenv.Machine) { m.MemoryMiB = -1 },
		"no root disk":       func(m *labenv.Machine) { m.RootGiB = 0 },
		"negative root disk": func(m *labenv.Machine) { m.RootGiB = -1 },
		"7 spares":           func(m *labenv.Machine) { m.Spares = numberedSpares(7) },
	} {
		m := labenv.Node2
		edit(&m)
		if _, err := DomainXML(m, labenv.State{Root: "/lab"}); err == nil {
			t.Errorf("%s: DomainXML succeeded", name)
		}
	}

	// Six spares fill the SATA controller and are fine.
	six := labenv.Node2
	six.Spares = numberedSpares(6)
	doc, err := DomainXML(six, labenv.State{Root: "/lab"})
	if err != nil {
		t.Fatalf("6 spares: %v", err)
	}
	if n := strings.Count(doc, "bus='sata'"); n != 6 || !strings.Contains(doc, "<target dev='sdf' bus='sata'/>") {
		t.Errorf("6 spares: %d SATA disks, want 6 ending at sdf:\n%s", n, doc)
	}
}

// numberedSpares returns n 1 GiB spares with serials X1, X2, ...
func numberedSpares(n int) []labenv.Spare {
	s := make([]labenv.Spare, n)
	for i := range s {
		s[i] = labenv.Spare{Serial: fmt.Sprintf("X%d", i+1), GiB: 1}
	}
	return s
}

func TestUUID(t *testing.T) {
	form := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]string{}
	for _, m := range labenv.Machines() {
		u := UUID(m)
		if !form.MatchString(u) {
			t.Errorf("UUID(%s) = %q", m.Name, u)
		}
		if other, dup := seen[u]; dup {
			t.Errorf("%s and %s share UUID %s", m.Name, other, u)
		}
		seen[u] = m.Name
		if UUID(m) != u {
			t.Errorf("UUID(%s) is not stable", m.Name)
		}
	}
}

// TestDomainXMLValidates checks every lab domain against libvirt's own
// schema when virt-xml-validate is installed.
func TestDomainXMLValidates(t *testing.T) {
	validate, err := exec.LookPath("virt-xml-validate")
	if err != nil {
		t.Skip("virt-xml-validate not installed")
	}
	st := labenv.State{Root: t.TempDir()}
	for _, m := range labenv.Machines() {
		for _, diskFirst := range []bool{false, true} {
			doc, err := domainXML(m, st, diskFirst)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(st.Root, m.Name+".xml")
			if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(validate, path, "domain").CombinedOutput(); err != nil {
				t.Errorf("%s (diskFirst=%v): %v\n%s", m.Name, diskFirst, err, out)
			}
		}
	}
}
