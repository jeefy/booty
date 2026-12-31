//go:build linux

package dhcp

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestPort67BindsLimitedBroadcastWithoutRelay: without relay, and with
// Listen empty or an interface name, the port 67 socket binds
// 255.255.255.255, so it gets the broadcast DISCOVERs and no unicast.
// Relay mode and an IP Listen keep their address, and port 4011 binds as
// before.
func TestPort67BindsLimitedBroadcastWithoutRelay(t *testing.T) {
	for _, tc := range []struct {
		name             string
		listen           string
		relay            bool
		want67, want4011 net.IP
	}{
		{"every interface", "", false, net.IPv4bcast, net.IPv4zero},
		{"interface name", "lo", false, net.IPv4bcast, net.IPv4zero},
		{"relay", "", true, net.IPv4zero, net.IPv4zero},
		{"IP listen", "127.0.0.1", false, net.IPv4(127, 0, 0, 1), net.IPv4(127, 0, 0, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p67, p4011 := freePorts(t)
			srv, err := Start(Config{ServerIP: net.IPv4(127, 0, 0, 1), Listen: tc.listen, Relay: tc.relay, Port67: p67, Port4011: p4011}, make(chan error, 2))
			if errors.Is(err, syscall.EPERM) {
				t.Skipf("SO_BINDTODEVICE needs Linux >= 5.7 or CAP_NET_RAW: %v", err)
			}
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { srv.Shutdown(time.Second) })
			addrs := srv.Addrs()
			if len(addrs) != 2 || !addrs[0].IP.Equal(tc.want67) || addrs[0].Port != p67 || !addrs[1].IP.Equal(tc.want4011) || addrs[1].Port != p4011 {
				t.Fatalf("Addrs = %v, want %v:%d and %v:%d", addrs, tc.want67, p67, tc.want4011, p4011)
			}
		})
	}
}

// TestPort67BroadcastSocketReceivesBroadcast: the port 67 socket bound to
// 255.255.255.255 still receives a limited broadcast, and a unicast to the
// host does not reach it.
func TestPort67BroadcastSocketReceivesBroadcast(t *testing.T) {
	p67, _ := freePorts(t)
	srv, err := listen("lo", p67, true)
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("SO_BINDTODEVICE needs Linux >= 5.7 or CAP_NET_RAW: %v", err)
	}
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})

	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var opErr error
		if err := rc.Control(func(fd uintptr) {
			if opErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); opErr == nil {
				opErr = syscall.BindToDevice(int(fd), "lo")
			}
		}); err != nil {
			return err
		}
		return opErr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:0")
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("client SO_BINDTODEVICE needs Linux >= 5.7 or CAP_NET_RAW: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	client := pc.(*net.UDPConn)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})

	if _, err := client.WriteToUDP([]byte("discover"), &net.UDPAddr{IP: net.IPv4bcast, Port: p67}); err != nil {
		t.Fatal(err)
	}
	if err := srv.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := srv.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "discover" {
		t.Fatalf("the broadcast socket must get the limited broadcast, got %q, %v", buf[:n], err)
	}

	if _, err := client.WriteToUDP([]byte("unicast"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p67}); err != nil {
		t.Fatal(err)
	}
	if err := srv.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, _, err = srv.ReadFromUDP(buf)
	if err == nil {
		t.Fatalf("a unicast reached the broadcast socket: %q", buf[:n])
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after the unicast: want a timeout, got %v", err)
	}
}

// TestPort67LeavesUnicastToCoLocatedDHCPServer: a DHCP server on the same
// host (dnsmasq with bind-interfaces or bind-dynamic) holds a wildcard
// SO_REUSEADDR socket on port 67. Booty's port 67 socket, bound after it,
// must not take the unicast renewals its clients send.
func TestPort67LeavesUnicastToCoLocatedDHCPServer(t *testing.T) {
	p67, p4011 := freePorts(t)
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var opErr error
		if err := rc.Control(func(fd uintptr) {
			opErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		}); err != nil {
			return err
		}
		return opErr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", net.JoinHostPort("0.0.0.0", strconv.Itoa(p67)))
	if err != nil {
		t.Fatal(err)
	}
	dnsmasq := pc.(*net.UDPConn)
	t.Cleanup(func() {
		if err := dnsmasq.Close(); err != nil {
			t.Error(err)
		}
	})

	srv, err := Start(Config{ServerIP: net.IPv4(127, 0, 0, 1), Port67: p67, Port4011: p4011}, make(chan error, 2))
	if err != nil {
		t.Fatalf("Start next to a wildcard SO_REUSEADDR socket: %v", err)
	}
	t.Cleanup(func() { srv.Shutdown(time.Second) })

	client, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p67})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := client.Write([]byte("unicast renewal")); err != nil {
		t.Fatal(err)
	}
	if err := dnsmasq.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := dnsmasq.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "unicast renewal" {
		t.Fatalf("the co-located DHCP server must get the unicast renewal, got %q, %v", buf[:n], err)
	}
}
