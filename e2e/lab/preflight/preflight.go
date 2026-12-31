// Package preflight checks the workstation before every lab command and
// fails closed (spec §4.1).
package preflight

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Probes reads the host. DefaultProbes reads the real one; tests inject fakes.
type Probes struct {
	MemAvailable func() (uint64, error)
	FreeBytes    func(path string) (uint64, error)
	// Routes returns the host's IPv4 routes, from every routing table, except
	// default routes and routes on the lab's own bridge.
	Routes   func() ([]netip.Prefix, error)
	LookPath func(file string) (string, error)
	Stat     func(path string) (os.FileInfo, error)
	Sudo     func(ctx context.Context) error
	// VirshNetworks returns the names of libvirt networks other than the
	// lab's own whose addresses overlap labenv.SubnetCIDR. An error means
	// qemu:///system is unreachable.
	VirshNetworks func(ctx context.Context) ([]string, error)
}

// Default thresholds (spec §4.1).
const (
	DefaultMinMemBytes uint64 = 22 << 30
	// DefaultMinDiskBytes is the free space preflight, `up` (so
	// `run --fresh` too) and `smoke` need. A full fresh run uses about
	// 70 GiB of the state volume, and RunGuardMinDiskBytes must still be
	// free at its end, so the floor is that plus a margin.
	DefaultMinDiskBytes uint64 = 100 << 30
)

// Disk floors of `lab run` (spec §4.1 as amended on 2026-12-24).
const (
	// DefaultResumeMinDiskBytes is the free space `run --from N` needs. A
	// resumed run restores a checkpoint as reflink copies and grows the VM
	// disks from there, about 26-30 GB at peak with its own checkpoint, so
	// it needs less than a fresh run's DefaultMinDiskBytes.
	DefaultResumeMinDiskBytes uint64 = 40 << 30
	// RunGuardMinDiskBytes is the floor below which every run stops its
	// suite and tears the lab down, so the VM disks cannot fill the
	// host's volume.
	RunGuardMinDiskBytes uint64 = 15 << 30
)

// Options configures Run. Zero MinMemBytes or MinDiskBytes mean the defaults.
// CheckSubnetFree enables the route and libvirt-network overlap checks.
type Options struct {
	State           labenv.State
	MinMemBytes     uint64
	MinDiskBytes    uint64
	CheckSubnetFree bool
	Env             labenv.Env
}

// Result is the outcome of one check. Err is nil when it passed.
type Result struct {
	Name string
	Err  error
}

// requiredTools are the executables the harness runs on the workstation.
// npm builds Booty's web UI before the binaries are built. Playwright,
// cosign, promtool and the QR decoder run in containers.
var requiredTools = []string{
	"virsh", "virt-install", "qemu-img", "swtpm", "swtpm_setup", "podman", "nft",
	"go", "git", "npm", "ssh", "scp", "ssh-keygen", "sudo", "systemd-run",
}

// requiredFiles are KVM and the OVMF builds for both firmware variants.
var requiredFiles = []string{
	"/dev/kvm",
	labenv.OVMFCode, labenv.OVMFVars,
	labenv.OVMFCodeSecBoot, labenv.OVMFVarsSecBoot,
}

// Run runs every check and returns one Result per check, in a fixed order.
func Run(ctx context.Context, p Probes, o Options) []Result {
	if o.MinMemBytes == 0 {
		o.MinMemBytes = DefaultMinMemBytes
	}
	if o.MinDiskBytes == 0 {
		o.MinDiskBytes = DefaultMinDiskBytes
	}
	var rs []Result
	add := func(name string, err error) { rs = append(rs, Result{Name: name, Err: err}) }

	add("kube isolation", checkIsolation(o.Env.Environ(), p.Stat))
	add("memory", checkMemory(p, o.MinMemBytes))
	add("disk", checkDisk(p, o.State.Root, o.MinDiskBytes))
	for _, tool := range requiredTools {
		_, err := p.LookPath(tool)
		add("tool "+tool, err)
	}
	for _, f := range requiredFiles {
		add("file "+f, checkFile(p.Stat, f))
	}
	if err := p.Sudo(ctx); err != nil {
		add("sudo", fmt.Errorf("sudo -n failed (run `sudo -v` in this shell first): %w", err))
	} else {
		add("sudo", nil)
	}
	nets, netErr := p.VirshNetworks(ctx)
	add("libvirt", netErr)
	if o.CheckSubnetFree {
		add("subnet route", checkRoutes(p))
		if netErr == nil {
			var err error
			if len(nets) > 0 {
				err = fmt.Errorf("libvirt networks %s already use %s", strings.Join(nets, ", "), labenv.SubnetCIDR)
			}
			add("subnet libvirt network", err)
		}
	}
	return rs
}

// Err joins the failed checks as "<name>: <error>", or returns nil.
func Err(rs []Result) error {
	var errs []error
	for _, r := range rs {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Name, r.Err))
		}
	}
	return errors.Join(errs...)
}

// checkIsolation fails if a lab command could reach a production cluster or
// Booty: any BOOTY_* or KUBERNETES_* variable, a KUBECONFIG other than
// /dev/null, or no KUBECONFIG while $HOME/.kube/config exists. Values are
// never echoed.
func checkIsolation(environ []string, stat func(string) (os.FileInfo, error)) error {
	vars := map[string]string{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var errs []error
	for _, k := range keys {
		if strings.HasPrefix(k, "BOOTY_") || strings.HasPrefix(k, "KUBERNETES_") {
			errs = append(errs, fmt.Errorf("%s is set in the lab environment", k))
		}
	}
	switch kc := vars["KUBECONFIG"]; {
	case kc == os.DevNull:
	case kc != "":
		errs = append(errs, fmt.Errorf("KUBECONFIG=%s is visible to lab commands; it must be %s", kc, os.DevNull))
	case vars["HOME"] != "":
		p := filepath.Join(vars["HOME"], ".kube", "config")
		if _, err := stat(p); err == nil {
			errs = append(errs, fmt.Errorf("KUBECONFIG is empty, so kube clients would read %s", p))
		}
	}
	return errors.Join(errs...)
}

func inGiB(n uint64) float64 { return float64(n) / (1 << 30) }

func checkMemory(p Probes, minBytes uint64) error {
	avail, err := p.MemAvailable()
	if err != nil {
		return err
	}
	if avail < minBytes {
		return fmt.Errorf("MemAvailable is %.1f GiB, need %.1f GiB", inGiB(avail), inGiB(minBytes))
	}
	return nil
}

func checkDisk(p Probes, root string, minBytes uint64) error {
	free, err := p.FreeBytes(root)
	if err != nil {
		return err
	}
	if free < minBytes {
		return fmt.Errorf("%.1f GiB free for %s, need %.1f GiB", inGiB(free), root, inGiB(minBytes))
	}
	return nil
}

func checkFile(stat func(string) (os.FileInfo, error), path string) error {
	fi, err := stat(path)
	if errors.Is(err, fs.ErrNotExist) && strings.HasPrefix(path, "/usr/share/edk2/") {
		return fmt.Errorf("%w (install edk2-ovmf)", err)
	}
	if err != nil {
		return err
	}
	if path == "/dev/kvm" {
		if fi.Mode()&os.ModeCharDevice == 0 {
			return fmt.Errorf("%s is not a character device", path)
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

func checkRoutes(p Probes) error {
	routes, err := p.Routes()
	if err != nil {
		return err
	}
	lab := netip.MustParsePrefix(labenv.SubnetCIDR)
	var hits []string
	for _, r := range routes {
		if r.Bits() > 0 && r.Overlaps(lab) {
			hits = append(hits, r.String())
		}
	}
	if len(hits) > 0 {
		return fmt.Errorf("%s overlaps existing routes %s", labenv.SubnetCIDR, strings.Join(hits, ", "))
	}
	return nil
}
