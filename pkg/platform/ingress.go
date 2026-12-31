package platform

import (
	"fmt"
	"net/netip"
	"strings"
)

// The ingress VIP is the first address of the MetalLB pool
// (effectiveIngressIP): DNS answers *.<BaseDomain> with it and Envoy
// Gateway's LoadBalancer Service must hold it. Envoy asks for it by name
// (renderGatewayManifest), and renderMetalLBPool keeps it in its own
// autoAssign: false pool, so no unpinned LoadBalancer Service can take it
// first (B7).

// splitIngressPool splits a MetalLB pool ("a-b", a CIDR, or one IP) into the
// ingress VIP and the remaining addresses, each a MetalLB address entry. ok
// is false when the pool has no usable bounds (an inverted or mixed-family
// range); the caller then renders the pool as written.
func splitIngressPool(pool string) (vip netip.Addr, rest []string, ok bool) {
	pool = strings.TrimSpace(pool)
	var first, last netip.Addr
	if a, b, isRange := strings.Cut(pool, "-"); isRange {
		var err1, err2 error
		first, err1 = netip.ParseAddr(strings.TrimSpace(a))
		last, err2 = netip.ParseAddr(strings.TrimSpace(b))
		if err1 != nil || err2 != nil || first.Is4() != last.Is4() || last.Less(first) {
			return netip.Addr{}, nil, false
		}
		vip = first
	} else if pfx, err := netip.ParsePrefix(pool); err == nil {
		// effectiveIngressIP takes the address as written, so a CIDR
		// written with host bits ("192.168.50.5/27") puts the VIP there.
		vip = pfx.Addr()
		first = pfx.Masked().Addr()
		last = prefixLast(pfx)
	} else if a, err := netip.ParseAddr(pool); err == nil {
		vip, first, last = a, a, a
	} else {
		return netip.Addr{}, nil, false
	}
	if vip != first {
		rest = append(rest, addressEntry(first, vip.Prev()))
	}
	if vip != last {
		rest = append(rest, addressEntry(vip.Next(), last))
	}
	return vip, rest, true
}

// prefixLast is the last address of p.
func prefixLast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// addressEntry renders lo..hi as a MetalLB address: a /32 (/128) for one
// address, else "lo-hi".
func addressEntry(lo, hi netip.Addr) string {
	if lo == hi {
		return netip.PrefixFrom(lo, lo.BitLen()).String()
	}
	return lo.String() + "-" + hi.String()
}

// ValidateAdGuardIPs rejects a change that puts an AdGuard LoadBalancer IP
// on the ingress VIP (D-B7). cur is the saved state and next the state a
// request would save. Only what the request changes is checked: an AdGuard
// IP it changes, or both of them when it moves the VIP. Manager.Promote, the
// API's config handler and bootyctl up's re-run call it; ValidateState does
// not. So a state that already has the clash can still change its other
// settings, also from the web UI, whose forms send the current pool and
// AdGuard IP back unchanged.
func ValidateAdGuardIPs(cur, next State) error {
	if strings.TrimSpace(next.Networking.MetalLBPool) == "" {
		return nil
	}
	vip := effectiveIngressIP(next)
	vipMoved := strings.TrimSpace(cur.Networking.MetalLBPool) == "" || effectiveIngressIP(cur) != vip
	for _, f := range []struct{ field, was, value string }{
		{"dns.adguardIP", cur.Addons.DNS.AdGuardIP, next.Addons.DNS.AdGuardIP},
		{"dns.adguardSecondaryIP", cur.Addons.DNS.AdGuardSecondaryIP, next.Addons.DNS.AdGuardSecondaryIP},
	} {
		if !vipMoved && strings.TrimSpace(f.was) == strings.TrimSpace(f.value) {
			continue
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(f.value))
		if err != nil {
			continue
		}
		if ip.String() == vip {
			return fmt.Errorf("%s %s is the ingress VIP, the first address of the MetalLB pool, which Envoy Gateway holds; pick another pool address", f.field, ip)
		}
	}
	return nil
}
