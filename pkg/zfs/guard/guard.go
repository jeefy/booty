// Package guard holds the ZFS guardrails shared by booty-zfs-agent (before
// it runs a ZFSJob or creates/expands a pool) and Booty's
// /api/zfs/preview. Every check is a pure function of the request and
// Facts observed on the node; a Block finding stops the operation, a Warn
// finding is reported alongside the rendered CLI.
package guard

import (
	"fmt"
	"path/filepath"
	"strings"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// Severity of a finding.
type Severity string

// Severities.
const (
	Block Severity = "Block"
	Warn  Severity = "Warn"
)

// Finding codes.
const (
	CodeDeviceInPool       = "DeviceInPool"
	CodeSMR                = "SMRDevice"
	CodeUSB                = "USBDevice"
	CodeAshift             = "Ashift"
	CodeNonRedundant       = "NonRedundantVdev"
	CodeNoRedundancy       = "NoRedundancy"
	CodeCapacity           = "PoolNearlyFull"
	CodeDedupRAM           = "DedupRAM"
	CodeConfirm            = "ConfirmationRequired"
	CodeDuplicateDevice    = "DuplicateDevice"
	CodeInvalidVdev        = "InvalidVdev"
	CapacityThresholdRatio = 0.8
)

// Finding is one guardrail result.
type Finding struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
}

// Findings is a list of findings.
type Findings []Finding

// Blocked reports whether any finding blocks the operation.
func (fs Findings) Blocked() bool {
	for _, f := range fs {
		if f.Severity == Block {
			return true
		}
	}
	return false
}

// Of returns the findings of severity s.
func (fs Findings) Of(s Severity) Findings {
	var out Findings
	for _, f := range fs {
		if f.Severity == s {
			out = append(out, f)
		}
	}
	return out
}

// String joins the messages ("" without findings).
func (fs Findings) String() string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = string(f.Severity) + " " + f.Code + ": " + f.Message
	}
	return strings.Join(parts, "; ")
}

// Device is what is known about one block device.
type Device struct {
	// Path is the /dev/disk/by-id path (or a file path for file vdevs).
	Path      string
	Bus       string
	SMR       bool
	SizeBytes int64
	// Pool is the imported pool the device belongs to ("" if none).
	Pool string
}

// Pool is what is known about one imported pool.
type Pool struct {
	Name       string
	SizeBytes  int64
	AllocBytes int64
}

// Facts is the node state the checks run against.
type Facts struct {
	// Devices are keyed by every path the device is known by.
	Devices map[string]Device
	Pools   map[string]Pool
	// MemTotalBytes is the node's RAM (0: unknown).
	MemTotalBytes int64
}

// Device looks a path up, also by its base name (a ZFSBlockDevice spec
// may name by-id paths, pool members show up as -partN).
func (f Facts) Device(path string) (Device, bool) {
	if d, ok := f.Devices[path]; ok {
		return d, true
	}
	d, ok := f.Devices[filepath.Base(path)]
	return d, ok
}

// Devices checks devices about to be written by ZFS (pool create, add,
// replace, attach): membership in another pool blocks, SMR and USB warn.
func Devices(paths []string, f Facts) Findings {
	var out Findings
	seen := map[string]bool{}
	for _, p := range paths {
		if seen[p] {
			out = append(out, Finding{Block, CodeDuplicateDevice, p + " is listed more than once"})
			continue
		}
		seen[p] = true
		d, ok := f.Device(p)
		if !ok {
			continue
		}
		if d.Pool != "" {
			out = append(out, Finding{Block, CodeDeviceInPool, fmt.Sprintf("%s already belongs to pool %s", p, d.Pool)})
		}
		if d.SMR {
			out = append(out, Finding{Warn, CodeSMR, p + " is an SMR disk; resilvers and RAIDZ rebuilds on SMR are very slow and may time out"})
		}
		if strings.EqualFold(d.Bus, "usb") {
			out = append(out, Finding{Warn, CodeUSB, p + " is attached over USB; bridges drop out under load and often hide SMART"})
		}
	}
	return out
}

// Ashift warns about an unset ashift (ZFS trusts the reported sector
// size, which 512e disks misreport) and anything below 4K sectors.
func Ashift(ashift *int32) Findings {
	switch {
	case ashift == nil:
		return Findings{{Warn, CodeAshift, "ashift is not set; ZFS will trust the disks' reported sector size (set 12 for 4K disks, 13 for most SSDs)"}}
	case *ashift < 12:
		return Findings{{Warn, CodeAshift, fmt.Sprintf("ashift=%d is below 4K sectors; it cannot be changed after the vdev is created", *ashift)}}
	}
	return nil
}

// Vdevs checks a vdev layout: a special or dedup vdev without redundancy
// takes the whole pool with it, so it blocks; data without redundancy
// warns.
func Vdevs(vdevs []zfsv1.Vdev) Findings {
	var out Findings
	for i, v := range vdevs {
		class := v.Class
		if class == "" {
			class = "data"
		}
		layout := v.Layout
		if layout == "" {
			layout = "stripe"
		}
		if len(v.Devices) == 0 {
			out = append(out, Finding{Block, CodeInvalidVdev, fmt.Sprintf("vdev %d has no devices", i)})
			continue
		}
		redundant := layout != "stripe" && !(layout == "mirror" && len(v.Devices) < 2)
		if layout == "mirror" && len(v.Devices) < 2 {
			out = append(out, Finding{Block, CodeInvalidVdev, fmt.Sprintf("vdev %d: a mirror needs at least 2 devices", i)})
		}
		switch class {
		case "special", "dedup":
			if !redundant {
				out = append(out, Finding{Block, CodeNonRedundant, fmt.Sprintf("%s vdev %d has no redundancy; losing it loses the whole pool (use a mirror)", class, i)})
			}
		case "data":
			if !redundant {
				out = append(out, Finding{Warn, CodeNoRedundancy, fmt.Sprintf("data vdev %d has no redundancy; any disk failure loses the pool", i)})
			}
		}
	}
	return out
}

// Capacity warns when pool is more than 80% allocated.
func Capacity(p Pool) Findings {
	if p.SizeBytes <= 0 {
		return nil
	}
	r := float64(p.AllocBytes) / float64(p.SizeBytes)
	if r > CapacityThresholdRatio {
		return Findings{{Warn, CodeCapacity, fmt.Sprintf("pool %s is %.0f%% full; ZFS slows down sharply above 80%%", p.Name, r*100)}}
	}
	return nil
}

// ddtEntryBytes is the in-core size of one dedup table entry, and
// avgBlockBytes the block size the estimate assumes (128K recordsize).
const (
	ddtEntryBytes = 320
	avgBlockBytes = 128 << 10
)

// DedupRAM warns when the dedup table of a fully-deduplicated pool of
// poolBytes would not fit in a quarter of the node's RAM and no
// dedup_table_quota bounds it.
func DedupRAM(poolBytes, memBytes int64, quota string) Findings {
	if poolBytes <= 0 || memBytes <= 0 || (quota != "" && quota != "none") {
		return nil
	}
	ddt := poolBytes / avgBlockBytes * ddtEntryBytes
	if ddt > memBytes/4 {
		return Findings{{Warn, CodeDedupRAM, fmt.Sprintf("a full dedup table for %s would need ~%s of RAM (node has %s); set fastDedup.quota or avoid dedup", human(poolBytes), human(ddt), human(memBytes))}}
	}
	return nil
}

// Confirm blocks a destructive operation unless confirm equals target.
func Confirm(destructive bool, confirm, target string) Findings {
	if destructive && confirm != target {
		return Findings{{Block, CodeConfirm, fmt.Sprintf("destructive action: set spec.confirm to %q to proceed", target)}}
	}
	return nil
}

// PoolCreate runs every check for creating a pool from spec, whose vdev
// devices are already resolved to paths in devices (same order).
func PoolCreate(spec zfsv1.ZFSPoolSpec, devices []string, f Facts) Findings {
	out := Vdevs(spec.Vdevs)
	out = append(out, Ashift(spec.Ashift)...)
	out = append(out, Devices(devices, f)...)
	out = append(out, dedup(spec, devices, f)...)
	return out
}

// PoolExpand checks adding vdevs (devices resolved, in order) to pool.
func PoolExpand(spec zfsv1.ZFSPoolSpec, vdevs []zfsv1.Vdev, devices []string, f Facts) Findings {
	out := Vdevs(vdevs)
	out = append(out, Devices(devices, f)...)
	if p, ok := f.Pools[spec.PoolName]; ok {
		out = append(out, Capacity(p)...)
	}
	return out
}

func dedup(spec zfsv1.ZFSPoolSpec, devices []string, f Facts) Findings {
	if spec.FastDedup == nil || !spec.FastDedup.Enabled {
		return nil
	}
	var total int64
	for _, p := range devices {
		if d, ok := f.Device(p); ok {
			total += d.SizeBytes
		}
	}
	return DedupRAM(total, f.MemTotalBytes, spec.FastDedup.Quota)
}

func human(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%dB", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
