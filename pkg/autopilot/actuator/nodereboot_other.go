//go:build !linux

package actuator

// syncFilesystems does nothing off linux: node-reboot only ever runs in the
// reboot Pod on a linux node. Other ports build this package only so that
// the binaries and tests importing it cross-compile and vet there.
func syncFilesystems() {}
