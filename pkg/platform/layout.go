package platform

import (
	"os"
	"path/filepath"
)

// Layout is where bootyctl installs host binaries and the node-health
// script.
type Layout struct {
	Name         string // "usr-local" or "var-lib"
	BinDir       string
	HealthScript string
}

// K0sBin is the k0s binary's path in l.
func (l Layout) K0sBin() string { return filepath.Join(l.BinDir, "k0s") }

// BootyBin is the booty server binary's path in l.
func (l Layout) BootyBin() string { return filepath.Join(l.BinDir, "booty") }

// BootyctlBin is bootyctl's path in l.
func (l Layout) BootyctlBin() string { return filepath.Join(l.BinDir, "bootyctl") }

var (
	// UsrLocal serves hosts with a writable /usr/local: Ubuntu, Debian,
	// Fedora, RHEL, and Fedora CoreOS through its /var/usrlocal symlink.
	UsrLocal = Layout{Name: "usr-local", BinDir: "/usr/local/bin", HealthScript: "/usr/local/lib/booty/node-health.sh"}
	// VarLib serves image-based hosts whose /usr/local is read-only,
	// such as Bluefin Server and Flatcar. Both directories sit inside
	// DefaultDataDir, and config.DeniedDataPathFor keeps them off /data/
	// and TFTP.
	VarLib = Layout{Name: "var-lib", BinDir: "/var/lib/booty/bin", HealthScript: "/var/lib/booty/libexec/node-health.sh"}
)

// DetectLayout returns VarLib when /usr/local/bin or /usr/local/lib/booty
// would land on a read-only filesystem, else UsrLocal. It looks only at
// mount flags, so it gives the same answer with or without root.
func DetectLayout() Layout { return detectLayout(OnReadOnlyFS) }

func detectLayout(readOnly func(dir string) bool) Layout {
	if readOnly(UsrLocal.BinDir) || readOnly(filepath.Dir(UsrLocal.HealthScript)) {
		return VarLib
	}
	return UsrLocal
}

// readOnlyMount is the mount check OnReadOnlyFS uses. Tests swap it.
var readOnlyMount = mountReadOnly

// OnReadOnlyFS reports whether dir, or else its nearest existing ancestor,
// is on a filesystem mounted read-only. It reports false when the mount
// cannot be inspected.
func OnReadOnlyFS(dir string) bool { return readOnlyMount(NearestExisting(dir)) }

// NearestExisting returns dir when it exists, else its closest ancestor
// that does. os.Stat follows symlinks, so a symlinked component counts as
// its target.
func NearestExisting(dir string) string {
	p := filepath.Clean(dir)
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}
