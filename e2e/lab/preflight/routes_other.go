//go:build !linux

package preflight

import (
	"errors"
	"net/netip"
)

// hostRoutes needs the Linux netlink route dump, so the route check fails
// closed elsewhere.
func hostRoutes(string) ([]netip.Prefix, error) {
	return nil, errors.New("reading every routing table needs Linux netlink")
}
