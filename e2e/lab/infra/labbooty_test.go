package infra

import (
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestLabBootyArgs(t *testing.T) {
	want := []string{
		"--dataDir=/st/booty-data",
		"--serverIP=10.77.0.1",
		"--httpPort=18080",
		"--tftpPort=16969",
		"--proxyDHCP=true",
		"--proxyDHCPListen=virbr-blab",
		"--bluefinVersion=26.12.4748",
		"--flatcarChannel=none",
		"--coreOSChannel=none",
		"--doInstallClearOn=next-boot",
		"--installMinDuration=1h0m0s",
		"--sshAuthorizedKeysFile=/st/ssh/id_ed25519.pub",
		"--platform=off",
		"--auth=none",
		"--updateSchedule=0 0 1 1 *",
	}
	if got := LabBootyArgs(labenv.State{Root: "/st"}, "26.12.4748"); !slices.Equal(got, want) {
		t.Errorf("LabBootyArgs:\n got %q\nwant %q", got, want)
	}
}

func TestSystemdRunArgs(t *testing.T) {
	got := systemdRunArgs(labenv.State{Root: "/st"}, 1000, 1001, "/st/bin/booty", []string{"--a", "--b"})
	want := []string{
		"systemd-run",
		"--unit=booty-lab-booty.service",
		"--description=booty-lab: lab Booty",
		"--collect",
		"--uid=1000",
		"--gid=1001",
		"--working-directory=/st/booty-data",
		"--property=AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"--property=CapabilityBoundingSet=CAP_NET_BIND_SERVICE",
		"--",
		"/st/bin/booty", "--a", "--b",
	}
	if !slices.Equal(got, want) {
		t.Errorf("systemdRunArgs:\n got %q\nwant %q", got, want)
	}
}

// Listings as `ss -Hulnp` and `ss -Htlnp` print them on the lab host.
const (
	goodUDP = `UNCONN 0      0      255.255.255.255%virbr-blab:67    0.0.0.0:* users:(("booty",pid=372322,fd=9))
UNCONN 0      0      0.0.0.0%virbr-blab:67    0.0.0.0:* users:(("dnsmasq",pid=274851,fd=3))
UNCONN 0      0          0.0.0.0%virbr0:67    0.0.0.0:* users:(("dnsmasq",pid=3864797,fd=3))
UNCONN 0      0      0.0.0.0%virbr-blab:4011  0.0.0.0:* users:(("booty",pid=372322,fd=10))
UNCONN 0      0                       *:16969       *:* users:(("booty",pid=372322,fd=4))
`
	goodTCP = `LISTEN 0      4096                                        *:18080       *:* users:(("booty",pid=372322,fd=7))
LISTEN 0      4096                                        *:8080       *:* users:(("other",pid=1,fd=7))
`
)

func TestCheckBindings(t *testing.T) {
	if err := checkBindings(goodUDP, goodTCP, 372322); err != nil {
		t.Fatalf("good listing: %v", err)
	}
	for name, tc := range map[string]struct {
		udp, tcp, want string
	}{
		"unbound 67": {
			udp:  strings.Replace(goodUDP, "255.255.255.255%virbr-blab:67    0.0.0.0:* users:((\"booty\"", "255.255.255.255:67    0.0.0.0:* users:((\"booty\"", 1),
			tcp:  goodTCP,
			want: "ProxyDHCP listens on 255.255.255.255:67",
		},
		"67 on every address": {
			udp:  strings.Replace(goodUDP, "255.255.255.255%virbr-blab:67    0.0.0.0:* users:((\"booty\"", "0.0.0.0%virbr-blab:67    0.0.0.0:* users:((\"booty\"", 1),
			tcp:  goodTCP,
			want: "ProxyDHCP listens on 0.0.0.0%virbr-blab:67, not 255.255.255.255%virbr-blab:67",
		},
		"4011 on the broadcast address": {
			udp:  strings.Replace(goodUDP, "0.0.0.0%virbr-blab:4011", "255.255.255.255%virbr-blab:4011", 1),
			tcp:  goodTCP,
			want: "ProxyDHCP listens on 255.255.255.255%virbr-blab:4011, not 0.0.0.0%virbr-blab:4011",
		},
		"4011 on another interface": {
			udp:  strings.Replace(goodUDP, "%virbr-blab:4011", "%enp3s0:4011", 1),
			tcp:  goodTCP,
			want: "ProxyDHCP listens on 0.0.0.0%enp3s0:4011",
		},
		"no ProxyDHCP": {
			udp:  "UNCONN 0 0 *:16969 *:* users:((\"booty\",pid=372322,fd=4))\n",
			tcp:  goodTCP,
			want: "ProxyDHCP ports on virbr-blab are []",
		},
		"no 4011": {
			udp:  withoutLines(goodUDP, "%virbr-blab:4011"),
			tcp:  goodTCP,
			want: "ProxyDHCP ports on virbr-blab are [67]",
		},
		"no 67 of its own": {
			udp:  withoutLines(goodUDP, `%virbr-blab:67    0.0.0.0:* users:(("booty"`),
			tcp:  goodTCP,
			want: "ProxyDHCP ports on virbr-blab are [4011]",
		},
		"extra UDP": {
			udp:  goodUDP + "UNCONN 0 0 *:69 *:* users:((\"booty\",pid=372322,fd=11))\n",
			tcp:  goodTCP,
			want: "unexpected UDP listener *:69",
		},
		"extra TCP": {
			udp:  goodUDP,
			tcp:  goodTCP + "LISTEN 0 4096 *:6060 *:* users:((\"booty\",pid=372322,fd=12))\n",
			want: "unexpected TCP listener *:6060",
		},
		"no HTTP": {
			udp:  goodUDP,
			tcp:  "",
			want: "no HTTP listener on port 18080",
		},
	} {
		if tc.udp == goodUDP && tc.tcp == goodTCP {
			t.Fatalf("%s: the edit no longer changes the good listing", name)
		}
		err := checkBindings(tc.udp, tc.tcp, 372322)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", name, err, tc.want)
		}
	}
}

// withoutLines drops the lines of listing that contain substr.
func withoutLines(listing, substr string) string {
	var b strings.Builder
	for _, line := range strings.SplitAfter(listing, "\n") {
		if !strings.Contains(line, substr) {
			b.WriteString(line)
		}
	}
	return b.String()
}
