package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// StateShutOff is what `virsh domstate` prints for a stopped domain.
const StateShutOff = "shut off"

// shutdownPoll is how often Shutdown checks the domain state, and
// shutdownResend how often it repeats the ACPI request, which a guest that
// is still booting can miss.
var (
	shutdownPoll   = 2 * time.Second
	shutdownResend = 30 * time.Second
)

// virsh runs virsh against qemu:///system, which the user reaches through
// the libvirt group without sudo (spec §4.9).
func virsh(ctx context.Context, env labenv.Env, args ...string) (string, error) {
	return labenv.Output(env.Command(ctx, "virsh", append([]string{"-c", "qemu:///system"}, args...)...))
}

// checkName refuses any domain that is not a lab domain.
func checkName(name string) error {
	if !strings.HasPrefix(name, labenv.Prefix+"-") {
		return fmt.Errorf("%q is not a lab domain (%s-*)", name, labenv.Prefix)
	}
	return nil
}

// shortName is the machine name of a lab domain, e.g. "node1" for
// "booty-lab-node1".
func shortName(domain string) string {
	return strings.TrimPrefix(domain, labenv.Prefix+"-")
}

// Domains lists every defined lab domain, sorted.
func Domains(ctx context.Context, env labenv.Env) ([]string, error) {
	out, err := virsh(ctx, env, "list", "--all", "--name")
	if err != nil {
		return nil, err
	}
	var doms []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); checkName(l) == nil {
			doms = append(doms, l)
		}
	}
	slices.Sort(doms)
	return doms, nil
}

// exists reports whether the lab domain name is defined.
func exists(ctx context.Context, env labenv.Env, name string) (bool, error) {
	doms, err := Domains(ctx, env)
	return slices.Contains(doms, name), err
}

// CreateDisks creates m's qcow2 root disk (RootGiB, an overlay on baseImage
// when that is set) and its spare disks under State.VMDir. Disks that
// already exist are kept, so `lab up` never wipes an installed node;
// `lab down` removes them.
func CreateDisks(ctx context.Context, env labenv.Env, m labenv.Machine, baseImage string) error {
	if err := os.MkdirAll(env.State.VMDir(m.Name), 0o755); err != nil {
		return err
	}
	root := []string{"create", "-q", "-f", "qcow2"}
	if baseImage != "" {
		root = append(root, "-F", "qcow2", "-b", baseImage)
	}
	if err := createDisk(ctx, env, RootDisk(env.State, m), m.RootGiB, root); err != nil {
		return err
	}
	for _, s := range m.Spares {
		if err := createDisk(ctx, env, SpareDisk(env.State, m, s), s.GiB, []string{"create", "-q", "-f", "qcow2"}); err != nil {
			return err
		}
	}
	return nil
}

func createDisk(ctx context.Context, env labenv.Env, path string, gib int, args []string) error {
	if _, err := os.Stat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err := labenv.Output(env.Command(ctx, "qemu-img", append(args, path, fmt.Sprintf("%dG", gib))...))
	return err
}

// ensureNVRAM copies the OVMF variable template to NVRAM(m) unless it
// exists. libvirt would otherwise create it as root.
func ensureNVRAM(st labenv.State, m labenv.Machine) error {
	dst := NVRAM(st, m)
	if _, err := os.Stat(dst); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, vars := firmware(m)
	data, err := os.ReadFile(vars)
	if err != nil {
		return err
	}
	return labenv.WriteFileAtomic(dst, data, 0o644)
}

// defineXML defines (or redefines) a domain from doc.
func defineXML(ctx context.Context, env labenv.Env, dir, doc string) error {
	f, err := os.CreateTemp(dir, ".domain-*.xml")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(doc); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = virsh(ctx, env, "define", f.Name())
	return err
}

// Define creates m's NVRAM and defines its domain from DomainXML. A domain
// that is already defined is left as it is, so `lab up` keeps the boot
// order SetBootDisk chose; `lab down` removes the domain.
func Define(ctx context.Context, env labenv.Env, m labenv.Machine) error {
	ok, err := exists(ctx, env, m.Domain())
	if err != nil || ok {
		return err
	}
	doc, err := DomainXML(m, env.State)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(env.State.VMDir(m.Name), 0o755); err != nil {
		return err
	}
	if err := ensureNVRAM(env.State, m); err != nil {
		return err
	}
	return defineXML(ctx, env, env.State.VMDir(m.Name), doc)
}

// SetBootDisk redefines one of labenv.Machines() with its root disk before
// the network. Call it once the install is confirmed; it takes effect at
// the next start.
func SetBootDisk(ctx context.Context, env labenv.Env, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	m, ok := labenv.MachineByName(shortName(name))
	if !ok {
		return fmt.Errorf("%s is not one of the lab machines", name)
	}
	doc, err := domainXML(m, env.State, true)
	if err != nil {
		return err
	}
	return defineXML(ctx, env, env.State.VMDir(m.Name), doc)
}

// DomainState returns `virsh domstate`, e.g. "running" or "shut off".
func DomainState(ctx context.Context, env labenv.Env, name string) (string, error) {
	if err := checkName(name); err != nil {
		return "", err
	}
	out, err := virsh(ctx, env, "domstate", name)
	return strings.TrimSpace(out), err
}

// Start starts the domain unless it is already running.
func Start(ctx context.Context, env labenv.Env, name string) error {
	state, err := DomainState(ctx, env, name)
	if err != nil || state == "running" {
		return err
	}
	_, err = virsh(ctx, env, "start", name)
	return err
}

// Shutdown asks the guest to power off (ACPI, repeated every 30s) and
// waits until the domain is shut off. On timeout it returns an error and
// leaves the domain running; it never destroys it.
func Shutdown(ctx context.Context, env labenv.Env, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var sent time.Time
	for {
		state, err := DomainState(ctx, env, name)
		if err != nil {
			return err
		}
		if state == StateShutOff {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is still %s %s after the shutdown request; not destroying it", name, state, timeout)
		}
		if time.Since(sent) >= shutdownResend {
			if _, err := virsh(ctx, env, "shutdown", name); err != nil {
				// The guest may have powered off since domstate.
				if state, serr := DomainState(ctx, env, name); serr != nil || state != StateShutOff {
					return err
				}
				return nil
			}
			sent = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(shutdownPoll):
		}
	}
}

// Destroy powers the domain off at once. Only `lab down` and `lab smoke`
// use it, on VMs whose disks they are about to delete.
func Destroy(ctx context.Context, env labenv.Env, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	ok, err := exists(ctx, env, name)
	if err != nil || !ok {
		return err
	}
	state, err := DomainState(ctx, env, name)
	if err != nil || state == StateShutOff {
		return err
	}
	_, err = virsh(ctx, env, "destroy", name)
	return err
}

// Undefine removes a stopped lab domain together with its NVRAM (and, as
// libvirt does by default, its swtpm state). A domain that does not exist
// is fine; one that is not shut off is refused.
func Undefine(ctx context.Context, env labenv.Env, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	ok, err := exists(ctx, env, name)
	if err != nil || !ok {
		return err
	}
	state, err := DomainState(ctx, env, name)
	if err != nil {
		return err
	}
	if state != StateShutOff {
		return fmt.Errorf("%s is %s; shut it down first", name, state)
	}
	_, err = virsh(ctx, env, "undefine", "--nvram", name)
	return err
}

// RemoveDisks deletes the machine directory of a lab domain that is no
// longer defined.
func RemoveDisks(st labenv.State, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return os.RemoveAll(st.VMDir(shortName(name)))
}
