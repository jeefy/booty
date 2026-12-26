package telemetrylab

import "github.com/jeefy/booty/e2e/lab/vm"

// GoneNodeArgs returns the kubectl arguments that delete node's Node
// object when its libvirt domain is shut off (domState as `virsh domstate`
// prints it), and nil in any other state.
//
// Phase 6's wave B drains node2 and shuts it down for the rest of the run
// (spec §4.7) but leaves its Node behind, NotReady. The monitoring
// Application's node-exporter DaemonSet then never becomes available, and
// Argo CD, which waits for the Sync phase to be healthy before it runs the
// PostSync hooks, never finishes that sync. A running sync blocks the
// automated sync of every later revision, so the telemetry rules that
// `platform fleet --telemetry` commits would never be applied.
func GoneNodeArgs(node, domState string) []string {
	if domState != vm.StateShutOff {
		return nil
	}
	return []string{"delete", "node", node, "--ignore-not-found", "--wait=true", "--timeout=2m"}
}
