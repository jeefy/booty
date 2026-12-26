//go:build !linux

package main

// probeWritableDir reports nothing off Linux, where preflight already
// refuses the host.
func probeWritableDir(string) error { return nil }
