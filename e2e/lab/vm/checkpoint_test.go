package vm

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

// fakeVirsh keeps the domain list and one domain state in files under
// $FAKE and logs every changing call to $FAKE/log. `shutdown` and
// `destroy` power the domain off at once.
const fakeVirsh = `#!/bin/sh
shift 2 # -c qemu:///system
case "$1" in
list) cat "$FAKE/domains" ;;
domstate) cat "$FAKE/state" ;;
dumpxml) echo "<domain><name>$3</name></domain>" ;;
domuuid) echo 00000000-0000-8000-8000-000000000000 ;;
shutdown) echo "shut off" > "$FAKE/state"; echo "$*" >> "$FAKE/log" ;;
destroy) echo "shut off" > "$FAKE/state"; echo "$*" >> "$FAKE/log" ;;
*) echo "$*" >> "$FAKE/log" ;;
esac
`

// fakeSudo logs its arguments to $FAKE/sudo.log and runs the command as
// the user.
const fakeSudo = `#!/bin/sh
echo "$*" >> "$FAKE/sudo.log"
[ "$1" = -n ] && shift
[ "$1" = -- ] && shift
exec "$@"
`

func fakeEnv(t *testing.T, domains, state string) (labenv.Env, string) {
	t.Helper()
	fake := t.TempDir()
	for name, body := range map[string]string{"virsh": fakeVirsh, "sudo": fakeSudo, "domains": domains, "state": state + "\n"} {
		mode := os.FileMode(0o644)
		if name == "virsh" || name == "sudo" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(fake, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	return env, fake
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCheckpointRestoreRoundTrip(t *testing.T) {
	defer func(p time.Duration) { shutdownPoll = p }(shutdownPoll)
	shutdownPoll = 10 * time.Millisecond
	ctx := context.Background()
	env, fake := fakeEnv(t, "booty-lab-node1\ndefault\n", "running")
	st := env.State
	writeFiles(t, st.Root, map[string]string{
		"vms/node1/root.qcow2":            "disk at phase 3",
		"vms/node1/OVMF_VARS.fd":          "vars at phase 3",
		"booty-data/bluefin/1.0/uki.efi":  "uki",
		"services/registry/blob":          "layer",
		"values.json":                     `{"envoyIP":"10.77.0.200"}`,
		"minio.json":                      `{"accessKey":"a"}`,
		"runs/r1/report.md":               "kept out of checkpoints",
		"ca/ca.crt":                       "lab CA",
		"ssh/id_ed25519":                  "lab key",
		"bin/booty":                       "booty build",
		"checkpoints/phase3.tmp/leftover": "from a crashed checkpoint",
	})
	if err := os.Symlink("1.0", st.Path("booty-data", "bluefin", "current")); err != nil {
		t.Fatal(err)
	}

	if err := Checkpoint(ctx, env, Manifest{Phase: 3, PRSHA: "pr1", LabSHA: "lab1", Bluefin: "1.0"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(fake, "log")); got != "shutdown booty-lab-node1\n" {
		t.Errorf("virsh calls during Checkpoint:\n%s", got)
	}
	dir := st.CheckpointDir(3)
	for name, want := range map[string]string{
		"vms/node1.xml":                        "<domain><name>booty-lab-node1</name></domain>\n",
		"vms/node1/root.qcow2":                 "disk at phase 3",
		"vms/node1/OVMF_VARS.fd":               "vars at phase 3",
		"state/booty-data/bluefin/1.0/uki.efi": "uki",
		"state/services/registry/blob":         "layer",
		"state/values.json":                    `{"envoyIP":"10.77.0.200"}`,
		"state/minio.json":                     `{"accessKey":"a"}`,
	} {
		if got := readFile(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "state/booty-data/bluefin/current")); err != nil || target != "1.0" {
		t.Errorf("current link = %q, %v", target, err)
	}
	for _, absent := range []string{"vms/node1.tpm.tar", "state/runs", "state/ca", "state/ssh", "state/bin", "leftover", "../phase3.tmp"} {
		if _, err := os.Lstat(filepath.Join(dir, absent)); !os.IsNotExist(err) {
			t.Errorf("%s exists: %v", absent, err)
		}
	}
	man, err := LoadManifest(st, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(man.Running, []string{"booty-lab-node1"}) || man.PRSHA != "pr1" || man.CreatedAt.IsZero() {
		t.Errorf("manifest = %+v", man)
	}

	// Phase 4 changes the lab; restoring phase 3 undoes it.
	writeFiles(t, st.Root, map[string]string{
		"vms/node1/root.qcow2":     "disk at phase 4",
		"booty-data/hardware.json": "{}",
		"vms/node2/root.qcow2":     "disk at phase 4",
	})
	if err := os.Remove(st.Path("values.json")); err != nil {
		t.Fatal(err)
	}
	// node1 still runs phase 4's system, so RestoreFiles powers it off.
	if err := os.WriteFile(filepath.Join(fake, "state"), []byte("running\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := RestoreFiles(ctx, env, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, man) {
		t.Errorf("RestoreFiles manifest = %+v, want %+v", got, man)
	}
	wantLog := "destroy booty-lab-node1\nundefine --nvram booty-lab-node1\ndefine " + filepath.Join(dir, "vms", "node1.xml") + "\n"
	if log := readFile(t, filepath.Join(fake, "log")); log != wantLog {
		t.Errorf("virsh calls during RestoreFiles:\n%s\nwant\n%s", log, wantLog)
	}
	if got := readFile(t, st.Path("vms/node1/root.qcow2")); got != "disk at phase 3" {
		t.Errorf("root disk = %q", got)
	}
	if got := readFile(t, st.Path("values.json")); got != `{"envoyIP":"10.77.0.200"}` {
		t.Errorf("values.json = %q", got)
	}
	for _, absent := range []string{"vms/node2", "booty-data/hardware.json"} {
		if _, err := os.Stat(st.Path(absent)); !os.IsNotExist(err) {
			t.Errorf("%s survived the restore: %v", absent, err)
		}
	}
	for name, want := range map[string]string{
		"runs/r1/report.md": "kept out of checkpoints",
		"ca/ca.crt":         "lab CA",
		"ssh/id_ed25519":    "lab key",
		"bin/booty":         "booty build",
	} {
		if got := readFile(t, st.Path(name)); got != want {
			t.Errorf("%s changed: %q", name, got)
		}
	}

	if err := os.WriteFile(filepath.Join(fake, "log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := StartRunning(ctx, env, got); err != nil {
		t.Fatal(err)
	}
	if log := readFile(t, filepath.Join(fake, "log")); log != "start booty-lab-node1\n" {
		t.Errorf("virsh calls during StartRunning:\n%s", log)
	}
}

// TestCheckpointRestoresSwtpmState is the swtpm half of the round trip: ws1
// has TPM state, Checkpoint archives it through `sudo -n --`, and
// RestoreFiles puts it back in place of the state ws1 has by then.
func TestCheckpointRestoresSwtpmState(t *testing.T) {
	defer func(p time.Duration, dir string) { shutdownPoll, swtpmDir = p, dir }(shutdownPoll, swtpmDir)
	shutdownPoll = 10 * time.Millisecond
	swtpmDir = t.TempDir()
	ctx := context.Background()
	env, fake := fakeEnv(t, "booty-lab-ws1\n", "running")
	tpm := filepath.Join(swtpmDir, "00000000-0000-8000-8000-000000000000") // the fake's domuuid
	writeFiles(t, tpm, map[string]string{"tpm2/tpm2-00.permall": "TPM at phase 6"})

	if err := Checkpoint(ctx, env, Manifest{Phase: 6}); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(env.State.CheckpointDir(6), "vms", "ws1.tpm.tar")
	if fi, err := os.Stat(archive); err != nil || fi.Size() == 0 {
		t.Fatalf("swtpm archive %s: %v, %v", archive, fi, err)
	}

	// Phase 7 changes the TPM state; restoring phase 6 undoes it.
	writeFiles(t, tpm, map[string]string{"tpm2/tpm2-00.permall": "TPM at phase 7", "tpm2/tpm2-00.volatilestate": "phase 7"})
	if _, err := RestoreFiles(ctx, env, 6); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(tpm, "tpm2", "tpm2-00.permall")); got != "TPM at phase 6" {
		t.Errorf("restored permall = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(tpm, "tpm2", "tpm2-00.volatilestate")); !os.IsNotExist(err) {
		t.Errorf("phase 7 TPM file survived the restore: %v", err)
	}

	// One archive and one extract, both as root.
	calls := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(fake, "sudo.log"))), "\n")
	if len(calls) != 2 {
		t.Fatalf("sudo calls = %q, want 2", calls)
	}
	for i, op := range []string{"-cf -", "-xpf -"} {
		if c := calls[i]; !strings.HasPrefix(c, "-n -- sh -c ") || !strings.Contains(c, "tar --selinux --xattrs ") || !strings.Contains(c, op) || !strings.HasSuffix(c, " "+tpm) {
			t.Errorf("sudo call %d = %q, want `-n -- sh -c ... tar --selinux --xattrs ... %s ... %s`", i, c, op, tpm)
		}
	}
}

func TestCheckpointShutdownTimeoutFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	env, fake := fakeEnv(t, "booty-lab-node2\n", "running")
	// This guest ignores the shutdown request.
	stubborn := strings.Replace(fakeVirsh, `shutdown) echo "shut off" > "$FAKE/state"; `, "shutdown) ", 1)
	if err := os.WriteFile(filepath.Join(fake, "virsh"), []byte(stubborn), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Checkpoint(ctx, env, Manifest{Phase: 1})
	if err == nil {
		t.Fatal("Checkpoint succeeded with a domain that never shut down")
	}
	if log := readFile(t, filepath.Join(fake, "log")); strings.Contains(log, "destroy") {
		t.Errorf("Checkpoint destroyed a domain:\n%s", log)
	}
	for _, dir := range []string{env.State.CheckpointDir(1), env.State.CheckpointDir(1) + ".tmp"} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s written despite the failure: %v", dir, err)
		}
	}
}

func writeManifest(t *testing.T, st labenv.State, man Manifest) {
	t.Helper()
	data, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, st.CheckpointDir(man.Phase), map[string]string{"manifest.json": string(data)})
}

func TestListCheckpointsAndPrune(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	if mans, err := ListCheckpoints(st); err != nil || len(mans) != 0 {
		t.Fatalf("ListCheckpoints on an empty state = %v, %v", mans, err)
	}
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	// Phase 0 is the newest: a later --from 1 run took it again.
	for phase, age := range map[int]int{0: 0, 1: 5, 2: 4, 3: 3, 4: 2} {
		writeManifest(t, st, Manifest{Phase: phase, CreatedAt: base.Add(-time.Duration(age) * time.Hour)})
	}
	writeFiles(t, st.Path("checkpoints"), map[string]string{"phase5.tmp/manifest.json": "{}", "notes.txt": "x"})
	mans, err := ListCheckpoints(st)
	if err != nil {
		t.Fatal(err)
	}
	var phases []int
	for _, m := range mans {
		phases = append(phases, m.Phase)
	}
	if !reflect.DeepEqual(phases, []int{0, 1, 2, 3, 4}) {
		t.Errorf("phases = %v", phases)
	}

	if err := Prune(st, 3); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(st.Path("checkpoints"))
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"notes.txt", "phase0", "phase3", "phase4"}; !reflect.DeepEqual(left, want) {
		t.Errorf("after Prune(3): %v, want %v", left, want)
	}
	if err := Prune(st, -1); err == nil {
		t.Error("Prune(-1) succeeded")
	}
	if err := Prune(st, 0); err != nil {
		t.Fatal(err)
	}
	if mans, _ := ListCheckpoints(st); len(mans) != 0 {
		t.Errorf("Prune(0) left %v", mans)
	}
}

func TestManifestJSONKeys(t *testing.T) {
	data, err := json.Marshal(Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"phase", "prSHA", "labSHA", "bluefin", "images", "running", "createdAt"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("manifest JSON lacks %q", k)
		}
	}
	if len(keys) != 7 {
		t.Errorf("manifest JSON keys = %v", keys)
	}
}

func TestNodePathsMatchPlatform(t *testing.T) {
	if nodeK0s != platform.VarLib.K0sBin() || nodeBootyUnit != platform.BootyServiceUnit {
		t.Errorf("node paths %q %q, pkg/platform says %q %q", nodeK0s, nodeBootyUnit, platform.VarLib.K0sBin(), platform.BootyServiceUnit)
	}
}
