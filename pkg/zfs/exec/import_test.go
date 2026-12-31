package exec

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// zpoolImportListing is `zpool import -d /dev/disk/by-id` output with two
// exported pools, one of them missing a disk.
const zpoolImportListing = `   pool: tank
     id: 1234567890123456789
  state: ONLINE
 action: The pool can be imported using its name or numeric identifier.
 config:

	tank                           ONLINE
	  mirror-0                     ONLINE
	    ata-QEMU_HARDDISK_LABN1D1  ONLINE
	    ata-QEMU_HARDDISK_LABN1D2  ONLINE

   pool: backup
     id: 9876543210987654321
  state: DEGRADED
 status: One or more devices are missing from the system.
 action: The pool can be imported despite missing or damaged devices.  The
	fault tolerance of the pool may be compromised if imported.
 config:

	backup                         DEGRADED
	  mirror-0                     DEGRADED
	    ata-QEMU_HARDDISK_LABN2D1  ONLINE
	    ata-QEMU_HARDDISK_LABN2D2  UNAVAIL
`

func TestParseZpoolImport(t *testing.T) {
	if got, want := ParseZpoolImport([]byte(zpoolImportListing)), []string{"tank", "backup"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pools = %v, want %v", got, want)
	}
	if got := ParseZpoolImport(nil); len(got) != 0 {
		t.Errorf("empty listing: pools = %v", got)
	}
}

func TestZpoolImportable(t *testing.T) {
	ctx := context.Background()
	f := NewFakeRunner()
	f.Set("zpool import -d /dev/disk/by-id", []byte(zpoolImportListing), nil)
	if got, err := ZpoolImportable(ctx, f, "/dev/disk/by-id"); err != nil || !reflect.DeepEqual(got, []string{"tank", "backup"}) {
		t.Errorf("listing: %v, %v", got, err)
	}
	// Nothing to import: zpool exits 1 and says so on stderr.
	f.Set("zpool import -d /dev/disk/by-id", nil, &ExitError{Cmd: "zpool", Code: 1, Stderr: "no pools available to import\n"})
	if got, err := ZpoolImportable(ctx, f, "/dev/disk/by-id"); err != nil || len(got) != 0 {
		t.Errorf("no pools: %v, %v", got, err)
	}
	// A listing that also reports an error still names its pools.
	f.Set("zpool import -d /dev/disk/by-id", nil, &ExitError{Cmd: "zpool", Code: 1, Stdout: []byte(zpoolImportListing), Stderr: "cannot import: some error\n"})
	if got, err := ZpoolImportable(ctx, f, "/dev/disk/by-id"); err != nil || !reflect.DeepEqual(got, []string{"tank", "backup"}) {
		t.Errorf("listing with error: %v, %v", got, err)
	}
	f.Set("zpool import -d /dev/disk/by-id", nil, &ExitError{Cmd: "zpool", Code: 2, Stderr: "permission denied\n"})
	var ee *ExitError
	if _, err := ZpoolImportable(ctx, f, "/dev/disk/by-id"); !errors.As(err, &ee) {
		t.Errorf("failure: err = %v, want the ExitError", err)
	}
}
