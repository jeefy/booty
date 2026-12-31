package infra

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestNFTRuleset(t *testing.T) {
	got := NFTRuleset()
	want := `table inet booty-lab {
	chain input {
		type filter hook input priority filter - 10; policy accept;
		iifname "virbr-blab" jump from-lab
		iifname != { "virbr-blab", "lo" } ip daddr 10.77.0.1 drop
		iifname != { "virbr-blab", "lo" } tcp dport 18080 drop
		iifname != { "virbr-blab", "lo" } udp dport 16969 drop
	}
	chain from-lab {
		ct state established,related accept
		meta l4proto { icmp, ipv6-icmp } accept
		udp dport { 67, 4011 } accept
		ip daddr 10.77.0.1 udp dport { 53, 16969 } accept
		ip daddr 10.77.0.1 tcp dport { 53, 18080, 5000, 5001, 19000 } accept
		drop
	}
	chain forward {
		type filter hook forward priority filter - 10; policy accept;
		iifname "virbr-blab" ip daddr != 10.77.0.0/24 ip daddr { 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 } drop
		iifname "virbr-blab" meta nfproto ipv6 drop
		oifname "virbr-blab" iifname != "virbr-blab" ct state new drop
	}
}
`
	if got != want {
		t.Errorf("NFTRuleset() =\n%s\nwant\n%s", got, want)
	}
}

func TestMinioPortMatchesTopology(t *testing.T) {
	if want := fmt.Sprintf("%s:%d", labenv.HostIP, MinioPort); labenv.MinioAddr != want {
		t.Errorf("labenv.MinioAddr = %s, want %s", labenv.MinioAddr, want)
	}
}

func TestRichRules(t *testing.T) {
	got := RichRules()
	want := []string{
		`rule family="ipv4" destination address="10.77.0.1" port port="4011" protocol="udp" accept`,
		`rule family="ipv4" destination address="10.77.0.1" port port="16969" protocol="udp" accept`,
		`rule family="ipv4" destination address="10.77.0.1" port port="18080" protocol="tcp" accept`,
		`rule family="ipv4" destination address="10.77.0.1" port port="5000" protocol="tcp" accept`,
		`rule family="ipv4" destination address="10.77.0.1" port port="5001" protocol="tcp" accept`,
		`rule family="ipv4" destination address="10.77.0.1" port port="19000" protocol="tcp" accept`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("RichRules() =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCheckNFTListing(t *testing.T) {
	if err := checkNFTListing(NFTRuleset()); err != nil {
		t.Errorf("own ruleset rejected: %v", err)
	}
	// Each rule the check requires (the jump, the three drops and the
	// forward chain), lost by one edit of the ruleset; the error names it.
	for _, c := range []struct{ from, to, named string }{
		{`iifname "virbr-blab" jump from-lab`, `iifname "virbr-blab" accept`, "jump from-lab"},
		{"ip daddr 10.77.0.1 drop", "ip daddr 10.77.0.1 accept", "10.77.0.1"},
		{"tcp dport 18080 drop", "tcp dport 18080 accept", "18080"},
		{"udp dport 16969 drop", "udp dport 16969 accept", "16969"},
		{"hook forward priority filter - 10;", "hook forward priority filter;", "hook forward"},
	} {
		broken := strings.Replace(NFTRuleset(), c.from, c.to, 1)
		if broken == NFTRuleset() {
			t.Fatalf("NFTRuleset() has no %q", c.from)
		}
		if err := checkNFTListing(broken); err == nil || !strings.Contains(err.Error(), c.named) {
			t.Errorf("ruleset without %q: err = %v", c.from, err)
		}
	}
	if err := checkNFTListing(""); err == nil {
		t.Error("empty listing accepted")
	}
}
