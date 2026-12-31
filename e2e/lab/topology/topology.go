// Package topology holds the pure checks of phase 0: the host records the
// lab Booty keeps while node1 and node2 install, the installed host's 404,
// the zfs sysext fetch on the installed disk, the SATA spares, memory, the
// *.lab.booty.test wildcard and the free MetalLB pool.
package topology

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/hardware"
)

// MinNode1MemGiB is the memory checklist §0 asks of node1.
const MinNode1MemGiB = 8

// installedMsg is the body Booty answers an installed host's netboot with
// (pkg/server/bluefin.go bluefinBootHost).
const installedMsg = "host is installed; set doInstall to reinstall it"

// installClearedMsg is what Booty logs when it marks a Bluefin host
// installed, and installReportedTrigger the trigger it names when
// booty-install.service's success report did it (pkg/server/bluefin.go
// markBluefinInstalledIf, pkg/server/bluefin_installed.go
// bluefinInstallReport).
const (
	installClearedMsg      = "Cleared doInstall; Bluefin host now boots from disk"
	installReportedTrigger = "install reported success"
)

// NetbootDone accepts a host record once the UKI fetch of an install boot
// is recorded: netbootPlatform=efi and installServedAt set. The install's
// success report clears installServedAt when it marks the host installed,
// so an installed host that netbooted over EFI passes too: a poll after a
// fast install has missed the stamp, not the netboot.
func NetbootDone(h hardware.Host) error {
	if h.NetbootPlatform != hardware.PlatformEFI {
		return fmt.Errorf("netbootPlatform is %q, want %q", h.NetbootPlatform, hardware.PlatformEFI)
	}
	if h.InstallServedAt == "" && InstallDone(h) != nil {
		return fmt.Errorf("installServedAt is empty (doInstall=%t): Booty has not served the install boot", h.DoInstall)
	}
	return nil
}

// InstallDone accepts a host record that Booty marked installed:
// mode=installed and doInstall off. Under --doInstallClearOn=next-boot
// Booty sets them when booty-install.service reports that
// systemd-sysinstall wrote the disk, just before the host reboots into it
// (P9); the timing rule (the first netboot at least --installMinDuration
// after the install boot) is only the fallback for a lost report.
func InstallDone(h hardware.Host) error {
	if h.Mode != hardware.ModeInstalled || h.DoInstall {
		return fmt.Errorf("mode is %q and doInstall %t, want %q and false (installServedAt=%q)", h.Mode, h.DoInstall, hardware.ModeInstalled, h.InstallServedAt)
	}
	return nil
}

// CheckInstallReported accepts the lab Booty's journal (journalctl -o cat)
// when the last time it marked mac installed was on booty-install.service's
// success report (P9), not by the next-boot timing rule or any other
// trigger.
func CheckInstallReported(journal, mac string) error {
	var triggers []string
	for _, line := range strings.Split(journal, "\n") {
		if !strings.Contains(line, `msg="`+installClearedMsg+`"`) || !strings.Contains(line, " mac="+mac+" ") {
			continue
		}
		_, trigger, _ := strings.Cut(line, " trigger=")
		if rest, quoted := strings.CutPrefix(trigger, `"`); quoted {
			trigger, _, _ = strings.Cut(rest, `"`)
		} else {
			trigger, _, _ = strings.Cut(trigger, " ")
		}
		triggers = append(triggers, trigger)
	}
	switch {
	case len(triggers) == 0:
		return fmt.Errorf("the lab Booty logged no %q for %s", installClearedMsg, mac)
	case triggers[len(triggers)-1] == installReportedTrigger:
		return nil
	}
	return fmt.Errorf("P9: the lab Booty marked %s installed with trigger %q, want %q: booty-install.service's report did not count", mac, triggers, installReportedTrigger)
}

// PreviewURL is the netboot UKI URL of mac on the lab Booty at base, with
// ?preview=1 so the fetch records nothing (pkg/server/ignition.go isPreview).
func PreviewURL(base, mac string) string {
	return strings.TrimRight(base, "/") + "/bluefin/" + strings.ReplaceAll(mac, ":", "-") + "/bluefin-server-netboot.efi?preview=1"
}

// CheckInstalledAnswer accepts the 404 Booty sends an installed host, which
// makes the firmware boot the disk.
func CheckInstalledAnswer(status int, body string) error {
	if status != http.StatusNotFound || !strings.Contains(body, installedMsg) {
		return fmt.Errorf("netboot answer is %d %.200q, want 404 %q", status, body, installedMsg)
	}
	return nil
}

// SpareID is the /dev/disk/by-id name of a SATA spare.
func SpareID(s labenv.Spare) string { return "ata-QEMU_HARDDISK_" + s.Serial }

// HardwareScript prints MemTotal from /proc/meminfo, then one line per
// spare of m: "<id> missing", or "<id> present <bytes> <signatures>".
func HardwareScript(m labenv.Machine) string {
	ids := make([]string, 0, len(m.Spares))
	for _, s := range m.Spares {
		ids = append(ids, SpareID(s))
	}
	return "grep '^MemTotal:' /proc/meminfo\n" +
		"for id in " + strings.Join(ids, " ") + "; do\n" +
		"  p=/dev/disk/by-id/$id\n" +
		"  if [ -b \"$p\" ]; then\n" +
		"    echo \"$id present $(lsblk -bdno SIZE \"$p\") $(wipefs --noheadings \"$p\" | wc -l)\"\n" +
		"  else\n" +
		"    echo \"$id missing\"\n" +
		"  fi\n" +
		"done\n"
}

// HardwareProblems judges HardwareScript's output for m: every spare must
// exist with its configured size and no signature (checklist §0 wants blank
// disks), and node1 needs MinNode1MemGiB.
func HardwareProblems(m labenv.Machine, out string) []string {
	var p []string
	lines := map[string][]string{}
	memKiB := -1
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 3 && f[0] == "MemTotal:":
			memKiB, _ = strconv.Atoi(f[1])
		case len(f) >= 2:
			lines[f[0]] = f[1:]
		}
	}
	if memKiB < 0 {
		p = append(p, "no MemTotal in /proc/meminfo")
	} else if m.Name == labenv.Node1.Name && memKiB < MinNode1MemGiB<<20 {
		p = append(p, fmt.Sprintf("MemTotal is %d KiB, want at least %d GiB", memKiB, MinNode1MemGiB))
	}
	for _, s := range m.Spares {
		id := SpareID(s)
		f, ok := lines[id]
		switch {
		case !ok || f[0] == "missing":
			p = append(p, "/dev/disk/by-id/"+id+" is missing")
		case len(f) != 3 || f[0] != "present":
			p = append(p, fmt.Sprintf("%s: unexpected line %q", id, strings.Join(f, " ")))
		case f[1] != strconv.FormatInt(int64(s.GiB)<<30, 10):
			p = append(p, fmt.Sprintf("%s is %s bytes, want %d GiB", id, f[1], s.GiB))
		case f[2] != "0":
			p = append(p, fmt.Sprintf("%s is not blank: wipefs finds %s signatures", id, f[2]))
		}
	}
	return p
}

// PoolIPs lists the addresses of a MetalLB range "first-last".
func PoolIPs(pool string) ([]string, error) {
	first, last, ok := strings.Cut(pool, "-")
	if !ok {
		return nil, fmt.Errorf("pool %q is not first-last", pool)
	}
	a, err := netip.ParseAddr(first)
	if err != nil {
		return nil, err
	}
	b, err := netip.ParseAddr(last)
	if err != nil {
		return nil, err
	}
	if b.Less(a) {
		return nil, fmt.Errorf("pool %q ends before it starts", pool)
	}
	var ips []string
	for ip := a; ip.Compare(b) <= 0; ip = ip.Next() {
		ips = append(ips, ip.String())
	}
	return ips, nil
}

// PoolInUseScript prints every address of ips that a machine on node1's
// link claims. Bluefin Server has no ping, so it probes ARP: a TCP connect
// to port 9, cut off after 1 s, makes the kernel resolve the address, and
// the address is in use when its neighbour entry then has a link-layer
// address (REACHABLE, STALE, DELAY, PROBE or PERMANENT). The probes run in
// parallel. The script exits 2 when bash, ip or timeout is missing or
// `ip neigh` fails, so the check fails instead of reading the pool as free.
func PoolInUseScript(ips []string) string {
	return "for t in bash ip timeout; do\n" +
		"  command -v \"$t\" >/dev/null || { echo \"$t is not installed; cannot probe the pool\" >&2; exit 2; }\n" +
		"done\n" +
		"probe() {\n" +
		"  timeout 1 bash -c \"</dev/tcp/$1/9\" 2>/dev/null\n" +
		"  n=$(ip neigh show \"$1\") || exit 2\n" +
		"  case \" $n\" in\n" +
		"    *\" REACHABLE\"*|*\" STALE\"*|*\" DELAY\"*|*\" PROBE\"*|*\" PERMANENT\"*) echo \"$1\" ;;\n" +
		"  esac\n" +
		"}\n" +
		"pids=\n" +
		"for ip in " + strings.Join(ips, " ") + "; do\n" +
		"  probe \"$ip\" &\n" +
		"  pids=\"$pids $!\"\n" +
		"done\n" +
		"rc=0\n" +
		"for p in $pids; do\n" +
		"  wait \"$p\" || rc=2\n" +
		"done\n" +
		"exit $rc\n"
}

// PoolProbeScript is PoolInUseScript over labenv.HostIP, the lab host's
// bridge address, then ips. The lab host is up whenever phase 0 runs, so
// the probe must report it; CheckPoolFree judges the output.
func PoolProbeScript(ips []string) string {
	return PoolInUseScript(append([]string{labenv.HostIP}, ips...))
}

// CheckPoolFree judges PoolProbeScript's output for the MetalLB range
// pool. labenv.HostIP is the positive control: a probe that does not report
// the lab host's bridge would not report a machine in the pool either, so
// its silence about the pool proves nothing and the check fails. Every
// other address the probe reports is in use, which fails the check too.
func CheckPoolFree(pool, out string) error {
	seen, inUse := false, []string{}
	for _, ip := range strings.Fields(out) {
		if ip == labenv.HostIP {
			seen = true
			continue
		}
		inUse = append(inUse, ip)
	}
	var p []string
	if !seen {
		p = append(p, fmt.Sprintf("the ARP probe did not report %s, the lab host's bridge address, which is up: it would miss a machine in the pool too, so it cannot show that MetalLB pool %s is free", labenv.HostIP, pool))
	}
	if len(inUse) > 0 {
		p = append(p, fmt.Sprintf("MetalLB pool %s is not free: %s answer ARP", pool, strings.Join(inUse, " ")))
	}
	if len(p) > 0 {
		return errors.New(strings.Join(p, "; "))
	}
	return nil
}

// SysextFetchedScript waits up to 10 minutes, polling every 2 s, until
// booty-sysext-zfs.service is no longer activating, deactivating or
// reloading and dir, the node's /var/lib/extensions, holds a zfs_*.raw.
// Root SSH answers on the installed disk's first boot before that unit has
// fetched the zfs sysext, and powering the node off then would cut the
// fetch short. The unit is inactive before it starts and activating while
// it fetches or waits to retry (Restart=on-failure); the file check keeps
// a unit that has not started from passing. It exits 1 on timeout.
func SysextFetchedScript(dir string) string {
	raw := labenv.ShellQuote(dir) + "/zfs_*.raw"
	return "state=\n" +
		"for ((i = 0; i < 300; i++)); do\n" +
		"  state=$(systemctl show -P ActiveState booty-sysext-zfs.service)\n" +
		"  case \"$state\" in\n" +
		"    activating|deactivating|reloading) ;;\n" +
		"    *) if ls " + raw + " >/dev/null 2>&1; then exit 0; fi ;;\n" +
		"  esac\n" +
		"  sleep 2\n" +
		"done\n" +
		"echo \"booty-sysext-zfs.service did not fetch the zfs sysext within 10 minutes: ActiveState=$state; $(ls " + raw + " 2>&1)\" >&2\n" +
		"exit 1\n"
}

// CheckResolve accepts `getent hosts <name>` output whose first address is
// want.
func CheckResolve(out, want string) error {
	f := strings.Fields(out)
	if len(f) == 0 || f[0] != want {
		return fmt.Errorf("resolves to %q, want %s", strings.TrimSpace(out), want)
	}
	return nil
}
