package vm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// poolDevDir holds the disk links the lab's pools are built from and
// imported from (zfslab.ByIDDir).
const poolDevDir = "/dev/disk/by-id/"

// bootUnfinished is the line importPoolsScript prints, before any pool
// name, when the node's boot had not ended when the wait gave up. A pool
// name starts with a letter, so no pool name can be this line.
const bootUnfinished = "+boot-unfinished"

// importPoolsScript waits, up to 10 minutes, for the end of the boot, then
// imports every ZFS pool the node's disks hold that is not imported, by
// name from poolDevDir, and prints the name of each pool it imported.
//
// sshd answers before the boot is over, and zfs-import-cache.service can
// start after it. After checkpoint phase 3, node1's boot import started
// 50ms after the lab's session opened, while the lab's listing and import
// of tank were under way; it found tank already imported and failed.
// After checkpoint 4 the lab's listing ran before the ZFS module had
// loaded and found nothing to import. The wait (`systemctl
// is-system-running --wait`, as infra's settle script waits) lets the
// boot load ZFS and run its own import first, so a pool the lab imports
// is one the boot did not.
//
// The wait's status is not checked: a boot that ended degraded still gets
// its pools imported. When the wait gives up (timeout exits 124), the
// script prints bootUnfinished and imports anyway, so ImportPools can say
// that the boot had not ended rather than blame the boot's import.
//
// `zpool import -d DIR` without a name only lists the importable pools,
// and exits 1 when there are none, so its status is not checked either. A
// failed import fails the script.
const importPoolsScript = `timeout 600 systemctl is-system-running --wait >/dev/null
[ $? -eq 124 ] && echo ` + bootUnfinished + `
for p in $(zpool import -d ` + poolDevDir + ` 2>/dev/null | sed -n 's/^ *pool: //p'); do
	zpool import -d ` + poolDevDir + ` "$p" || exit
	echo "$p"
done`

// ImportPools imports, on each lab node in man.Running, the ZFS pools its
// disks hold that are not imported once the node's boot is over, and
// returns one report note per pool it imported, plus one per node whose
// boot had not ended after 10 minutes. WaitBooted calls it once SSH
// answers and before WaitReady, whenever a checkpoint has started the VMs
// again. The nodes' waits run one after another and count against
// WaitBooted's deadline.
//
// A node imports its pools at boot through zfs-import-cache.service, which
// Booty's Ignition config enables on hosts with the zfs extension (Z15). A
// checkpoint shuts the VMs down and boots them again, so a node whose boot
// import failed, or whose disk an older Booty installed, would leave the
// next phase without node1's tank or node2's backup. This imports them and
// notes it; a run from a fresh install imports nothing.
// phase3/reboot-pool-imported imports tank from the host the same way when
// it finds tank not imported.
func ImportPools(ctx context.Context, env labenv.Env, man Manifest) ([]string, error) {
	var notes []string
	for _, d := range man.Running {
		m, ok := labenv.MachineByName(shortName(d))
		if !ok || m.Kind != labenv.KindNode {
			continue
		}
		out, err := env.Remote(m).Run(ctx, importPoolsScript)
		if err != nil {
			return notes, fmt.Errorf("%s: import ZFS pools: %w", d, err)
		}
		fields := strings.Fields(out)
		unfinished := slices.Contains(fields, bootUnfinished)
		if unfinished {
			notes = append(notes, fmt.Sprintf("%s had not finished booting 10 minutes after SSH answered after checkpoint phase %d, so the lab stopped waiting for its boot import (zfs-import-cache.service)",
				m.Name, man.Phase))
		}
		for _, p := range fields {
			switch {
			case p == bootUnfinished:
			case unfinished:
				notes = append(notes, fmt.Sprintf("%s had ZFS pool %s not imported while it was still booting after checkpoint phase %d, so the lab imported it from the host: zpool import -d %s %s",
					m.Name, p, man.Phase, poolDevDir, p))
			default:
				notes = append(notes, fmt.Sprintf("%s did not import ZFS pool %s when it booted after checkpoint phase %d (Z15: its boot import failed or was never enabled), so the lab imported it from the host: zpool import -d %s %s",
					m.Name, p, man.Phase, poolDevDir, p))
			}
		}
	}
	return notes, nil
}
