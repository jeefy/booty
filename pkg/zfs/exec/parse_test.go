package exec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseZpoolStatus(t *testing.T) {
	pools, err := ParseZpoolStatus(fixture(t, "zpool_status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 {
		t.Fatalf("got %d pools", len(pools))
	}
	p := pools[0]
	if p.Name != "bootyfx" || p.State != "ONLINE" || p.ErrorCount.V != 0 {
		t.Errorf("pool = %s %s errors=%d", p.Name, p.State, p.ErrorCount.V)
	}
	if p.Root.Type != "root" || len(p.Root.Children) != 1 {
		t.Fatalf("root = %+v", p.Root)
	}
	m := p.Root.Children[0]
	if m.Name != "mirror-0" || m.Type != "mirror" || m.TotalBytes.V != 251658240 || m.AllocBytes.V != 22282240 {
		t.Errorf("mirror = %+v", m)
	}
	leaves := p.Root.Leaves()
	if len(leaves) != 2 || leaves[0].Type != "file" || leaves[0].State != "ONLINE" || !leaves[0].CksumErrs.Valid {
		t.Errorf("leaves = %+v", leaves)
	}
	if len(p.L2Cache) != 1 || p.L2Cache[0].Class != "l2cache" {
		t.Errorf("l2cache = %+v", p.L2Cache)
	}
	if p.Scan == nil || p.Scan.Function != "SCRUB" || p.Scan.State != "FINISHED" || p.Scan.Active() || p.Scan.Pct() != 100 {
		t.Errorf("scan = %+v", p.Scan)
	}
	if _, ok := p.Scan.ETA(time.Now()); ok {
		t.Error("finished scan has an ETA")
	}
}

func TestParseZpoolStatusDegraded(t *testing.T) {
	pools, err := ParseZpoolStatus(fixture(t, "zpool_status_degraded.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := pools[0]
	if p.State != "DEGRADED" || p.Root.Children[0].State != "DEGRADED" {
		t.Errorf("state = %s / %s", p.State, p.Root.Children[0].State)
	}
	var offline int
	for _, l := range p.Root.Leaves() {
		if l.State == "OFFLINE" {
			offline++
		}
	}
	if offline != 1 {
		t.Errorf("offline leaves = %d", offline)
	}
}

func TestParseZpoolStatusScrubbing(t *testing.T) {
	pools, err := ParseZpoolStatus(fixture(t, "zpool_status_scrubbing.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := pools[0].Scan
	if !s.Active() {
		t.Fatal("scan not active")
	}
	if pct := s.Pct(); pct < 42.8 || pct > 42.9 { // 9437184/22003712
		t.Errorf("pct = %v", pct)
	}
	// issued_bytes_per_scan 21225472 over 100 s; 12566528 bytes left.
	eta, ok := s.ETA(time.Unix(s.PassStart.V+100, 0))
	if !ok || eta != 59*time.Second {
		t.Errorf("eta = %v %v", eta, ok)
	}
}

func TestParseZpoolList(t *testing.T) {
	pools, err := ParseZpoolList(fixture(t, "zpool_list.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := pools[0]
	size, _ := p.Properties.Int("size")
	alloc, _ := p.Properties.Int("allocated")
	free, _ := p.Properties.Int("free")
	frag, ok := p.Properties.Int("fragmentation")
	if p.Health() != "ONLINE" || size != alloc+free || size != 251658240 || !ok || frag != 15 {
		t.Errorf("pool = %s size=%d alloc=%d free=%d frag=%d", p.Health(), size, alloc, free, frag)
	}
	if _, ok := p.Properties.Int("expandsize"); ok {
		t.Error(`"-" parsed as a number`)
	}
	if p.Properties.String("dedupratio") != "1.00" {
		t.Errorf("dedupratio = %q", p.Properties.String("dedupratio"))
	}
	if got, err := ParseZpoolList(nil); err != nil || got != nil {
		t.Errorf("empty = %v %v", got, err)
	}
}

func TestParseZfsList(t *testing.T) {
	ds, err := ParseZfsList(fixture(t, "zfs_list.json"))
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]string{}
	for _, d := range ds {
		types[d.Name] = d.Type
	}
	want := map[string]string{"bootyfx": "FILESYSTEM", "bootyfx/data": "FILESYSTEM", "bootyfx/data@s1": "SNAPSHOT", "bootyfx/vol": "VOLUME"}
	for n, typ := range want {
		if types[n] != typ {
			t.Errorf("%s type = %q, want %q", n, types[n], typ)
		}
	}
	for _, d := range ds {
		if d.Name == "bootyfx/vol" {
			if used, ok := d.Properties.Int("used"); !ok || used <= 32<<20 {
				t.Errorf("vol used = %d", used)
			}
			if d.Pool != "bootyfx" || d.Properties.String("mountpoint") != "-" {
				t.Errorf("vol = %+v", d)
			}
		}
	}
}

func TestParseVersionAndGarbage(t *testing.T) {
	if _, err := ParseZfsList([]byte(`{"output_version":{"command":"zfs list","vers_major":1},"datasets":{}}`)); err == nil {
		t.Error("accepted major version 1")
	}
	if _, err := ParseZpoolStatus([]byte(`{"output_version":{"command":"zfs list"}}`)); err == nil {
		t.Error("accepted wrong command")
	}
	if _, err := ParseZpoolStatus([]byte(`not json`)); err == nil {
		t.Error("accepted garbage")
	}
}

func TestParseSmartctlNVMe(t *testing.T) {
	s, err := ParseSmartctl(fixture(t, "smartctl_nvme.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Bus != "nvme" || s.Passed == nil || !*s.Passed || s.TempC == nil || *s.TempC != 37 {
		t.Errorf("info = %+v", s)
	}
	if s.NVMeWearPct == nil || *s.NVMeWearPct != 3 || s.NVMeWrittenBytes == nil || *s.NVMeWrittenBytes != 63238733*512000 {
		t.Errorf("wear=%v written=%v", s.NVMeWearPct, s.NVMeWrittenBytes)
	}
	if s.SMR || !strings.Contains(s.Model, "SN7100") {
		t.Errorf("model=%q smr=%v", s.Model, s.SMR)
	}
}

func TestParseSmartctlSATA(t *testing.T) {
	s, err := ParseSmartctl(fixture(t, "smartctl_sata_smr.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Bus != "sata" || !s.SMR || s.RotationRate == nil || *s.RotationRate != 5400 || *s.TempC != 40 {
		t.Errorf("info = %+v", s)
	}
	if a, ok := s.Attr(197); !ok || a.Raw.Value != 2 {
		t.Errorf("pending sectors = %+v", a)
	}
	if s.WWN != "0x5000cca2dfdc1c35" {
		t.Errorf("wwn = %s", s.WWN)
	}
}

func TestIsKnownSMR(t *testing.T) {
	for model, want := range map[string]bool{
		"WDC WD40EFAX-68JH4N1": true,
		"WDC WD40EFZX-68AWUN0": false,
		"ST8000DM004-2CX188":   true,
		"ST8000VN004-2M2101":   false,
	} {
		if got := IsKnownSMR("", model); got != want {
			t.Errorf("%s: %v", model, got)
		}
	}
}

func TestSmartctlRunnerExitBits(t *testing.T) {
	ctx := context.Background()
	f := NewFakeRunner()
	body := fixture(t, "smartctl_sata_smr.json")
	// Bit 6 (error log has entries) is informational.
	f.Set("smartctl -j -a /dev/sdb", nil, &ExitError{Code: 64, Stdout: body})
	if _, err := Smartctl(ctx, f, "/dev/sdb"); err != nil {
		t.Errorf("informational exit bits: %v", err)
	}
	f.Set("smartctl -j -a /dev/sdc", nil, &ExitError{Code: 2, Stdout: []byte(`{}`)})
	var ee *ExitError
	if _, err := Smartctl(ctx, f, "/dev/sdc"); !errors.As(err, &ee) {
		t.Errorf("fatal exit bit: %v", err)
	}
}

// smartctl -j reports why it could not open a device in its JSON
// messages, not on stderr. The agent image's smartctl gives exactly this
// for a by-id path the container cannot see (no host /dev mounted).
func TestSmartctlFatalExitKeepsReason(t *testing.T) {
	f := NewFakeRunner()
	dev := "/dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1"
	f.Set("smartctl -j -a -n standby "+dev, nil, &ExitError{Cmd: "smartctl", Code: 1, Stdout: fixture(t, "smartctl_open_failed.json")})
	_, err := SmartctlWith(context.Background(), f, dev, "-n", "standby")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v, want the *ExitError", err)
	}
	if want := "smartctl: exit status 1: " + dev + ": Unable to detect device type"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	if ee.Stderr != "" {
		t.Errorf("Stderr = %q, want it left empty", ee.Stderr)
	}
}

// A fatal smartctl exit keeps the plain *ExitError when smartctl wrote to
// stderr, even with a reason in its JSON messages, or when the JSON has no
// message: only an empty stderr gives way to the JSON reason.
func TestSmartctlFatalExitKeepsExitError(t *testing.T) {
	dev := "/dev/disk/by-id/ata-QEMU_HARDDISK_LABN1D1"
	for _, tc := range []struct {
		name string
		ee   *ExitError
	}{
		{"stderr", &ExitError{Cmd: "smartctl", Code: 2, Stdout: fixture(t, "smartctl_open_failed.json"), Stderr: "open failed"}},
		{"no message", &ExitError{Cmd: "smartctl", Code: 2, Stdout: []byte(`{}`), Stderr: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFakeRunner()
			f.Set("smartctl -j -a -n standby "+dev, nil, tc.ee)
			_, err := SmartctlWith(context.Background(), f, dev, "-n", "standby")
			if err == nil {
				t.Fatal("no error, want the *ExitError")
			}
			var se *smartctlError
			if errors.As(err, &se) {
				t.Errorf("err = %q, a smartctlError; want the plain *ExitError", err)
			}
			if err.Error() != tc.ee.Error() {
				t.Errorf("err = %q, want %q", err, tc.ee.Error())
			}
		})
	}
}

func TestFakeRunnerAndHelpers(t *testing.T) {
	ctx := context.Background()
	f := NewFakeRunner()
	f.Set("zpool status -jp", fixture(t, "zpool_status.json"), nil)
	f.Set("zpool list -jp", fixture(t, "zpool_list.json"), nil)
	f.Set("zfs list -jp -t all", fixture(t, "zfs_list.json"), nil)
	if _, err := ZpoolStatus(ctx, f); err != nil {
		t.Error(err)
	}
	if _, err := ZpoolList(ctx, f); err != nil {
		t.Error(err)
	}
	if _, err := ZfsList(ctx, f, "-t", "all"); err != nil {
		t.Error(err)
	}
	if _, err := ZfsList(ctx, f); err == nil {
		t.Error("unknown command succeeded")
	}
	if len(f.Calls) != 4 {
		t.Errorf("calls = %v", f.Calls)
	}
}

func TestHostRunnerCommand(t *testing.T) {
	got := strings.Join(HostRunner{Nsenter: true}.Command("zpool", "list", "-jp"), " ")
	if got != "nsenter -t 1 -m -- zpool list -jp" {
		t.Errorf("nsenter argv = %q", got)
	}
	if got := strings.Join(HostRunner{}.Command("zfs", "list"), " "); got != "zfs list" {
		t.Errorf("plain argv = %q", got)
	}
	out, err := HostRunner{}.Run(context.Background(), "sh", "-c", "echo out; echo err >&2; exit 3")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || string(out) != "out\n" || !strings.Contains(ee.Stderr, "err") {
		t.Errorf("run = %q %v", out, err)
	}
}

func TestParseZpoolStatusDraidSpecialDedup(t *testing.T) {
	pools, err := ParseZpoolStatus(fixture(t, "zpool_status_draid_special_dedup.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := pools[0]
	if len(p.Root.Children) != 1 || p.Root.Children[0].Type != "draid" || len(p.Root.Leaves()) != 4 {
		t.Fatalf("data vdevs = %+v", p.Root.Children)
	}
	if len(p.Special) != 1 || p.Special[0].Type != "mirror" || p.Special[0].Class != "special" || len(p.Special[0].Leaves()) != 2 {
		t.Errorf("special = %+v", p.Special)
	}
	if len(p.Dedup) != 1 || p.Dedup[0].Class != "dedup" || len(p.Dedup[0].Leaves()) != 2 {
		t.Errorf("dedup = %+v", p.Dedup)
	}
	// dRAID distributed spares are listed with type dspare.
	if len(p.Spares) != 1 || p.Spares[0].Type != "dspare" || p.Spares[0].State != "AVAIL" {
		t.Errorf("spares = %+v", p.Spares)
	}
}
