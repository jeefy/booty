package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/platform"
)

// systemdUnitDir is where up and join write their systemd units.
const systemdUnitDir = "/etc/systemd/system"

// upDestinations lists the directories `bootyctl up` writes into.
func upDestinations(k0sBin, dataDir, cniName string) []string {
	dirs := []string{
		filepath.Dir(k0sBin),
		k0s.ConfigDir,
		k0s.ContainerdDropInDir,
		k0s.SysctlDir,
		k0s.PKIDir,
		k0s.ManifestsDir,
		filepath.Dir(platform.DefaultEnvFile),
		systemdUnitDir,
		dataDir,
	}
	if k0s.Custom(cniName) {
		dirs = append(dirs, filepath.Dir(cni.ScriptPath))
	}
	return dirs
}

// joinDestinations lists the directories `bootyctl join` writes into.
func joinDestinations(k0sBin string, l platform.Layout) []string {
	return []string{
		filepath.Dir(k0sBin),
		k0s.ConfigDir,
		k0s.ContainerdDropInDir,
		k0s.SysctlDir,
		systemdUnitDir,
		filepath.Dir(l.HealthScript),
	}
}

// checkWritable returns one error per directory that root could not create
// files in. The directory's nearest existing ancestor must be a directory
// that access(2) reports writable, and the entry just below that ancestor
// must not be a symlink that fails to resolve (dangling or looping), since
// os.MkdirAll cannot create through one. It changes nothing on the host,
// so it is safe to run before join spends its enrollment token.
// Directories are compared after filepath.Clean and reported once, in
// input order.
func checkWritable(dirs ...string) []string {
	var errs []string
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		dir := filepath.Clean(d)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		anc := platform.NearestExisting(dir)
		if fi, err := os.Stat(anc); err == nil && !fi.IsDir() {
			errs = append(errs, fmt.Sprintf("cannot create %s: %s is not a directory", dir, anc))
			continue
		}
		if link := unresolvedSymlink(anc, dir); link != "" {
			errs = append(errs, fmt.Sprintf("cannot create %s: %s is a symlink that does not resolve to a directory", dir, link))
			continue
		}
		if err := probeWritableDir(anc); err != nil {
			errs = append(errs, fmt.Sprintf("cannot write %s: %s: %v", dir, anc, err))
		}
	}
	return errs
}

// unresolvedSymlink returns the path of the entry just below anc on the way
// to dir when that entry is a symlink, or "" otherwise. anc is dir's
// nearest existing ancestor, so os.Stat already failed on the entry; a
// symlink there is dangling or loops.
func unresolvedSymlink(anc, dir string) string {
	if anc == dir {
		return ""
	}
	rel, err := filepath.Rel(anc, dir)
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	entry := filepath.Join(anc, first)
	if fi, err := os.Lstat(entry); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return entry
	}
	return ""
}

// binFlag is a binary's path and the flag that sets it.
type binFlag struct{ flag, path string }

// execLabelErrors returns one error per binary whose cleaned path is under
// /var/lib while the SELinux enforce file at enforcePath reads 1. SELinux
// labels /var/lib var_lib_t, and systemd cannot execute such a file. Each
// error names the flag that sets that binary and suggests the same file
// name in the usr-local layout's bin directory, /usr/local/bin. A missing
// or unreadable enforce file means SELinux is not enforcing.
func execLabelErrors(enforcePath string, bins ...binFlag) []string {
	data, err := os.ReadFile(enforcePath)
	if err != nil || strings.TrimSpace(string(data)) != "1" {
		return nil
	}
	var errs []string
	for _, b := range bins {
		p := filepath.Clean(b.path)
		if strings.HasPrefix(p, "/var/lib/") {
			example := filepath.Join(platform.UsrLocal.BinDir, filepath.Base(p))
			errs = append(errs, fmt.Sprintf("%s is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass %s with a bin_t path such as %s.", p, b.flag, example))
		}
	}
	return errs
}

// selinuxEnforceFile reads "1" while SELinux is enforcing.
const selinuxEnforceFile = "/sys/fs/selinux/enforce"

// Host probes behind up and join. Tests swap them. zfsHostRoot is the
// root detectZFS looks under.
var (
	preflightHost      = runPreflight
	checkDestinations  = checkWritable
	hostLayout         = platform.DetectLayout
	selinuxEnforcePath = selinuxEnforceFile
	zfsHostRoot        = "/"
)

// Help text for the binary path flags, naming both layouts' defaults.
var (
	k0sBinUsage = fmt.Sprintf("Destination for the k0s binary (default %s, or %s when /usr/local is read-only)",
		platform.UsrLocal.K0sBin(), platform.VarLib.K0sBin())
	bootyBinUsage = fmt.Sprintf("Path to the booty server binary (default %s, or %s when /usr/local is read-only)",
		platform.UsrLocal.BootyBin(), platform.VarLib.BootyBin())
)

// layoutLine reports the install layout up and join picked.
func layoutLine(l platform.Layout) string {
	if l == platform.VarLib {
		return fmt.Sprintf("Install layout: %s (%s; /usr is read-only)", l.Name, l.BinDir)
	}
	return fmt.Sprintf("Install layout: %s (%s)", l.Name, l.BinDir)
}
