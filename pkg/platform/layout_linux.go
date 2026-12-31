//go:build linux

package platform

import "golang.org/x/sys/unix"

// mountReadOnly reports whether path's filesystem is mounted read-only.
// It reports false when statfs fails.
func mountReadOnly(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	return st.Flags&unix.ST_RDONLY != 0
}
