package main

import "testing"

// TestFleetPromoteHasNoEnablePXEFlag guards the removal of --enable-pxe,
// which was stored in state.json and read by nothing (B11).
func TestFleetPromoteHasNoEnablePXEFlag(t *testing.T) {
	cmd, _, err := newRootCmd().Find([]string{"fleet", "promote"})
	if err != nil {
		t.Fatalf("find fleet promote: %v", err)
	}
	if cmd.Name() != "promote" {
		t.Fatalf("found %q, want fleet promote", cmd.CommandPath())
	}
	if f := cmd.Flags().Lookup("enable-pxe"); f != nil {
		t.Fatalf("fleet promote still has --enable-pxe (%q)", f.Usage)
	}
}
