package infra

import (
	"context"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Leftovers lists the booty-lab-* objects outside the state directory that
// `lab down` removes: libvirt networks, the nft table and the firewalld
// runtime rules, podman containers and the lab Booty unit. Domains are
// listed by vm.Domains.
func Leftovers(ctx context.Context, env labenv.Env) ([]string, error) {
	var left []string
	nets, err := virsh(ctx, env, "net-list", "--all", "--name")
	if err != nil {
		return nil, err
	}
	for _, n := range strings.Fields(nets) {
		if strings.HasPrefix(n, labenv.Prefix) {
			left = append(left, "libvirt network "+n)
		}
	}
	fw, err := FirewallLeftovers(ctx, env)
	if err != nil {
		return nil, err
	}
	containers, err := ContainerLeftovers(ctx, env)
	if err != nil {
		return nil, err
	}
	left = append(append(left, fw...), containers...)
	loaded, err := labBootyLoaded(ctx, env)
	if err != nil {
		return nil, err
	}
	if loaded {
		left = append(left, "systemd unit "+labenv.LabBootyUnit)
	}
	return left, nil
}
