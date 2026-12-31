package preflight

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// DefaultProbes reads the real host: /proc/meminfo, statfs, the IPv4 routes
// of every routing table over netlink, the scrubbed PATH of env,
// `sudo -n -- true` and `virsh -c qemu:///system`.
func DefaultProbes(env labenv.Env) Probes {
	return Probes{
		MemAvailable: func() (uint64, error) {
			data, err := os.ReadFile("/proc/meminfo")
			if err != nil {
				return 0, err
			}
			return parseMemAvailable(data)
		},
		FreeBytes: freeBytes,
		Routes:    func() ([]netip.Prefix, error) { return hostRoutes(labenv.Bridge) },
		LookPath: func(file string) (string, error) {
			cmd := env.Command(context.Background(), file)
			return cmd.Path, cmd.Err
		},
		Stat: os.Stat,
		Sudo: func(ctx context.Context) error {
			_, err := labenv.Output(env.Sudo(ctx, "true"))
			return err
		},
		VirshNetworks: func(ctx context.Context) ([]string, error) { return virshNetworks(ctx, env) },
	}
}

func parseMemAvailable(data []byte) (uint64, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "MemAvailable:" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("MemAvailable: %w", err)
			}
			return kb * 1024, nil
		}
	}
	return 0, errors.New("no MemAvailable in /proc/meminfo")
}

// freeBytes is the space available to the user on the file system holding
// path, or its nearest existing parent.
func freeBytes(path string) (uint64, error) {
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		var st syscall.Statfs_t
		err := syscall.Statfs(p, &st)
		if err == nil {
			return st.Bavail * uint64(st.Bsize), nil
		}
		if !errors.Is(err, syscall.ENOENT) || p == filepath.Dir(p) {
			return 0, fmt.Errorf("statfs %s: %w", p, err)
		}
	}
}

func virshNetworks(ctx context.Context, env labenv.Env) ([]string, error) {
	list, err := labenv.Output(env.Command(ctx, "virsh", "-c", "qemu:///system", "net-list", "--all", "--name"))
	if err != nil {
		return nil, err
	}
	lab := netip.MustParsePrefix(labenv.SubnetCIDR)
	var hits []string
	for _, name := range strings.Split(list, "\n") {
		name = strings.TrimSpace(name)
		if name == "" || name == labenv.NetworkName {
			continue
		}
		doc, err := labenv.Output(env.Command(ctx, "virsh", "-c", "qemu:///system", "net-dumpxml", name))
		if err != nil {
			return nil, err
		}
		prefixes, err := networkPrefixes([]byte(doc))
		if err != nil {
			return nil, fmt.Errorf("network %s: %w", name, err)
		}
		for _, p := range prefixes {
			if p.Overlaps(lab) {
				hits = append(hits, name)
				break
			}
		}
	}
	return hits, nil
}

// networkPrefixes returns the IPv4 subnets of a libvirt network definition.
// Without netmask or prefix, libvirt uses the classful default.
func networkPrefixes(doc []byte) ([]netip.Prefix, error) {
	var n struct {
		IPs []struct {
			Family  string `xml:"family,attr"`
			Address string `xml:"address,attr"`
			Netmask string `xml:"netmask,attr"`
			Prefix  int    `xml:"prefix,attr"`
		} `xml:"ip"`
	}
	if err := xml.Unmarshal(doc, &n); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, ip := range n.IPs {
		if ip.Family == "ipv6" {
			continue
		}
		addr, err := netip.ParseAddr(ip.Address)
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("ip address %q is not IPv4", ip.Address)
		}
		bits := ip.Prefix
		if bits == 0 && ip.Netmask != "" {
			mask, err := netip.ParseAddr(ip.Netmask)
			if err != nil || !mask.Is4() {
				return nil, fmt.Errorf("netmask %q is not IPv4", ip.Netmask)
			}
			bits, _ = net.IPMask(mask.AsSlice()).Size()
		}
		if bits == 0 {
			switch first := addr.As4()[0]; {
			case first < 128:
				bits = 8
			case first < 192:
				bits = 16
			default:
				bits = 24
			}
		}
		out = append(out, netip.PrefixFrom(addr, bits).Masked())
	}
	return out, nil
}
