package infra

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestNetworkXML(t *testing.T) {
	doc := NetworkXML()
	var n struct {
		Name    string `xml:"name"`
		Forward struct {
			Mode string `xml:"mode,attr"`
		} `xml:"forward"`
		Bridge struct {
			Name string `xml:"name,attr"`
		} `xml:"bridge"`
		IP struct {
			Address string `xml:"address,attr"`
			Netmask string `xml:"netmask,attr"`
			Range   struct {
				Start string `xml:"start,attr"`
				End   string `xml:"end,attr"`
			} `xml:"dhcp>range"`
			Hosts []struct {
				MAC   string `xml:"mac,attr"`
				Name  string `xml:"name,attr"`
				IP    string `xml:"ip,attr"`
				Lease struct {
					Expiry string `xml:"expiry,attr"`
					Unit   string `xml:"unit,attr"`
				} `xml:"lease"`
			} `xml:"dhcp>host"`
		} `xml:"ip"`
		Options []struct {
			Value string `xml:"value,attr"`
		} `xml:"options>option"`
	}
	if err := xml.Unmarshal([]byte(doc), &n); err != nil {
		t.Fatalf("NetworkXML is not XML: %v\n%s", err, doc)
	}
	if n.Name != "booty-lab" || n.Forward.Mode != "nat" || n.Bridge.Name != "virbr-blab" {
		t.Errorf("name/forward/bridge = %q/%q/%q", n.Name, n.Forward.Mode, n.Bridge.Name)
	}
	if n.IP.Address != "10.77.0.1" || n.IP.Netmask != "255.255.255.0" {
		t.Errorf("ip = %s/%s", n.IP.Address, n.IP.Netmask)
	}
	if n.IP.Range.Start != "10.77.0.100" || n.IP.Range.End != "10.77.0.199" {
		t.Errorf("range = %s-%s", n.IP.Range.Start, n.IP.Range.End)
	}
	want := map[string]string{
		"52:54:00:77:00:11": "10.77.0.11", "52:54:00:77:00:12": "10.77.0.12",
		"52:54:00:77:00:21": "10.77.0.21", "52:54:00:77:00:22": "10.77.0.22",
		"52:54:00:77:00:99": "10.77.0.99",
	}
	if len(n.IP.Hosts) != len(want) {
		t.Fatalf("%d DHCP hosts, want %d", len(n.IP.Hosts), len(want))
	}
	seen := map[string]bool{}
	for _, h := range n.IP.Hosts {
		if seen[h.MAC] {
			t.Errorf("host %s is listed twice", h.MAC)
		}
		seen[h.MAC] = true
		if want[h.MAC] != h.IP {
			t.Errorf("host %s -> %s, want %s", h.MAC, h.IP, want[h.MAC])
		}
		if h.Lease.Expiry != "24" || h.Lease.Unit != "hours" {
			t.Errorf("host %s lease = %s %s, want 24 hours", h.MAC, h.Lease.Expiry, h.Lease.Unit)
		}
	}
	if len(n.Options) != 1 || n.Options[0].Value != "address=/lab.booty.test/10.77.0.200" {
		t.Errorf("dnsmasq options = %+v", n.Options)
	}
	for _, bad := range []string{"<tftp", "<bootp", "autostart", "dhcp-boot"} {
		if strings.Contains(doc, bad) {
			t.Errorf("NetworkXML contains %q", bad)
		}
	}
}

func TestScratchMachine(t *testing.T) {
	if ScratchMachine.Domain() != "booty-lab-scratch" || ScratchMachine.MAC != "52:54:00:77:00:99" || ScratchMachine.IP != "10.77.0.99" {
		t.Errorf("ScratchMachine = %+v", ScratchMachine)
	}
	if ScratchMachine.VCPU != 4 || ScratchMachine.MemoryMiB != 6*1024 || ScratchMachine.RootGiB != 40 {
		t.Errorf("ScratchMachine size = %d vCPU, %d MiB, %d GiB, want 4 vCPU, 6144 MiB, 40 GiB",
			ScratchMachine.VCPU, ScratchMachine.MemoryMiB, ScratchMachine.RootGiB)
	}
	if _, ok := labenv.MachineByName("scratch"); ok {
		t.Error("the scratch VM must not be one of the suite's machines")
	}
}

func TestCheckNetworkDoc(t *testing.T) {
	ok := `<network><name>booty-lab</name><bridge name='virbr-blab'/><ip address='10.77.0.1' netmask='255.255.255.0'/></network>`
	if err := checkNetworkDoc([]byte(ok)); err != nil {
		t.Errorf("own network rejected: %v", err)
	}
	for name, doc := range map[string]string{
		"bridge":  `<network><bridge name='virbr0'/><ip address='10.77.0.1'/></network>`,
		"address": `<network><bridge name='virbr-blab'/><ip address='192.168.122.1'/></network>`,
		"garbage": `<network`,
	} {
		err := checkNetworkDoc([]byte(doc))
		if err == nil {
			t.Errorf("%s: foreign network accepted", name)
			continue
		}
		// A well-formed foreign network tells the user how to get rid of it.
		if name != "garbage" && !strings.Contains(err.Error(), "run `hack/lab/lab down`") {
			t.Errorf("%s: error %q does not say to run `hack/lab/lab down`", name, err)
		}
	}
}

func TestContainsLine(t *testing.T) {
	out := "default\n booty-lab \n\n"
	if !containsLine(out, "booty-lab") || containsLine(out, "booty") {
		t.Errorf("containsLine is not a whole-line match")
	}
}
