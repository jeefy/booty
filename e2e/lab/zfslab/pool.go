package zfslab

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// ByIDPrefix is how a lab spare disk appears under /dev/disk/by-id:
// ata-QEMU_HARDDISK_<serial> (labenv.Spare).
const ByIDPrefix = "ata-QEMU_HARDDISK_"

// ByIDDir is where the by-id links live.
const ByIDDir = "/dev/disk/by-id/"

// ByIDName is the by-id base name of the spare with serial.
func ByIDName(serial string) string { return ByIDPrefix + serial }

// ByIDPath is the full by-id path of the spare with serial.
func ByIDPath(serial string) string { return ByIDDir + ByIDName(serial) }

// PoolCreateCLI is the command Booty's pool preview renders for a new pool:
// relative devices resolved under /dev/disk/by-id (as resolveVdevs in
// pkg/zfs/service/preview.go:348-362 does), then plan.PoolCreate, quoted
// with plan.Quote.
func PoolCreateCLI(spec zfsv1.ZFSPoolSpec) (string, error) {
	vdevs := make([]zfsv1.Vdev, len(spec.Vdevs))
	for i, v := range spec.Vdevs {
		v.Devices = slices.Clone(v.Devices)
		for j, d := range v.Devices {
			if !filepath.IsAbs(d) {
				v.Devices[j] = ByIDDir + d
			}
		}
		vdevs[i] = v
	}
	step, err := plan.PoolCreate(spec, vdevs)
	if err != nil {
		return "", err
	}
	return plan.Quote(step.Argv), nil
}

// LeafBySerial finds the leaf vdev of the spare with serial under root. ZFS
// partitions whole disks, so the leaf may be the -partN link.
func LeafBySerial(root zexec.Vdev, serial string) (zexec.Vdev, bool) {
	want := ByIDName(serial)
	for _, l := range root.Leaves() {
		for _, n := range []string{l.Name, path.Base(l.Path)} {
			if n == want || strings.HasPrefix(n, want+"-part") {
				return l, true
			}
		}
	}
	return zexec.Vdev{}, false
}

// VdevGUID formats a vdev GUID the way zpool accepts it on the command
// line. GUIDs are unsigned 64-bit; zexec.Num keeps the bits in an int64.
func VdevGUID(v zexec.Vdev) string { return strconv.FormatUint(uint64(v.GUID.V), 10) }

// Runner adapts a remote shell (labenv.Remote.Run) to zexec.Runner, so the
// zexec parsers run against a lab node: Runner(l.Node1.Run).
type Runner func(ctx context.Context, script string) (string, error)

// Run implements zexec.Runner.
func (r Runner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := r(ctx, labenv.ShellQuote(append([]string{name}, args...)...))
	return []byte(out), err
}
