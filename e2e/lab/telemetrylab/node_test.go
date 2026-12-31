package telemetrylab

import (
	"reflect"
	"testing"

	"github.com/jeefy/booty/e2e/lab/vm"
)

func TestGoneNodeArgs(t *testing.T) {
	want := []string{"delete", "node", "node2", "--ignore-not-found", "--wait=true", "--timeout=2m"}
	if got := GoneNodeArgs("node2", vm.StateShutOff); !reflect.DeepEqual(got, want) {
		t.Errorf("GoneNodeArgs(node2, %q) = %q, want %q", vm.StateShutOff, got, want)
	}
	for _, state := range []string{"running", "paused", "in shutdown", "crashed", ""} {
		if got := GoneNodeArgs("node2", state); got != nil {
			t.Errorf("GoneNodeArgs(node2, %q) = %q, want nil", state, got)
		}
	}
}
