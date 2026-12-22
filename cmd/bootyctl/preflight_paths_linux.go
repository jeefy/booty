//go:build linux

package main

import "golang.org/x/sys/unix"

// probeWritableDir asks access(2) whether the caller may create entries in
// dir. Unlike a test write, it leaves the host untouched.
func probeWritableDir(dir string) error {
	return unix.Access(dir, unix.W_OK)
}
