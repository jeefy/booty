package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/zfslab"
)

// fakeZpool answers importPoolsScript's two zpool calls. The listing call
// (`zpool import -d DIR`) prints $FAKE/listing and exits with the status
// in $FAKE/list.status, or 0. An import call (`zpool import -d DIR NAME`)
// exits with the status in $FAKE/import.status, or 0. Every call is logged
// to $FAKE/zpool.log.
const fakeZpool = `#!/bin/sh
echo "$*" >> "$FAKE/zpool.log"
if [ $# -eq 3 ]; then
	cat "$FAKE/listing" 2>/dev/null
	echo "no pools available to import" >&2
	exit $(cat "$FAKE/list.status" 2>/dev/null || echo 0)
fi
exit $(cat "$FAKE/import.status" 2>/dev/null || echo 0)
`

// fakeSystemctl answers importPoolsScript's wait for the end of the boot
// (`systemctl is-system-running --wait`). It logs the call to
// $FAKE/zpool.log, so the log shows the wait's place among the zpool
// calls, prints "running" and exits with the status in
// $FAKE/systemctl.status, or 0.
const fakeSystemctl = `#!/bin/sh
echo "systemctl $*" >> "$FAKE/zpool.log"
echo running
exit $(cat "$FAKE/systemctl.status" 2>/dev/null || echo 0)
`

// fakeTimeout stands in for timeout(1) around that wait. It logs its
// limit to $FAKE/zpool.log, then runs the command, or, while
// $FAKE/timeout.expire exists, exits 124 without running it, as timeout
// does when the limit runs out.
const fakeTimeout = `#!/bin/sh
echo "timeout $1" >> "$FAKE/zpool.log"
[ -e "$FAKE/timeout.expire" ] && exit 124
shift
exec "$@"
`

// fakeWait writes fakeSystemctl and fakeTimeout to dir.
func fakeWait(t *testing.T, dir string) {
	t.Helper()
	for name, script := range map[string]string{"systemctl": fakeSystemctl, "timeout": fakeTimeout} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// importListing is `zpool import -d /dev/disk/by-id/` as node1 and node2
// print it after a cold boot of checkpoint phase 3, put together.
const importListing = `   pool: tank
     id: 11086964320339106158
  state: ONLINE
 action: The pool can be imported using its name or numeric identifier.
 config:

	tank                           ONLINE
	  mirror-0                     ONLINE
	    ata-QEMU_HARDDISK_LABN1D1  ONLINE
	    ata-QEMU_HARDDISK_LABN1D2  ONLINE

   pool: backup
     id: 6031558630180203673
  state: ONLINE
 action: The pool can be imported using its name or numeric identifier.
 config:

	backup                       ONLINE
	  ata-QEMU_HARDDISK_LABN2D1  ONLINE
`

// TestImportPoolsScript runs the script ImportPools runs on each node
// against a fake zpool, systemctl and timeout: it first waits, for at most
// 600s, for the end of the boot, so zfs-import-cache.service has had its
// turn, then imports each pool the listing names, by name from the by-id
// links, prints the names it imported, and does nothing when there is no
// pool to import. A failed import fails the script; a failed wait does
// not, and a wait that gave up prints bootUnfinished first.
func TestImportPoolsScript(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "zpool"), []byte(fakeZpool), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeWait(t, fake)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func() (string, []string, error) {
		t.Helper()
		_ = os.Remove(filepath.Join(fake, "zpool.log"))
		cmd := exec.Command("bash", "-c", importPoolsScript)
		cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "FAKE="+fake)
		out, err := cmd.Output()
		log, _ := os.ReadFile(filepath.Join(fake, "zpool.log"))
		return string(out), strings.Split(strings.TrimSpace(string(log)), "\n"), err
	}

	write("listing", importListing)
	out, calls, err := run()
	if err != nil {
		t.Fatalf("script with tank and backup to import: %v", err)
	}
	if out != "tank\nbackup\n" {
		t.Errorf("script printed %q, want the two pool names", out)
	}
	wait := []string{"timeout 600", "systemctl is-system-running --wait"}
	imports := []string{"import -d " + poolDevDir, "import -d " + poolDevDir + " tank", "import -d " + poolDevDir + " backup"}
	want := slices.Concat(wait, imports)
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls = %q, want %q", calls, want)
	}

	// A boot that ended degraded, or a wait that timed out, still imports:
	// the wait only orders the lab's import after the boot's own.
	write("systemctl.status", "1")
	out, calls, err = run()
	if err != nil || out != "tank\nbackup\n" {
		t.Errorf("script after a failed wait = %q, %v; want the two pool names and no error", out, err)
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls after a failed wait = %q, want %q", calls, want)
	}
	write("systemctl.status", "0")

	// A boot that has not ended when the wait gives up: the script says so
	// before the pool names, and imports anyway.
	write("timeout.expire", "")
	out, calls, err = run()
	if err != nil || out != bootUnfinished+"\ntank\nbackup\n" {
		t.Errorf("script after the wait gave up = %q, %v; want %s and the two pool names", out, err, bootUnfinished)
	}
	if want := slices.Concat([]string{"timeout 600"}, imports); !reflect.DeepEqual(calls, want) {
		t.Errorf("calls after the wait gave up = %q, want %q", calls, want)
	}
	_ = os.Remove(filepath.Join(fake, "timeout.expire"))

	// Nothing to import: zpool lists no pool and exits 1, as it does when
	// a pool is imported already or the node has none.
	write("listing", "")
	write("list.status", "1")
	out, calls, err = run()
	if err != nil || out != "" {
		t.Errorf("script with no pool to import = %q, %v; want no output and no error", out, err)
	}
	if want := slices.Concat(wait, []string{"import -d " + poolDevDir}); !reflect.DeepEqual(calls, want) {
		t.Errorf("calls with no pool to import = %q, want %q", calls, want)
	}

	// An import that fails fails the script.
	write("listing", importListing)
	write("list.status", "0")
	write("import.status", "1")
	if out, _, err := run(); err == nil {
		t.Errorf("script with a failing import succeeded and printed %q", out)
	}
}

// fakePoolSSH logs the target of each call to $FAKE/ssh.log, saves its
// script to $FAKE/script.<target>, prints $FAKE/<target>.out and exits
// with the status in $FAKE/ssh.status, or 0.
const fakePoolSSH = `#!/bin/sh
while [ $# -gt 1 ] && [ "$2" != -- ]; do shift; done
echo "$1" >> "$FAKE/ssh.log"
printf '%s' "$5" > "$FAKE/script.$1"
cat "$FAKE/$1.out" 2>/dev/null
exit $(cat "$FAKE/ssh.status" 2>/dev/null || echo 0)
`

// TestImportPools: after a checkpoint starts the VMs again, ImportPools
// imports, on every running lab node and only there, the pools its disks
// hold that the node did not import at boot (Z15), and returns a report
// note for each pool it imported.
func TestImportPools(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "ssh"), []byte(fakePoolSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fake, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	n1, n2 := "root@"+labenv.Node1.IP, "root@"+labenv.Node2.IP
	write(n1+".out", "tank\n")
	man := Manifest{Phase: 3, Running: []string{"booty-lab-scratch", labenv.Node1.Domain(), labenv.Node2.Domain(), labenv.WS1.Domain()}}

	notes, err := ImportPools(context.Background(), env, man)
	if err != nil {
		t.Fatal(err)
	}
	wantNote := "node1 did not import ZFS pool tank when it booted after checkpoint phase 3 (Z15: its boot import failed or was never enabled), so the lab imported it from the host: zpool import -d /dev/disk/by-id/ tank"
	if !reflect.DeepEqual(notes, []string{wantNote}) {
		t.Errorf("notes = %q, want %q", notes, []string{wantNote})
	}
	if got, want := strings.Fields(readFile(t, filepath.Join(fake, "ssh.log"))), []string{n1, n2}; !reflect.DeepEqual(got, want) {
		t.Errorf("ssh calls = %q, want node1 and node2 only, not the workstation or scratch: %q", got, want)
	}
	for _, target := range []string{n1, n2} {
		if got, want := readFile(t, filepath.Join(fake, "script."+target)), labenv.ShellQuote(importPoolsScript); got != want {
			t.Errorf("%s ran %q, want importPoolsScript", target, got)
		}
	}

	// node1's and node2's boots had not ended when the wait gave up: one
	// note per node says so, and node1's pool note does not blame the
	// boot's import.
	write(n1+".out", bootUnfinished+"\ntank\n")
	write(n2+".out", bootUnfinished+"\n")
	notes, err = ImportPools(context.Background(), env, man)
	if err != nil {
		t.Fatal(err)
	}
	wantNotes := []string{
		"node1 had not finished booting 10 minutes after SSH answered after checkpoint phase 3, so the lab stopped waiting for its boot import (zfs-import-cache.service)",
		"node1 had ZFS pool tank not imported while it was still booting after checkpoint phase 3, so the lab imported it from the host: zpool import -d /dev/disk/by-id/ tank",
		"node2 had not finished booting 10 minutes after SSH answered after checkpoint phase 3, so the lab stopped waiting for its boot import (zfs-import-cache.service)",
	}
	if !reflect.DeepEqual(notes, wantNotes) {
		t.Errorf("notes after unfinished boots = %q, want %q", notes, wantNotes)
	}

	// A node that fails the import fails ImportPools, naming its domain.
	write("ssh.status", "1")
	if _, err := ImportPools(context.Background(), env, man); err == nil || !strings.Contains(err.Error(), labenv.Node1.Domain()) {
		t.Errorf("ImportPools with a failing node1 = %v, want an error naming %s", err, labenv.Node1.Domain())
	}

	// Without a running lab node there is nothing to do.
	_ = os.Remove(filepath.Join(fake, "ssh.log"))
	notes, err = ImportPools(context.Background(), env, Manifest{Phase: 3, Running: []string{labenv.WS1.Domain()}})
	if err != nil || len(notes) != 0 {
		t.Errorf("ImportPools without a node = %q, %v", notes, err)
	}
	if _, err := os.Stat(filepath.Join(fake, "ssh.log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ImportPools without a node called ssh: %v", err)
	}
}

// TestPoolDevDirMatchesPhase3: ImportPools imports from the by-id links
// that phase 3 builds its pools from, and that phase3/reboot-pool-imported
// imports tank from when tank is not imported after the reboot.
func TestPoolDevDirMatchesPhase3(t *testing.T) {
	if poolDevDir != zfslab.ByIDDir {
		t.Errorf("poolDevDir = %q, want zfslab.ByIDDir %q", poolDevDir, zfslab.ByIDDir)
	}
}
