package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/vm"
)

// downItems are the state-root entries `down` deletes. The Bluefin and
// docker.io caches, the CA, the SSH key, the binaries, build.json,
// checkpoints and runs stay.
var downItems = []string{"vms", "booty-data", "services", "values.json", "minio.json"}

func init() {
	register("up", "bring up the lab's host side, build the workstation images and define node1, node2, ws1 and ws2 (idempotent)", func(ctx context.Context, args []string) error {
		if err := parseFlags(flag.NewFlagSet("up", flag.ContinueOnError), args); err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		_, err = l.up(ctx)
		return err
	})
	register("down", "remove every booty-lab-* object and verify none is left (keeps caches, checkpoints and runs)", func(ctx context.Context, args []string) error {
		if err := parseFlags(flag.NewFlagSet("down", flag.ContinueOnError), args); err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		return l.down(ctx)
	})
}

// hostSide brings up everything but the VMs (spec §4.2 to §4.4) and
// returns the build it started the lab Booty from.
func (l *lab) hostSide(ctx context.Context) (infra.Build, error) {
	l.step("state %s and SSH key", l.st.Root)
	if err := l.st.EnsureLayout(); err != nil {
		return infra.Build{}, err
	}
	if err := l.st.EnsureSSHKey(ctx); err != nil {
		return infra.Build{}, err
	}
	l.step("network %s on %s, nft table %s, firewalld runtime rules", labenv.NetworkName, labenv.Bridge, infra.NFTTable)
	if err := infra.EnsureNetwork(ctx, l.env); err != nil {
		return infra.Build{}, err
	}
	if err := infra.ApplyFirewall(ctx, l.env); err != nil {
		return infra.Build{}, err
	}
	l.step("lab CA, registry, docker.io cache and MinIO")
	ca, err := infra.EnsureCA(l.st)
	if err != nil {
		return infra.Build{}, err
	}
	if err := infra.StartServices(ctx, l.env, l.v, ca); err != nil {
		return infra.Build{}, err
	}
	l.step("build web, booty, bootyctl and the PR image")
	b, err := infra.BuildArtifacts(ctx, l.env, l.repo)
	if err != nil {
		return b, err
	}
	l.step("Bluefin %s and %s", l.v["BLUEFIN_VERSION"], labenv.LabBootyUnit)
	if err := infra.EnsureBluefin(ctx, l.env, l.v, b.Booty); err != nil {
		return b, err
	}
	if err := infra.StartLabBooty(ctx, l.env, l.v, b.Booty); err != nil {
		return b, err
	}
	return b, nil
}

// up is `lab up` (spec §5.1): preflight, the host side, then node1 and
// node2 defined, not started, with network-first boot; then the workstation
// images built and pushed, and ws1 and ws2 defined, not started, booting
// from overlays of ws-v1.qcow2.
func (l *lab) up(ctx context.Context) (infra.Build, error) {
	if err := l.preflight(ctx); err != nil {
		return infra.Build{}, err
	}
	b, err := l.hostSide(ctx)
	if err != nil {
		return b, err
	}
	for _, m := range []labenv.Machine{labenv.Node1, labenv.Node2} {
		l.step("define %s", m.Domain())
		if err := vm.CreateDisks(ctx, l.env, m, ""); err != nil {
			return b, err
		}
		if err := vm.Define(ctx, l.env, m); err != nil {
			return b, err
		}
	}
	l.step("workstation images %s and %s", strings.Join(infra.WSTags, ", "), infra.WSBaseImage(l.st))
	ca, err := infra.EnsureCA(l.st)
	if err != nil {
		return b, err
	}
	if _, err := infra.BuildWorkstationImages(ctx, l.env, l.v, ca); err != nil {
		return b, err
	}
	for _, m := range []labenv.Machine{labenv.WS1, labenv.WS2} {
		l.step("define %s", m.Domain())
		if err := vm.CreateDisks(ctx, l.env, m, infra.WSBaseImage(l.st)); err != nil {
			return b, err
		}
		if err := vm.Define(ctx, l.env, m); err != nil {
			return b, err
		}
		if err := vm.SetBootDisk(ctx, l.env, m.Domain()); err != nil {
			return b, err
		}
	}
	l.step("lab is up: build %s, image %s", b.Version, b.Image)
	return b, nil
}

// down removes every lab object, continuing past errors, then fails if
// any booty-lab-* object is left.
func (l *lab) down(ctx context.Context) error {
	var errs []error
	l.step("stop %s", labenv.LabBootyUnit)
	errs = append(errs, infra.StopLabBooty(ctx, l.env))
	doms, err := vm.Domains(ctx, l.env)
	errs = append(errs, err)
	for _, d := range doms {
		l.step("remove %s", d)
		if err := vm.Destroy(ctx, l.env, d); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, vm.Undefine(ctx, l.env, d))
	}
	l.step("remove network %s, nft table %s, firewalld runtime rules", labenv.NetworkName, infra.NFTTable)
	errs = append(errs, infra.DestroyNetwork(ctx, l.env), infra.RemoveFirewall(ctx, l.env))
	l.step("remove the lab containers")
	errs = append(errs, infra.StopServices(ctx, l.env))
	for _, item := range downItems {
		errs = append(errs, os.RemoveAll(l.st.Path(item)))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	left, err := leftovers(ctx, l.env)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("down left booty-lab objects behind:\n  %s", strings.Join(left, "\n  "))
	}
	l.step("down: no booty-lab-* domain, network, nft table, firewalld rule, container or unit is left")
	return nil
}

// leftovers lists every remaining lab object, domains included.
func leftovers(ctx context.Context, env labenv.Env) ([]string, error) {
	doms, err := vm.Domains(ctx, env)
	if err != nil {
		return nil, err
	}
	left := make([]string, 0, len(doms))
	for _, d := range doms {
		left = append(left, "libvirt domain "+d)
	}
	rest, err := infra.Leftovers(ctx, env)
	return append(left, rest...), err
}
