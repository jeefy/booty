//go:build lab

package lab_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/topology"
	"github.com/jeefy/booty/e2e/lab/vm"
	"github.com/jeefy/booty/pkg/hardware"
)

// Phase 0 limits. Both nodes install at the same time; an install pulls
// the Bluefin image from the lab Booty and reboots once. Booty marks a
// host installed when its install reports success, just before that
// reboot (P9), so the install wait covers the image pull and the disk
// write. The disk-boot wait covers the reboot, the disk boot, up to 10
// minutes for the zfs sysext fetch (topology.SysextFetchedScript) and the
// power cycle.
const (
	p0NetbootTimeout   = 15 * time.Minute
	p0InstallTimeout   = 45 * time.Minute
	p0DiskBootTimeout  = 60 * time.Minute
	p0ProvisionTimeout = 30 * time.Minute
	p0SSHTimeout       = 40 * time.Minute
	p0Poll             = 10 * time.Second
)

// p0Nodes are the machines phase 0 installs.
var p0Nodes = []labenv.Machine{labenv.Node1, labenv.Node2}

// phase0Topology installs node1 and node2 from the lab Booty and provisions
// them (spec §5.2 phase 0, checklist §0). `lab up` has
// defined both VMs with network-first boot; phase 0 starts only with
// `hack/lab/lab run --fresh`.
func phase0Topology(t *testing.T, l *labtest.Lab) {
	passed := map[string]bool{}
	need := func(c *labtest.C, items ...string) {
		for _, it := range items {
			if !passed[it] {
				c.Skipf("needs phase0/%s, which did not pass", it)
			}
		}
	}
	ca, caErr := infra.EnsureCA(l.State)

	l.Item(t, "services-healthy", 2*time.Minute, func(c *labtest.C) {
		if caErr != nil {
			c.Fatalf("lab CA: %v", caErr)
		}
		m, err := infra.LoadMinIO(l.State)
		if err != nil {
			c.Fatalf("%v (run `hack/lab/lab up`)", err)
		}
		if err := infra.CheckServices(c.Ctx(), ca, m); err != nil {
			c.Fatalf("%v", err)
		}
		passed["services-healthy"] = true
	})

	l.Item(t, "boot-nodes", 5*time.Minute, func(c *labtest.C) {
		for _, m := range p0Nodes {
			if err := infra.RegisterNode(c.Ctx(), m); err != nil {
				c.Fatalf("register %s: %v", m.Name, err)
			}
			if err := vm.Start(c.Ctx(), l.Env, m.Domain()); err != nil {
				c.Fatalf("%v", err)
			}
			c.Logf("registered %s (%s, installDisk %s) and started %s", m.Name, m.MAC, infra.NodeInstallDisk, m.Domain())
		}
		passed["boot-nodes"] = true
	})

	for _, m := range p0Nodes {
		l.Item(t, m.Name+"-netboot", p0NetbootTimeout, func(c *labtest.C) {
			need(c, "boot-nodes")
			h := p0WaitHost(c, m, p0NetbootTimeout-time.Minute, topology.NetbootDone)
			c.Logf("%s netbooted: netbootPlatform=%s netbootVersion=%s installServedAt=%s", m.Name, h.NetbootPlatform, h.NetbootVersion, h.InstallServedAt)
			passed[m.Name+"-netboot"] = true
		})
	}
	for _, m := range p0Nodes {
		l.Item(t, m.Name+"-installed", p0InstallTimeout, func(c *labtest.C) {
			need(c, m.Name+"-netboot")
			h := p0WaitHost(c, m, p0InstallTimeout-time.Minute, topology.InstallDone)
			c.Logf("%s installed: mode=%s doInstall=%t", m.Name, h.Mode, h.DoInstall)
			status, body := p0Get(c, topology.PreviewURL(infra.LabBootyURL, m.MAC))
			if err := topology.CheckInstalledAnswer(status, body); err != nil {
				c.Fatalf("%s: %v", m.Name, err)
			}
			// P9: the install unit's report marked the host installed, not
			// the next-boot timing rule (--installMinDuration).
			var journal string
			err := labenv.Eventually(c.Ctx(), 30*time.Second, 5*time.Second, func(ctx context.Context) error {
				out, err := infra.LabBootyLog(ctx, l.Env, l.Run.Info.StartedAt)
				if err != nil {
					return err
				}
				journal = out
				return topology.CheckInstallReported(out, m.MAC)
			})
			if err != nil {
				c.Artifact("lab-booty-journal.txt", []byte(journal))
				c.Fatalf("%s: %v", m.Name, err)
			}
			passed[m.Name+"-installed"] = true
		})
	}
	for _, m := range p0Nodes {
		l.Item(t, m.Name+"-disk-boot", p0DiskBootTimeout, func(c *labtest.C) {
			need(c, m.Name+"-installed")
			// mode=installed means the install reported success and the
			// live system is rebooting: ProxyDHCP offers an installed host
			// no boot file, so the firmware boots the disk. Only the disk
			// lets root in (the live system's root is locked), so poll root
			// SSH and forget the host key before every try: accept-new
			// would otherwise pin the key of a live system that is still
			// shutting down, and the disk makes a new one on every install.
			// Let that first disk boot finish (it applies the installed
			// Ignition config and fetches the zfs sysext) before the power
			// cycle that puts the disk first for good.
			r := l.Env.Remote(m)
			// A known_hosts failure is no slow disk boot: it ends the poll.
			var forgetErr error
			err := labenv.Eventually(c.Ctx(), p0SSHTimeout, p0Poll, func(ctx context.Context) error {
				if err := infra.ForgetHost(ctx, l.Env, m.IP); err != nil {
					forgetErr = err
					return nil
				}
				_, err := r.Run(ctx, "true")
				return err
			})
			if forgetErr != nil {
				c.Fatalf("%s: forget its host key in the lab's known_hosts: %v", m.Name, forgetErr)
			}
			if err != nil {
				c.Fatalf("%s did not come up from its disk: %v", m.Name, err)
			}
			// Root SSH answers before booty-sysext-zfs.service has fetched the
			// zfs sysext; a shutdown now would cut the fetch short.
			if _, err := r.Run(c.Ctx(), topology.SysextFetchedScript("/var/lib/extensions")); err != nil {
				c.Fatalf("%v", err)
			}
			if err := vm.Shutdown(c.Ctx(), l.Env, m.Domain(), vm.ShutdownTimeout); err != nil {
				c.Fatalf("%v", err)
			}
			if err := vm.SetBootDisk(c.Ctx(), l.Env, m.Domain()); err != nil {
				c.Fatalf("%v", err)
			}
			if err := vm.Start(c.Ctx(), l.Env, m.Domain()); err != nil {
				c.Fatalf("%v", err)
			}
			passed[m.Name+"-disk-boot"] = true
		})
	}
	for _, m := range p0Nodes {
		l.Item(t, m.Name+"-provision", p0ProvisionTimeout, func(c *labtest.C) {
			need(c, m.Name+"-disk-boot")
			if caErr != nil {
				c.Fatalf("lab CA: %v", caErr)
			}
			b, err := infra.LoadBuild(l.State)
			if err != nil {
				c.Fatalf("%v (run `hack/lab/lab up`)", err)
			}
			if err := infra.ProvisionNode(c.Ctx(), l.Env, m, b, ca); err != nil {
				c.Fatalf("%v", err)
			}
			c.Logf("%s provisioned with booty and bootyctl %s (PR %s)", m.Name, b.Version, b.PRSHA)
			passed[m.Name+"-provision"] = true
		})
	}
	for _, m := range p0Nodes {
		l.Item(t, m.Name+"-hardware", 2*time.Minute, func(c *labtest.C) {
			need(c, m.Name+"-provision")
			out, err := l.Env.Remote(m).Run(c.Ctx(), topology.HardwareScript(m))
			if err != nil {
				c.Fatalf("%v", err)
			}
			c.Artifact("hardware.txt", []byte(out))
			for _, p := range topology.HardwareProblems(m, out) {
				c.Errorf("%s: %s", m.Name, p)
			}
		})
	}

	l.Item(t, "dns-and-pool", 3*time.Minute, func(c *labtest.C) {
		need(c, "node1-provision")
		name := "x." + labenv.LabDomain
		out, err := l.Node1.Run(c.Ctx(), "getent hosts "+name)
		if err != nil {
			c.Errorf("resolve %s on node1: %v", name, err)
		} else if err := topology.CheckResolve(out, labenv.GatewayIP); err != nil {
			c.Errorf("%s on node1 %v", name, err)
		}
		ips, err := topology.PoolIPs(labenv.MetalLBPool)
		if err != nil {
			c.Fatalf("%v", err)
		}
		// A missing probe tool fails here (exit 2) instead of reading as free,
		// and so does a probe that does not see the lab host's bridge.
		out, err = l.Node1.Run(c.Ctx(), topology.PoolProbeScript(ips))
		if err != nil {
			c.Fatalf("probe the MetalLB pool from node1: %v", err)
		}
		if err := topology.CheckPoolFree(labenv.MetalLBPool, out); err != nil {
			c.Errorf("node1: %v", err)
		}
	})
}

// p0WaitHost polls m's record on the lab Booty until ok accepts it.
func p0WaitHost(c *labtest.C, m labenv.Machine, timeout time.Duration, ok func(hardware.Host) error) hardware.Host {
	var h hardware.Host
	err := labenv.Eventually(c.Ctx(), timeout, p0Poll, func(ctx context.Context) error {
		got, err := infra.GetHost(ctx, m.MAC)
		if err != nil {
			return err
		}
		h = got
		return ok(h)
	})
	if err != nil {
		c.Fatalf("%s: %v (lab Booty log: journalctl -u %s)", m.Name, err, labenv.LabBootyUnit)
	}
	return h
}

// p0Get fetches url and returns the status and the first 4 KiB of the body.
func p0Get(c *labtest.C, url string) (int, string) {
	req, err := http.NewRequestWithContext(c.Ctx(), http.MethodGet, url, nil)
	if err != nil {
		c.Fatalf("%v", err)
	}
	resp, err := c.Lab().HTTP().Do(req)
	if err != nil {
		c.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, string(body)
}
