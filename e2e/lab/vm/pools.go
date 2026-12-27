package vm

import (
	"context"
	"fmt"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// poolDevDir holds the disk links the lab's pools are built from and
// imported from (zfslab.ByIDDir).
const poolDevDir = "/dev/disk/by-id/"

// importPoolsScript imports every ZFS pool the node's disks hold that is
// not imported, by name from poolDevDir, and prints the name of each pool
// it imported. `zpool import -d DIR` without a name only lists the
// importable pools, and exits 1 when there are none, so its status is not
// checked. A failed import fails the script.
const importPoolsScript = `for p in $(zpool import -d ` + poolDevDir + ` 2>/dev/null | sed -n 's/^ *pool: //p'); do
	zpool import -d ` + poolDevDir + ` "$p" || exit
	echo "$p"
done`

// ImportPools imports, on each lab node in man.Running, the ZFS pools its
// disks hold that are not imported, and returns one report note per pool
// it imported. WaitBooted calls it once SSH answers and before WaitReady,
// whenever a checkpoint has started the VMs again.
//
// Nothing imports a pool when a node boots (Z15): Bluefin Server's
// zfs-import-scan.service is skipped once /etc/zfs/zpool.cache is not
// empty, and zfs-import-cache.service is disabled. A checkpoint shuts the
// VMs down and boots them again, so without this the next phase would find
// node1's tank and node2's backup gone, not as the last phase left them.
// phase3/reboot-pool-imported imports tank from the host the same way.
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
		for _, p := range strings.Fields(out) {
			notes = append(notes, fmt.Sprintf("%s did not import ZFS pool %s when it booted after checkpoint phase %d (Z15: nothing imports a pool at boot), so the lab imported it from the host: zpool import -d %s %s",
				m.Name, p, man.Phase, poolDevDir, p))
		}
	}
	return notes, nil
}
