package preflight

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// ribRoute is one IPv4 route of the kernel's routing dump.
type ribRoute struct {
	Dst   netip.Prefix
	Table uint32
	Type  uint8
	OIF   int // 0 when the route names no single output interface (multipath, throw, unreachable)
}

// hostRoutes returns the IPv4 routes of every routing table, filtered by
// parseRoutes. /proc/net/route shows only the main table, but policy routing
// can steer the lab's traffic from another one: Tailscale installs accepted
// subnet routes in table 52, looked up before main.
func hostRoutes(skipIface string) ([]netip.Prefix, error) {
	rib, err := syscall.NetlinkRIB(syscall.RTM_GETROUTE, syscall.AF_INET)
	if err != nil {
		return nil, fmt.Errorf("dump the IPv4 routing tables: %w", err)
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	skip := 0
	for _, ifc := range ifs {
		if ifc.Name == skipIface {
			skip = ifc.Index
		}
	}
	return parseRoutes(rib, skip)
}

// parseRoutes returns the destinations of the routes in an IPv4 RTM_GETROUTE
// dump that could carry the lab's traffic. It drops default routes, routes
// out of interface skipIndex (when it is not 0), the local table's address
// entries (local, broadcast, anycast and multicast) and throw routes, which
// only pass the lookup on to the next rule.
func parseRoutes(rib []byte, skipIndex int) ([]netip.Prefix, error) {
	routes, err := parseRIB(rib)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, r := range routes {
		switch {
		case r.Dst.Bits() == 0, skipIndex != 0 && r.OIF == skipIndex:
			continue
		}
		switch r.Type {
		case syscall.RTN_LOCAL, syscall.RTN_BROADCAST, syscall.RTN_ANYCAST, syscall.RTN_MULTICAST, syscall.RTN_THROW:
			continue
		}
		out = append(out, r.Dst)
	}
	return out, nil
}

// parseRIB decodes the RTM_NEWROUTE messages of an IPv4 route dump. It fails
// on a malformed message, so the route check fails closed.
func parseRIB(rib []byte) ([]ribRoute, error) {
	msgs, err := syscall.ParseNetlinkMessage(rib)
	if err != nil {
		return nil, fmt.Errorf("parse the route dump: %w", err)
	}
	var out []ribRoute
	for i := range msgs {
		m := &msgs[i]
		switch m.Header.Type {
		case syscall.NLMSG_DONE:
			return out, nil
		case syscall.NLMSG_ERROR:
			return nil, errors.New("the route dump ended in a netlink error")
		case syscall.RTM_NEWROUTE:
		default:
			continue
		}
		// struct rtmsg: family, dst_len, src_len, tos, table, protocol, scope, type, flags.
		if len(m.Data) < syscall.SizeofRtMsg {
			return nil, fmt.Errorf("route message %d is %d bytes, shorter than struct rtmsg", i, len(m.Data))
		}
		if m.Data[0] != syscall.AF_INET {
			continue
		}
		bits := int(m.Data[1])
		r := ribRoute{Table: uint32(m.Data[4]), Type: m.Data[7]}
		attrs, err := syscall.ParseNetlinkRouteAttr(m)
		if err != nil {
			return nil, fmt.Errorf("route message %d: %w", i, err)
		}
		dst := netip.IPv4Unspecified()
		hasDst := false
		for _, a := range attrs {
			switch a.Attr.Type {
			case syscall.RTA_DST:
				if len(a.Value) != 4 {
					return nil, fmt.Errorf("route message %d: destination is %d bytes", i, len(a.Value))
				}
				dst, hasDst = netip.AddrFrom4([4]byte(a.Value)), true
			case syscall.RTA_OIF:
				if len(a.Value) == 4 {
					r.OIF = int(binary.NativeEndian.Uint32(a.Value))
				}
			case syscall.RTA_TABLE:
				if len(a.Value) == 4 {
					r.Table = binary.NativeEndian.Uint32(a.Value)
				}
			}
		}
		if bits > 32 || (bits > 0 && !hasDst) {
			return nil, fmt.Errorf("route message %d: /%d route without an IPv4 destination", i, bits)
		}
		r.Dst = netip.PrefixFrom(dst, bits).Masked()
		out = append(out, r)
	}
	return nil, errors.New("the route dump has no NLMSG_DONE")
}
