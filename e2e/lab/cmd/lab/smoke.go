package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/vm"
	"github.com/jeefy/booty/pkg/hardware"
)

// Smoke limits. The netboot is the UKI fetch, which records
// netbootPlatform; SSH waits for the live system to download its image
// and start sshd; an install waits for booty-install.service's success
// report, which marks the host installed just before it reboots (P9).
const (
	smokeNetbootTimeout = 10 * time.Minute
	smokeSSHTimeout     = 15 * time.Minute
	smokeInstallTimeout = 30 * time.Minute
	smokeCleanupTimeout = 2 * time.Minute
	smokePoll           = 5 * time.Second
)

// smokePlan is what `lab smoke` was asked to do. extensions is nil unless
// --extensions was given.
type smokePlan struct {
	install      bool
	ignitionFile string
	keep         bool
	destroy      bool
	extensions   []string
}

// parseSmoke reads `smoke [--install] [--ignition-file PATH] [--keep]
// [--extensions A,B]` or `smoke --destroy`.
func parseSmoke(args []string) (smokePlan, error) {
	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	var p smokePlan
	fs.BoolVar(&p.install, "install", false, "")
	fs.StringVar(&p.ignitionFile, "ignition-file", "", "")
	fs.BoolVar(&p.keep, "keep", false, "")
	fs.BoolVar(&p.destroy, "destroy", false, "")
	fs.Func("extensions", "", func(v string) error {
		p.extensions = nil
		for name := range strings.SplitSeq(v, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				return fmt.Errorf("--extensions: empty extension name in %q", v)
			}
			p.extensions = append(p.extensions, name)
		}
		return nil
	})
	if err := parseFlags(fs, args); err != nil {
		return smokePlan{}, err
	}
	if p.destroy && (p.install || p.ignitionFile != "" || p.keep || p.extensions != nil) {
		return smokePlan{}, errors.New("smoke: --destroy takes no other flag")
	}
	return p, nil
}

// scratchRegistration is the scratch host's record: what infra.RegisterNode
// registers for a node, installing only with --install, with the per-host
// Ignition template --ignition-file names (a path relative to the lab
// Booty's data dir) and with the extensions --extensions names instead of
// the nodes' own.
func scratchRegistration(p smokePlan) hardware.Host {
	h := infra.NodeRegistration(infra.ScratchMachine)
	h.DoInstall = p.install
	h.IgnitionFile = p.ignitionFile
	if p.extensions != nil {
		h.Extensions = slices.Clone(p.extensions)
	}
	return h
}

// registrationSummary is what the "register ..." step line says about h.
func registrationSummary(h hardware.Host) string {
	return fmt.Sprintf("os=%s doInstall=%t ignitionFile=%q extensions=%s", h.OS, h.DoInstall, h.IgnitionFile, strings.Join(h.Extensions, ","))
}

func init() {
	register("smoke", "boot booty-lab-scratch from the lab Booty (M1 exit check; --install, --ignition-file PATH, --extensions A,B, --keep, --destroy)", func(ctx context.Context, args []string) error {
		p, err := parseSmoke(args)
		if err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		return l.smoke(ctx, p)
	})
}

// smoke is `lab smoke` (spec §5.1). It replaces any scratch VM,
// runs preflight, checks the lab Booty's bindings before the VM starts,
// registers the scratch host, defines and starts booty-lab-scratch with
// network-first boot and waits for netbootPlatform=efi. Diskless, it then
// waits for SSH as core; with --install it waits for mode=installed
// instead, because without the P2 fix (spec M2) the installed disk has
// no core user (P5). Without --keep it removes the VM and the
// registration again, also after a failure.
func (l *lab) smoke(ctx context.Context, p smokePlan) error {
	m := infra.ScratchMachine
	if p.destroy {
		l.step("remove %s and its registration", m.Domain())
		if err := l.removeScratch(ctx); err != nil {
			return err
		}
		// Talk to the lab Booty only once it passes its safety check. With
		// the lab down (after a reboot, say) virbr-blab is gone, 10.77.0.1
		// is no local address, and the request would leave the host by the
		// default route.
		if err := infra.CheckLabBooty(ctx, l.env); err != nil {
			l.step("not unregistering %s: %v; `hack/lab/lab down` deletes the lab Booty's data, registrations included", m.MAC, err)
			return nil
		}
		return unregisterScratch(ctx)
	}
	if err := l.removeScratch(ctx); err != nil {
		return err
	}
	if err := l.preflight(ctx); err != nil {
		return err
	}
	l.step("check %s before any VM starts", labenv.LabBootyUnit)
	if err := infra.CheckLabBooty(ctx, l.env); err != nil {
		return fmt.Errorf("%w (run `hack/lab/lab up` first)", err)
	}
	h := scratchRegistration(p)
	l.step("register %s as %s: %s", m.MAC, h.Hostname, registrationSummary(h))
	if err := infra.Register(ctx, h); err != nil {
		return err
	}
	l.step("define and start %s", m.Domain())
	err := l.startScratch(ctx)
	if err == nil {
		err = l.smokeBoot(ctx, p, time.Now())
	}
	if err != nil {
		err = fmt.Errorf("%w (lab Booty log: journalctl -u %s)", err, labenv.LabBootyUnit)
	}
	if p.keep {
		if err == nil {
			l.step("kept %s running; remove it with `hack/lab/lab smoke --destroy`", m.Domain())
		}
		return err
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), smokeCleanupTimeout)
	defer cancel()
	l.step("remove %s and its registration", m.Domain())
	return errors.Join(err, l.removeScratch(cctx), unregisterScratch(cctx))
}

// startScratch creates the scratch VM's disks, defines it and starts it.
func (l *lab) startScratch(ctx context.Context) error {
	m := infra.ScratchMachine
	if err := vm.CreateDisks(ctx, l.env, m, ""); err != nil {
		return err
	}
	if err := vm.Define(ctx, l.env, m); err != nil {
		return err
	}
	return vm.Start(ctx, l.env, m.Domain())
}

// smokeBoot waits for the scratch VM's netboot and then for SSH as core
// (diskless) or for mode=installed (--install), and prints the host record.
func (l *lab) smokeBoot(ctx context.Context, p smokePlan, start time.Time) error {
	m := infra.ScratchMachine
	h, err := waitHost(ctx, smokeNetbootTimeout, func(h hardware.Host) error {
		if h.NetbootPlatform != hardware.PlatformEFI {
			return fmt.Errorf("netbootPlatform is %q, want %q", h.NetbootPlatform, hardware.PlatformEFI)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s did not netboot: %w", m.Domain(), err)
	}
	l.step("netboot after %s: netbootPlatform=%s netbootVersion=%s", since(start), h.NetbootPlatform, h.NetbootVersion)
	if p.install {
		h, err = waitHost(ctx, smokeInstallTimeout, func(h hardware.Host) error {
			if h.Mode != hardware.ModeInstalled {
				return fmt.Errorf("mode is %q, want %q (doInstall=%t installServedAt=%q)", h.Mode, hardware.ModeInstalled, h.DoInstall, h.InstallServedAt)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s did not install: %w", m.Domain(), err)
		}
		l.step("installed after %s: mode=%s", since(start), h.Mode)
	} else {
		if err := forgetHost(ctx, l.env, m.IP); err != nil {
			return err
		}
		core := labenv.Remote{Env: l.env, Machine: m, User: "core"}
		if err := core.WaitSSH(ctx, smokeSSHTimeout); err != nil {
			return fmt.Errorf("SSH as core to %s: %w", m.IP, err)
		}
		out, err := core.Run(ctx, `echo "hostname=$(hostname) $(grep -E '^(ID|VERSION_ID)=' /etc/os-release | tr '\n' ' ')"`)
		if err != nil {
			return err
		}
		l.step("SSH as core after %s: %s", since(start), strings.TrimSpace(out))
	}
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	l.step("host record: %s", data)
	return nil
}

// waitHost polls the scratch host's record until ok accepts it.
func waitHost(ctx context.Context, timeout time.Duration, ok func(hardware.Host) error) (hardware.Host, error) {
	var h hardware.Host
	err := labenv.Eventually(ctx, timeout, smokePoll, func(ctx context.Context) error {
		got, err := infra.GetHost(ctx, infra.ScratchMachine.MAC)
		if err != nil {
			return err
		}
		h = got
		return ok(h)
	})
	return h, err
}

// since is the time since start, rounded for the progress lines.
func since(start time.Time) time.Duration { return time.Since(start).Round(time.Second) }

// forgetHost drops ip from the lab's known_hosts: the live system makes
// new host keys on every boot.
func forgetHost(ctx context.Context, env labenv.Env, ip string) error {
	if _, err := os.Stat(env.State.KnownHosts()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_, err := labenv.Output(env.Command(ctx, "ssh-keygen", "-R", ip, "-f", env.State.KnownHosts()))
	return err
}

// removeScratch destroys and undefines booty-lab-scratch and deletes its
// disks. The lab Booty is not needed for it.
func (l *lab) removeScratch(ctx context.Context) error {
	dom := infra.ScratchMachine.Domain()
	if err := vm.Destroy(ctx, l.env, dom); err != nil {
		return err
	}
	if err := vm.Undefine(ctx, l.env, dom); err != nil {
		return err
	}
	return vm.RemoveDisks(l.st, dom)
}

// unregisterScratch removes the scratch host's record from the lab Booty.
func unregisterScratch(ctx context.Context) error {
	if err := infra.Unregister(ctx, infra.ScratchMachine.MAC); err != nil {
		return fmt.Errorf("unregister %s: %w (is the lab up?)", infra.ScratchMachine.MAC, err)
	}
	return nil
}
