package vm

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// TestRefusesForeignDomains checks that every name-taking function rejects
// a domain outside the lab before it runs virsh.
func TestRefusesForeignDomains(t *testing.T) {
	ctx := context.Background()
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": "/nonexistent"} // any virsh call would fail differently
	calls := map[string]func(name string) error{
		"Start":       func(n string) error { return Start(ctx, env, n) },
		"Shutdown":    func(n string) error { return Shutdown(ctx, env, n, time.Second) },
		"Destroy":     func(n string) error { return Destroy(ctx, env, n) },
		"Undefine":    func(n string) error { return Undefine(ctx, env, n) },
		"SetBootDisk": func(n string) error { return SetBootDisk(ctx, env, n) },
		"SetCredential": func(n string) error {
			return SetCredential(ctx, env, n, SSHKeyCredential, "ssh-ed25519 AAAA lab")
		},
		"RemoveDisks": func(n string) error { return RemoveDisks(env.State, n) },
		"DomainState": func(n string) error { _, err := DomainState(ctx, env, n); return err },
	}
	for fn, call := range calls {
		for _, name := range []string{"default", "booty-labnode1", "", "fedora"} {
			err := call(name)
			if err == nil || err.Error() != `"`+name+`" is not a lab domain (booty-lab-*)` {
				t.Errorf("%s(%q) = %v", fn, name, err)
			}
		}
	}
}

func TestSetBootDiskOnlyLabMachines(t *testing.T) {
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	err := SetBootDisk(context.Background(), env, "booty-lab-scratch")
	if err == nil || err.Error() != "booty-lab-scratch is not one of the lab machines" {
		t.Errorf("SetBootDisk(scratch) = %v", err)
	}
}

func TestShortName(t *testing.T) {
	if got := shortName(labenv.Node1.Domain()); got != "node1" {
		t.Errorf("shortName = %q", got)
	}
}

// diskImage is what `qemu-img info` says about a disk image.
type diskImage struct {
	VirtualSize   int64  `json:"virtual-size"`
	Format        string `json:"format"`
	Backing       string `json:"backing-filename"`
	BackingFormat string `json:"backing-filename-format"`
}

func imageInfo(t *testing.T, path string) diskImage {
	t.Helper()
	out, err := exec.Command("qemu-img", "info", "--output=json", path).Output()
	if err != nil {
		t.Fatalf("qemu-img info %s: %v", path, err)
	}
	var info diskImage
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	return info
}

func TestCreateDisks(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not installed")
	}
	ctx := context.Background()
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	m := labenv.Node1
	if err := CreateDisks(ctx, env, m, ""); err != nil {
		t.Fatal(err)
	}
	const gib = 1 << 30
	if got, want := imageInfo(t, RootDisk(env.State, m)), (diskImage{VirtualSize: int64(m.RootGiB) * gib, Format: "qcow2"}); got != want {
		t.Errorf("root disk: %+v, want %+v", got, want)
	}
	disks := []string{RootDisk(env.State, m)}
	for _, s := range m.Spares {
		disks = append(disks, SpareDisk(env.State, m, s))
		if got, want := imageInfo(t, SpareDisk(env.State, m, s)), (diskImage{VirtualSize: int64(s.GiB) * gib, Format: "qcow2"}); got != want {
			t.Errorf("spare %s: %+v, want %+v", s.Serial, got, want)
		}
	}

	// Existing disks, the root disk and every spare, are kept as they are.
	before := map[string]time.Time{}
	for _, d := range disks {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		before[d] = fi.ModTime()
	}
	if err := CreateDisks(ctx, env, m, ""); err != nil {
		t.Fatal(err)
	}
	for _, d := range disks {
		after, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before[d]) {
			t.Errorf("CreateDisks rewrote the existing disk %s", d)
		}
	}

	// A base image makes the root disk an overlay.
	ws := labenv.WS1
	base := RootDisk(env.State, m)
	if err := CreateDisks(ctx, env, ws, base); err != nil {
		t.Fatal(err)
	}
	want := diskImage{VirtualSize: int64(ws.RootGiB) * gib, Format: "qcow2", Backing: base, BackingFormat: "qcow2"}
	if got := imageInfo(t, RootDisk(env.State, ws)); got != want {
		t.Errorf("ws1 root disk: %+v, want %+v", got, want)
	}
}

func TestEnsureNVRAM(t *testing.T) {
	if _, err := os.Stat(labenv.OVMFVars); err != nil {
		t.Skipf("OVMF not installed: %v", err)
	}
	st := labenv.State{Root: t.TempDir()}
	if err := os.MkdirAll(st.VMDir("node1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureNVRAM(st, labenv.Node1); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(NVRAM(st, labenv.Node1))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(labenv.OVMFVars)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Error("NVRAM is not a copy of the OVMF template")
	}
	// An existing NVRAM, which holds the guest's boot entries, is kept.
	if err := os.WriteFile(NVRAM(st, labenv.Node1), []byte("vars"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureNVRAM(st, labenv.Node1); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(NVRAM(st, labenv.Node1)); string(got) != "vars" {
		t.Error("ensureNVRAM overwrote an existing NVRAM")
	}

	// A workstation gets the Secure Boot template, with its enrolled keys.
	if _, err := os.Stat(labenv.OVMFVarsSecBoot); err != nil {
		t.Skipf("OVMF Secure Boot build not installed: %v", err)
	}
	if err := os.MkdirAll(st.VMDir("ws1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureNVRAM(st, labenv.WS1); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(NVRAM(st, labenv.WS1))
	if err != nil {
		t.Fatal(err)
	}
	if want, err = os.ReadFile(labenv.OVMFVarsSecBoot); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Error("ws1 NVRAM is not a copy of the Secure Boot template")
	}
}
