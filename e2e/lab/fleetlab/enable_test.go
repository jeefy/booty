package fleetlab

import (
	"reflect"
	"testing"
)

func TestEnableArgs(t *testing.T) {
	got := EnableArgs("fleet.lab.booty.test")
	want := []string{"platform", "fleet", "--enable", "--domain", "fleet.lab.booty.test", "--storage-class", "local-path"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("EnableArgs = %q, want %q", got, want)
	}
	if DBStorageClass != "local-path" {
		t.Errorf("DBStorageClass = %q: phase 4's zfs-dataset default cannot hold the chart's 10Gi database on the lab's tank", DBStorageClass)
	}
}
