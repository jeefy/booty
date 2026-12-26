//go:build windows

package main

// watchResize is a no-op on Windows (no SIGWINCH).
func watchResize(int, func(cols, rows int)) (stop func()) { return func() {} }
