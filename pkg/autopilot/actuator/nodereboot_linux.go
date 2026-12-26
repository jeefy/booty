//go:build linux

package actuator

import "syscall"

// syncFilesystems is sync(2), signalInit's default sync. It is per-GOOS
// because syscall.Sync returns nothing on linux but an error on darwin and
// the BSDs, so syscall.Sync is not a func() there.
func syncFilesystems() { syscall.Sync() }
