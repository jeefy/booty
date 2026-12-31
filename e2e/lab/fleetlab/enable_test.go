package fleetlab

import (
	"reflect"
	"testing"
)

func TestEnableArgs(t *testing.T) {
	got := EnableArgs("fleet.lab.booty.test")
	want := []string{"platform", "fleet", "--enable", "--domain", "fleet.lab.booty.test", "--db-size", "2Gi"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("EnableArgs = %q, want %q", got, want)
	}
}
