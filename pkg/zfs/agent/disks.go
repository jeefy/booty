package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ByIDDir is where udev keeps the stable disk links.
const ByIDDir = "/dev/disk/by-id"

// Disk is one whole disk found under /dev/disk/by-id.
type Disk struct {
	// ByID is the preferred /dev/disk/by-id path.
	ByID string
	// Aliases are every by-id path of the disk, ByID included.
	Aliases []string
	// Kernel is the kernel name (sda, nvme0n1).
	Kernel string
	// Bus is what sysfs tells: usb, nvme, sata, or "" when unknown (the
	// agent then falls back to smartctl's protocol).
	Bus string
	// SizeBytes from sysfs (0 when unreadable).
	SizeBytes int64
}

// Host reads the host's /dev and /sys under Root ("/" or, in the agent's
// pod, /proc/1/root). Paths it returns are host paths, without Root.
type Host struct {
	Root string
}

func (h Host) p(path string) string { return filepath.Join(h.Root, path) }

var partSuffix = regexp.MustCompile(`-part\d+$`)

// skipped by-id prefixes: device-mapper, md and LVM aliases are not disks.
var skipPrefixes = []string{"dm-", "md-", "lvm-", "lvm-pv-"}

// skipped kernel names: loop devices, zvols, optical drives, dm/md.
var skipKernel = regexp.MustCompile(`^(loop|zd|sr|dm-|md|ram|nbd)`)

// Disks lists the whole disks under /dev/disk/by-id, one entry per kernel
// device, sorted by ByID.
func (h Host) Disks() ([]Disk, error) {
	entries, err := os.ReadDir(h.p(ByIDDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	byKernel := map[string]*Disk{}
	for _, e := range entries {
		name := e.Name()
		if partSuffix.MatchString(name) || hasAnyPrefix(name, skipPrefixes) {
			continue
		}
		kernel, err := h.kernelName(filepath.Join(ByIDDir, name))
		if err != nil || kernel == "" || skipKernel.MatchString(kernel) || h.isPartition(kernel) {
			continue
		}
		d := byKernel[kernel]
		if d == nil {
			d = &Disk{Kernel: kernel}
			byKernel[kernel] = d
		}
		d.Aliases = append(d.Aliases, filepath.Join(ByIDDir, name))
	}
	out := make([]Disk, 0, len(byKernel))
	for _, d := range byKernel {
		sort.Slice(d.Aliases, func(i, j int) bool { return idRank(d.Aliases[i], d.Aliases[j]) })
		d.ByID = d.Aliases[0]
		sort.Strings(d.Aliases)
		d.Bus = h.bus(d.Kernel)
		d.SizeBytes = h.sizeBytes(d.Kernel)
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ByID < out[j].ByID })
	return out, nil
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// idRank orders by-id names: the model_serial style names people recognise
// first, then WWNs, then EUIs and other opaque ids; ties go to the shorter,
// then lexically smaller name.
func idRank(a, b string) bool {
	ra, rb := rankOf(filepath.Base(a)), rankOf(filepath.Base(b))
	if ra != rb {
		return ra < rb
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func rankOf(name string) int {
	switch {
	case strings.HasPrefix(name, "nvme-eui."), strings.HasPrefix(name, "nvme-nvme."):
		return 3
	case strings.HasPrefix(name, "nvme-"), strings.HasPrefix(name, "ata-"):
		return 0
	case strings.HasPrefix(name, "usb-"), strings.HasPrefix(name, "scsi-S"), strings.HasPrefix(name, "virtio-"):
		return 1
	case strings.HasPrefix(name, "wwn-"):
		return 2
	default:
		return 4
	}
}

// kernelName resolves a host device path (/dev/disk/by-id/..., /dev/sda1)
// to its kernel name.
func (h Host) kernelName(devPath string) (string, error) {
	real, err := h.resolve(devPath)
	if err != nil {
		return "", err
	}
	return filepath.Base(real), nil
}

// resolve follows symlinks in the last path element of a host path and
// returns the host path it ends at. filepath.EvalSymlinks cannot be used:
// with Root=/proc/1/root it would follow that magic link to the
// container's own "/".
func (h Host) resolve(hostPath string) (string, error) {
	p := filepath.Clean(hostPath)
	for range 40 {
		fi, err := os.Lstat(h.p(p))
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return p, nil
		}
		t, err := os.Readlink(h.p(p))
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(t) {
			p = filepath.Clean(t)
		} else {
			p = filepath.Clean(filepath.Join(filepath.Dir(p), t))
		}
	}
	return "", errors.New("too many levels of symbolic links: " + hostPath)
}

func (h Host) isPartition(kernel string) bool {
	_, err := os.Stat(h.p(filepath.Join("/sys/class/block", kernel, "partition")))
	return err == nil
}

// parentDisk maps a partition's kernel name to its disk (sda1 -> sda);
// whole disks map to themselves.
func (h Host) parentDisk(kernel string) string {
	if !h.isPartition(kernel) {
		return kernel
	}
	real, err := h.resolve(filepath.Join("/sys/class/block", kernel))
	if err != nil {
		return kernel
	}
	return filepath.Base(filepath.Dir(real))
}

// DiskOf resolves a vdev path from zpool status (a by-id link, a /dev node,
// a partition of either) to the kernel name of its whole disk. ok is false
// for file vdevs and paths that do not resolve.
func (h Host) DiskOf(path string) (string, bool) {
	if !strings.HasPrefix(path, "/dev/") {
		return "", false
	}
	k, err := h.kernelName(path)
	if err != nil {
		return "", false
	}
	return h.parentDisk(k), true
}

// bus reads the sysfs device path: anything under a USB controller is usb
// (whatever bridge protocol smartctl sees), nvme* is nvme, an ata port is
// sata.
func (h Host) bus(kernel string) string {
	real, err := h.resolve(filepath.Join("/sys/class/block", kernel))
	if err != nil {
		real = ""
	}
	switch {
	case strings.Contains(real, "/usb"):
		return "usb"
	case strings.HasPrefix(kernel, "nvme"):
		return "nvme"
	case strings.Contains(real, "/ata"):
		return "sata"
	}
	return ""
}

func (h Host) sizeBytes(kernel string) int64 {
	b, err := os.ReadFile(h.p(filepath.Join("/sys/class/block", kernel, "size")))
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n * 512
}
