package labenv

import (
	"fmt"
	"os"
	"path/filepath"
)

// State is the lab state directory. It holds disks, checkpoints, runs, keys
// and the CA, and is never inside the repo.
type State struct{ Root string }

// DefaultStateRoot is $LAB_STATE (made absolute) or /var/tmp/booty-lab.
func DefaultStateRoot() string {
	if v := os.Getenv("LAB_STATE"); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
		return v
	}
	return "/var/tmp/booty-lab"
}

// Path joins elem onto the state root.
func (s State) Path(elem ...string) string {
	return filepath.Join(append([]string{s.Root}, elem...)...)
}

// SSHKey is the lab's private key; the public key is SSHKey()+".pub".
func (s State) SSHKey() string { return s.Path("ssh", "id_ed25519") }

// KnownHosts is the lab's own known_hosts file.
func (s State) KnownHosts() string { return s.Path("ssh", "known_hosts") }

// CADir holds the lab CA (ca.crt, ca.key) and the registry certificate.
func (s State) CADir() string { return s.Path("ca") }

// BinDir holds the binaries built for the run.
func (s State) BinDir() string { return s.Path("bin") }

// BootyDataDir is the lab Booty's --dataDir.
func (s State) BootyDataDir() string { return s.Path("booty-data") }

// VMDir holds one machine's disks, NVRAM and TPM state.
func (s State) VMDir(name string) string { return s.Path("vms", name) }

// CheckpointDir holds the end-of-phase checkpoint for phase.
func (s State) CheckpointDir(phase int) string {
	return s.Path("checkpoints", fmt.Sprintf("phase%d", phase))
}

// RunsDir holds one directory per run.
func (s State) RunsDir() string { return s.Path("runs") }

// CacheDir is $XDG_CACHE_HOME/booty-lab or ~/.cache/booty-lab. It holds the
// Bluefin release cache and survives `lab down`.
func (s State) CacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, Prefix)
	}
	return s.Path("cache")
}

// EnsureLayout creates the state directories: ssh and ca with mode 0700,
// the rest with 0755.
func (s State) EnsureLayout() error {
	dirs := []struct {
		path string
		mode os.FileMode
	}{
		{s.Root, 0o755},
		{s.Path("ssh"), 0o700},
		{s.CADir(), 0o700},
		{s.BinDir(), 0o755},
		{s.BootyDataDir(), 0o755},
		{s.Path("vms"), 0o755},
		{s.Path("checkpoints"), 0o755},
		{s.RunsDir(), 0o755},
		{s.CacheDir(), 0o755},
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return err
		}
		if d.mode == 0o700 {
			if err := os.Chmod(d.path, d.mode); err != nil {
				return err
			}
		}
	}
	return nil
}
