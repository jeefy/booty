package preflight

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// testRoute is one route of a fake netlink dump.
type testRoute struct {
	dst   string
	table uint32
	typ   uint8
	oif   uint32 // 0: no RTA_OIF, as for multipath, throw and unreachable routes
}

// nlAttr encodes a route attribute, padded to 4 bytes.
func nlAttr(typ uint16, value []byte) []byte {
	b := make([]byte, syscall.SizeofRtAttr, syscall.SizeofRtAttr+len(value)+3)
	binary.NativeEndian.PutUint16(b[0:], uint16(syscall.SizeofRtAttr+len(value)))
	binary.NativeEndian.PutUint16(b[2:], typ)
	b = append(b, value...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func nlU32(v uint32) []byte { return binary.NativeEndian.AppendUint32(nil, v) }

// nlMessage encodes a netlink message as one part of a dump reply.
func nlMessage(typ uint16, payload []byte) []byte {
	b := make([]byte, syscall.NLMSG_HDRLEN, syscall.NLMSG_HDRLEN+len(payload))
	binary.NativeEndian.PutUint32(b[0:], uint32(syscall.NLMSG_HDRLEN+len(payload)))
	binary.NativeEndian.PutUint16(b[4:], typ)
	binary.NativeEndian.PutUint16(b[6:], syscall.NLM_F_MULTI)
	binary.NativeEndian.PutUint32(b[8:], 1)
	return append(b, payload...)
}

// ribDump encodes routes as the kernel answers an IPv4 RTM_GETROUTE dump:
// one RTM_NEWROUTE per route, then NLMSG_DONE. Like the kernel, it puts
// RT_TABLE_COMPAT in rtm_table for tables above 255 and always sends
// RTA_TABLE.
func ribDump(routes ...testRoute) []byte {
	var out []byte
	for _, r := range routes {
		p := netip.MustParsePrefix(r.dst)
		rt := make([]byte, syscall.SizeofRtMsg)
		rt[0] = syscall.AF_INET
		rt[1] = byte(p.Bits())
		rt[4] = syscall.RT_TABLE_COMPAT
		if r.table <= 0xff {
			rt[4] = byte(r.table)
		}
		rt[7] = r.typ
		rt = append(rt, nlAttr(syscall.RTA_TABLE, nlU32(r.table))...)
		if p.Bits() > 0 {
			a := p.Addr().As4()
			rt = append(rt, nlAttr(syscall.RTA_DST, a[:])...)
		}
		if r.oif != 0 {
			rt = append(rt, nlAttr(syscall.RTA_OIF, nlU32(r.oif))...)
		}
		out = append(out, nlMessage(syscall.RTM_NEWROUTE, rt)...)
	}
	return append(out, nlDone...)
}

var nlDone = nlMessage(syscall.NLMSG_DONE, make([]byte, 4))

const (
	lanIndex    = 2
	bridgeIndex = 7
	tsIndex     = 9
	tableTS     = 52 // Tailscale's table, looked up before main (rule 5270)
)

var (
	mainDefault   = testRoute{"0.0.0.0/0", syscall.RT_TABLE_MAIN, syscall.RTN_UNICAST, lanIndex}
	mainLAN       = testRoute{"192.168.1.0/24", syscall.RT_TABLE_MAIN, syscall.RTN_UNICAST, lanIndex}
	mainLab       = testRoute{"10.77.0.0/24", syscall.RT_TABLE_MAIN, syscall.RTN_UNICAST, bridgeIndex}
	mainMultipath = testRoute{"172.16.0.0/12", syscall.RT_TABLE_MAIN, syscall.RTN_UNICAST, 0}
	tsSubnet      = testRoute{"10.0.0.0/8", tableTS, syscall.RTN_UNICAST, tsIndex}
)

// hostDump is a workstation whose tailnet routes live outside the main
// table, so /proc/net/route never shows them.
var hostDump = []testRoute{
	mainDefault, mainLAN, mainLab, mainMultipath,
	{"10.77.0.1/32", syscall.RT_TABLE_LOCAL, syscall.RTN_LOCAL, bridgeIndex},
	{"10.77.0.255/32", syscall.RT_TABLE_LOCAL, syscall.RTN_BROADCAST, bridgeIndex},
	{"127.0.0.0/8", syscall.RT_TABLE_LOCAL, syscall.RTN_LOCAL, 1},
	{"192.168.1.255/32", syscall.RT_TABLE_LOCAL, syscall.RTN_BROADCAST, lanIndex},
	tsSubnet,
	{"100.64.0.0/10", 1000, syscall.RTN_UNICAST, tsIndex},
	{"10.77.0.0/24", tableTS, syscall.RTN_THROW, 0},
	{"10.77.0.0/16", tableTS, syscall.RTN_UNREACHABLE, 0},
}

func TestParseRIB(t *testing.T) {
	got, err := parseRIB(ribDump(hostDump...))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(hostDump) {
		t.Fatalf("parseRIB returned %d routes, want %d: %v", len(got), len(hostDump), got)
	}
	for i, want := range hostDump {
		r := got[i]
		if r.Dst != netip.MustParsePrefix(want.dst) || r.Table != want.table || r.Type != want.typ || r.OIF != int(want.oif) {
			t.Errorf("route %d = %+v, want %+v", i, r, want)
		}
	}
	lan := ribDump(mainLAN)
	for name, rib := range map[string][]byte{
		"truncated": lan[:20],
		"no done":   lan[:len(lan)-len(nlDone)],
		"no dst":    append(nlMessage(syscall.RTM_NEWROUTE, append([]byte{syscall.AF_INET, 24}, make([]byte, syscall.SizeofRtMsg-2)...)), nlDone...),
		"short":     append(nlMessage(syscall.RTM_NEWROUTE, []byte{syscall.AF_INET, 24, 0, 0}), nlDone...),
		"error":     nlMessage(syscall.NLMSG_ERROR, make([]byte, 20)),
	} {
		if rs, err := parseRIB(rib); err == nil {
			t.Errorf("%s: parseRIB = %v, want an error", name, rs)
		}
	}
}

func TestParseRoutes(t *testing.T) {
	got, err := parseRoutes(ribDump(hostDump...), bridgeIndex)
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.0/24"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("10.77.0.0/16"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parseRoutes = %v, want %v", got, want)
	}

	// A route in Tailscale's table alone covers the lab: the check must see it.
	p := okProbes()
	p.Routes = func() ([]netip.Prefix, error) {
		return parseRoutes(ribDump(mainDefault, mainLAN, mainLab, tsSubnet), bridgeIndex)
	}
	rs := Run(context.Background(), p, okOptions())
	if f := failed(rs); !slices.Equal(f, []string{"subnet route"}) || !strings.Contains(Err(rs).Error(), "10.0.0.0/8") {
		t.Fatalf("failed checks = %v (%v), want [subnet route] naming 10.0.0.0/8", f, Err(rs))
	}

	// Without the bridge, no interface index is skipped, including the
	// missing index of a multipath route.
	got, err = parseRoutes(ribDump(mainLab, mainMultipath), 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24"), netip.MustParsePrefix("172.16.0.0/12")}; !slices.Equal(got, want) {
		t.Fatalf("parseRoutes without the bridge = %v, want %v", got, want)
	}
}

// TestDefaultProbesRoutesReadEveryTable checks the real dump: it must hold
// the local table, and Routes must report every unicast route of every table
// other than main and local, not only what /proc/net/route lists.
func TestDefaultProbesRoutesReadEveryTable(t *testing.T) {
	rib, err := syscall.NetlinkRIB(syscall.RTM_GETROUTE, syscall.AF_INET)
	if err != nil {
		t.Fatal(err)
	}
	all, err := parseRIB(rib)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) == 0 {
		t.Skip("no IPv4 routes in this network namespace")
	}
	if !slices.ContainsFunc(all, func(r ribRoute) bool { return r.Table == syscall.RT_TABLE_LOCAL }) {
		t.Fatalf("the route dump has no local-table route, so it is not a dump of every table: %v", all)
	}
	bridge := 0
	if ifc, err := net.InterfaceByName(labenv.Bridge); err == nil {
		bridge = ifc.Index
	}
	got, err := DefaultProbes(labenv.NewEnv(labenv.State{Root: t.TempDir()})).Routes()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.Table == syscall.RT_TABLE_MAIN || r.Table == syscall.RT_TABLE_LOCAL || r.Type != syscall.RTN_UNICAST ||
			r.Dst.Bits() == 0 || (bridge > 0 && r.OIF == bridge) {
			continue
		}
		if !slices.Contains(got, r.Dst) {
			t.Errorf("Routes misses %s in table %d", r.Dst, r.Table)
		}
	}
}
