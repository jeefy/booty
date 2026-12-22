//go:build linux

package platform

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOnReadOnlyFS(t *testing.T) {
	dir := t.TempDir()
	if OnReadOnlyFS(dir) {
		t.Errorf("OnReadOnlyFS(%s) = true for a writable temp dir", dir)
	}
	if OnReadOnlyFS(filepath.Join(dir, "missing", "child")) {
		t.Errorf("OnReadOnlyFS on a missing child of a writable dir = true")
	}
}

func TestMountReadOnlyStatfsError(t *testing.T) {
	if mountReadOnly(filepath.Join(t.TempDir(), "missing")) {
		t.Error("mountReadOnly must report false when statfs fails")
	}
}

// TestOnReadOnlyFSOnReadOnlyMount runs the real mount check against a
// read-only mount on this host, such as / on a composefs host or /sys in
// an unprivileged container.
func TestOnReadOnlyFSOnReadOnlyMount(t *testing.T) {
	mnt := readOnlyMountPoint(t)
	if mnt == "" {
		t.Skip("no read-only mount visible in /proc/self/mountinfo (or statx lacks STATX_MNT_ID); the positive case needs one")
	}
	t.Logf("checking the read-only mount at %s", mnt)
	if !mountReadOnly(mnt) {
		t.Errorf("mountReadOnly(%s) = false for a mount whose options include ro", mnt)
	}
	missing := filepath.Join(mnt, "booty-test-missing", "child")
	if !OnReadOnlyFS(missing) {
		t.Errorf("OnReadOnlyFS(%s) = false under the read-only mount %s", missing, mnt)
	}
}

// readOnlyMountPoint returns the mount point of a directory mount whose
// per-mount options include ro, or "" when there is none. It skips mounts
// another mount hides by checking that statx on the mount point reports
// the same mount ID. AT_NO_AUTOMOUNT keeps the scan from triggering an
// automount.
func readOnlyMountPoint(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Skipf("read mountinfo: %v", err)
	}
	for line := range strings.Lines(string(data)) {
		// Fields: mount ID, parent ID, major:minor, root, mount point,
		// per-mount options; see proc_pid_mountinfo(5). Mount points
		// with octal escapes (spaces and the like) are skipped.
		f := strings.Fields(line)
		if len(f) < 6 || strings.Contains(f[4], `\`) || !slices.Contains(strings.Split(f[5], ","), "ro") {
			continue
		}
		id, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		var st unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, f[4], unix.AT_NO_AUTOMOUNT, unix.STATX_TYPE|unix.STATX_MNT_ID, &st); err != nil {
			continue
		}
		if st.Mask&unix.STATX_MNT_ID == 0 || st.Mnt_id != id || st.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		return f[4]
	}
	return ""
}
