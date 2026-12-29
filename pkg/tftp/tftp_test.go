package tftp

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/spf13/viper"
)

func setupDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	viper.Set(config.DataDir, dir)
	viper.Set(config.HardwareMap, "hardware.json")
	viper.Set(config.ServerIP, "192.168.1.10")
	viper.Set(config.ServerHttpPort, 8080)
	if err := hardware.Load(); err != nil {
		t.Fatalf("hardware.Load: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "inner.txt"), []byte("inner"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newHandler builds a request handler the way Start does, reading the
// data dir and server address set up by setupDataDir.
func newHandler(c Config) *handler {
	return &handler{cfg: c.withDefaults()}
}

func readAll(t *testing.T, r io.ReadCloser) string {
	t.Helper()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func TestOpenRequestRejectsTraversal(t *testing.T) {
	dir := setupDataDir(t)
	outside := filepath.Join(filepath.Dir(dir), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("plain.txt", filepath.Join(dir, "inside")); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{})

	for _, name := range []string{
		"../outside.txt",
		"/etc/passwd",
		"sub/../../outside.txt",
		"a/../../x",
		"plain.txt\x00.ipxe",
		"escape",
		"sub",
		"missing.bin",
	} {
		r, err := h.open(name)
		if err == nil {
			readAll(t, r)
			t.Errorf("%q should have been rejected", name)
		}
	}

	for name, want := range map[string]string{
		"plain.txt":     "plain",
		"sub/inner.txt": "inner",
		"inside":        "plain",
	} {
		r, err := h.open(name)
		if err != nil {
			t.Errorf("%q should be served: %v", name, err)
			continue
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%q: got %q want %q", name, got, want)
		}
	}
}

// An absolute --hardwareMap names a file under DataDir (config.DataPath), so
// TFTP must deny it by that DataDir-relative name.
func TestOpenRequestDeniesAbsoluteHardwareMap(t *testing.T) {
	dir := setupDataDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "maps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "maps", "hardware.json"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{HardwareMap: "/maps/hardware.json"})
	for _, name := range []string{"maps/hardware.json", "maps/../maps/hardware.json"} {
		if r, err := h.open(name); err == nil {
			readAll(t, r)
			t.Errorf("%s must not be served over TFTP", name)
		}
	}
}

func TestOpenRequestServesEmbeddedBootFiles(t *testing.T) {
	dir := setupDataDir(t)
	if err := os.WriteFile(filepath.Join(dir, "ipxe.efi"), []byte("STALE ON DISK"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{BootFiles: fstest.MapFS{
		"undionly.kpxe": {Data: []byte("BIOS")},
		"ipxe.efi":      {Data: []byte("EFI")},
		"snponly.efi":   {Data: []byte("SNP")},
	}})

	for name, want := range map[string]string{
		"undionly.kpxe": "BIOS",
		"ipxe.efi":      "EFI",
		"snponly.efi":   "SNP",
	} {
		r, err := h.open(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := readAll(t, r); got != want {
			t.Errorf("%s: got %q want %q", name, got, want)
		}
	}
}

func TestOpenRequestBootFilesFallBackToDataDir(t *testing.T) {
	dir := setupDataDir(t)
	if err := os.WriteFile(filepath.Join(dir, "undionly.kpxe"), []byte("FROM DISK"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{})

	r, err := h.open("undionly.kpxe")
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "FROM DISK" {
		t.Fatalf("got %q", got)
	}
	if _, err := h.open("ipxe.efi"); err == nil {
		t.Fatal("ipxe.efi should be not found without embedded files or a copy in DataDir")
	}
}

func TestOpenRequestNoPxelinux(t *testing.T) {
	setupDataDir(t)
	h := newHandler(Config{})
	for _, name := range []string{
		"pxelinux.cfg/default",
		"pxelinux.cfg/01-aa-bb-cc-dd-ee-ff",
		"pxelinux.0",
		"ldlinux.c32",
	} {
		if r, err := h.open(name); err == nil {
			readAll(t, r)
			t.Errorf("%q should be a file-not-found: pxelinux support was removed", name)
		}
	}
}

func TestOpenRequestBootyIPXEStub(t *testing.T) {
	setupDataDir(t)
	h := newHandler(Config{})
	r, err := h.open("booty.ipxe")
	if err != nil {
		t.Fatal(err)
	}
	got := readAll(t, r)
	want := "#!ipxe\nchain http://192.168.1.10:8080/booty.ipxe?mac=${mac}\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestIPXEScriptRendering(t *testing.T) {
	vars := TemplateVars{
		Server:        "192.168.1.10:8080",
		CoreOSChannel: "stable",
		CoreOSArch:    "x86_64",
		CoreOSVersion: "39.20231101.3.0",
		OSTreeImage:   "ghcr.io/ublue-os/bazzite:stable",
	}

	flatcar := &hardware.Host{MAC: "aa:bb:cc:dd:ee:01", OS: "flatcar"}
	vars.MenuDefault = MenuDefaultForHost(flatcar)
	out := IPXEScript(OSForHost(flatcar), vars)
	if !strings.HasPrefix(out, "#!ipxe\n") || !strings.Contains(out, "kernel http://192.168.1.10:8080/data/flatcar_production_pxe.vmlinuz") {
		t.Fatalf("flatcar script wrong:\n%s", out)
	}
	if !strings.Contains(out, "ignition.config.url=http://192.168.1.10:8080/ignition.json?mac=${mac}") {
		t.Fatalf("flatcar script must pass the client MAC to the ignition fetch:\n%s", out)
	}
	if strings.Contains(out, "[[") || strings.Contains(out, "\n\t") {
		t.Fatalf("flatcar script has placeholders or leading tabs:\n%s", out)
	}

	coreos := &hardware.Host{MAC: "aa:bb:cc:dd:ee:02", OS: "coreos", DoInstall: true, OSTreeImage: vars.OSTreeImage}
	vars.MenuDefault = MenuDefaultForHost(coreos)
	out = IPXEScript(OSForHost(coreos), vars)
	for _, want := range []string{
		"set OSTREE_IMAGE ghcr.io/ublue-os/bazzite:stable",
		"set CONFIGURL http://192.168.1.10:8080/ignition.json?mac=${mac}",
		"set VERSION 39.20231101.3.0",
		"kernel ${BASEURL}/fedora-coreos-${VERSION}-live-kernel-${ARCH}",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("coreos script missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[[") {
		t.Fatalf("coreos script has placeholders:\n%s", out)
	}

	if _, stale := PXEConfig["ublue.ipxe"]; stale {
		t.Fatal("ublue was replaced by bluefin")
	}

	vars.MenuDefault = MenuDefaultForHost(nil)
	out = IPXEScript(OSForHost(nil), vars)
	if !strings.Contains(out, "Unknown Host") || !strings.Contains(out, "${mac}") || strings.Contains(out, "[[") {
		t.Fatalf("unknown script wrong:\n%s", out)
	}

	weird := &hardware.Host{MAC: "aa:bb:cc:dd:ee:03", OS: "templeos"}
	if got := OSForHost(weird); got != DefaultOS {
		t.Fatalf("unknown OS should fall back to %q, got %q", DefaultOS, got)
	}

	for key, tmpl := range PXEConfig {
		if !strings.HasSuffix(key, ".ipxe") {
			t.Errorf("template %q is not an iPXE script; pxelinux configs were removed", key)
		}
		if !strings.HasPrefix(tmpl, "#!ipxe\n") {
			t.Errorf("template %q must start with #!ipxe", key)
		}
		for _, line := range strings.Split(tmpl, "\n") {
			if strings.HasPrefix(line, "\t") {
				t.Errorf("template %q has a leading tab line %q", key, line)
			}
		}
	}
}

func TestBluefinScriptRendering(t *testing.T) {
	const url = "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/bluefin-server-netboot.efi"
	host := &hardware.Host{MAC: "aa:bb:cc:dd:ee:03", OS: "bluefin", DoInstall: true, InstallDisk: "/dev/vda"}
	if got := OSForHost(host); got != "bluefin" {
		t.Fatalf("OSForHost=%q", got)
	}
	for _, sb := range []bool{false, true} {
		out := IPXEScript("bluefin", TemplateVars{Server: "192.168.1.10:8080", Hostname: "srv1", BluefinBootURL: url, SecureBoot: sb})
		for _, want := range []string{
			"#!ipxe\niseq ${platform} pcbios && goto bios ||\niseq ${platform} efi || goto not-efi\n",
			"echo Switch this machine's network boot to UEFI HTTP Boot (IPv4)",
			"echo   " + url + "\n",
			"menu Booty - Bluefin Server: switch to UEFI HTTP Boot - srv1\n",
			"item --key d run-from-disk Boot from disk\n",
			"item --key s shell         iPXE shell\n",
			"choose --timeout ${menu-timeout} --default run-from-disk selected || goto run-from-disk\n",
			":run-from-disk\nexit\n",
			":not-efi\necho Bluefin Server needs UEFI",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("sb=%v: bluefin script missing %q:\n%s", sb, want, out)
			}
		}
		for _, absent := range []string{"[[", "\nkernel ", "\ninitrd ", "install", "inst."} {
			if strings.Contains(out, absent) {
				t.Errorf("sb=%v: bluefin script must not contain %q:\n%s", sb, absent, out)
			}
		}
	}
}

func TestSecureBootScriptVariants(t *testing.T) {
	base := TemplateVars{
		Server:          "192.168.1.10:8080",
		Hostname:        "sb1",
		CoreOSChannel:   "stable",
		CoreOSArch:      "x86_64",
		CoreOSVersion:   "43.20260901.3.0",
		FlatcarCASha256: "ebb170da86aa56bae7abd15214c6ee48171d4bde8bc437400e16752c4925dba2",
		BluefinBootURL:  "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-53/bluefin-server-netboot.efi",
	}
	const (
		shimLine   = "shim http://192.168.1.10:8080/boot/secureboot/fedora/shimx64.efi || goto shell\n"
		caLine     = "echo   CA SHA256: ebb170da86aa56bae7abd15214c6ee48171d4bde8bc437400e16752c4925dba2\n"
		caURL      = "echo   Download:  http://192.168.1.10:8080/boot/secureboot/flatcar-ca.der\n"
		refuseMenu = "menu Booty - Secure Boot: "
	)

	tests := []struct {
		name    string
		os      string
		sb      bool
		trusted bool
		refused bool
		want    []string
		absent  []string
	}{
		{"coreos plain", "coreos", false, false, false, []string{"kernel ${BASEURL}/fedora-coreos"}, []string{"shim ", refuseMenu}},
		{"coreos sb", "coreos", true, false, false, []string{shimLine + "kernel ${BASEURL}/fedora-coreos"}, []string{refuseMenu}},
		{"coreos sb trusted", "coreos", true, true, false, []string{shimLine}, []string{refuseMenu}},
		{"flatcar plain", "flatcar", false, false, false, []string{"kernel http://192.168.1.10:8080/data/flatcar_production_pxe.vmlinuz"}, []string{"shim ", refuseMenu}},
		{"flatcar sb untrusted", "flatcar", true, false, true,
			[]string{
				"echo Booty: this machine reached Booty through Secure Boot, and Flatcar cannot boot that way.\n",
				"--secureBootTrusted=flatcar", caLine, caURL,
				"menu Booty - Secure Boot: Flatcar refused - sb1\n",
				"item --key d run-from-disk Boot from disk\n", "item --key r reboot        Reboot\n", "item --key s shell         iPXE shell\n",
				"choose --timeout ${menu-timeout} --default run-from-disk selected || goto run-from-disk\n",
				"set menu-timeout 30000\n", ":run-from-disk\nexit\n", ":reboot\nreboot\n",
			},
			[]string{"\nkernel ", "\ninitrd ", "Bluefin"}},
		{"flatcar sb trusted", "flatcar", true, true, false, []string{"kernel http://192.168.1.10:8080/data/flatcar_production_pxe.vmlinuz"}, []string{"shim ", refuseMenu}},
		{"bluefin plain", "bluefin", false, false, false, []string{"switch to UEFI HTTP Boot - sb1"}, []string{refuseMenu, "\nkernel "}},
		{"bluefin sb untrusted", "bluefin", true, false, false,
			[]string{"switch to UEFI HTTP Boot - sb1", "/bluefin/aa-bb-cc-dd-ee-53/bluefin-server-netboot.efi"},
			[]string{refuseMenu, "\nkernel ", "CA SHA256"}},
		{"bluefin sb trusted", "bluefin", true, true, false,
			[]string{"switch to UEFI HTTP Boot - sb1"},
			[]string{refuseMenu, "\nkernel ", "CA SHA256"}},
		{"unknown sb", "unknown", true, false, false, []string{"Unknown Host"}, []string{refuseMenu, "shim "}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := base
			v.SecureBoot, v.SecureBootTrustedFlatcar = tc.sb, tc.trusted
			v.MenuDefault = "install"
			if got := SecureBootRefused(tc.os, v); got != tc.refused {
				t.Fatalf("SecureBootRefused=%v want %v", got, tc.refused)
			}
			out := IPXEScript(tc.os, v)
			if !strings.HasPrefix(out, "#!ipxe\n") || strings.Contains(out, "[[") {
				t.Fatalf("bad script:\n%s", out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q:\n%s", want, out)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(out, absent) {
					t.Errorf("must not contain %q:\n%s", absent, out)
				}
			}
			if tc.refused {
				for _, line := range strings.Split(out, "\n") {
					if strings.Contains(line, "${") && !strings.Contains(line, "${menu-timeout}") && !strings.Contains(line, "${selected}") {
						t.Errorf("refusal menu must not expand iPXE variables in prose: %q", line)
					}
				}
			}
		})
	}

	v := base
	v.SecureBoot, v.FlatcarCASha256 = true, ""
	if out := IPXEScript("flatcar", v); !strings.Contains(out, "echo   CA SHA256: (not extracted yet: Booty has not synced a Flatcar release)\n") {
		t.Fatalf("missing fingerprint must be explained:\n%s", out)
	}
}

func TestNonSecureBootRenderingUnchanged(t *testing.T) {
	v := TemplateVars{Server: "192.168.1.10:8080", Hostname: "h", MenuDefault: "run-from-disk", CoreOSChannel: "stable", CoreOSArch: "x86_64", CoreOSVersion: "1"}
	for _, os := range []string{"flatcar", "coreos", "bluefin", "unknown"} {
		plain := IPXEScript(os, v)
		withTrust := v
		withTrust.SecureBootTrustedFlatcar, withTrust.FlatcarCASha256 = true, "ff"
		if got := IPXEScript(os, withTrust); got != plain {
			t.Errorf("%s: SecureBootTrustedFlatcar/FlatcarCASha256 must not change a non-sb render", os)
		}
		if strings.Contains(plain, "shim ") || strings.Contains(plain, "Secure Boot") {
			t.Errorf("%s: non-sb render mentions Secure Boot:\n%s", os, plain)
		}
	}
}

func TestBluefinChainScript(t *testing.T) {
	v := TemplateVars{
		Server: "192.168.1.10:8080", Hostname: "srv1",
		BluefinBootURL:      "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/bluefin-server-netboot.efi",
		BluefinVersion:      "20260927.123",
		BluefinChainURL:     "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/bluefin-server-netboot_20260927.123.efi",
		BluefinChainCmdline: "usrhash=abc rd.systemd.pull=raw:rootdisk:http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/bluefin-server_20260927.123.raw",
	}
	out := IPXEScript("bluefin", v)
	for _, want := range []string{
		"set menu-timeout 5000\n",
		"choose --timeout ${menu-timeout} --default netboot selected || goto run-from-disk\n",
		":netboot\nchain " + v.BluefinChainURL + " " + v.BluefinChainCmdline + " || goto chain-failed\n",
		":run-from-disk\nexit\n", ":shell\nshell\n", ":reboot\nreboot\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[[") {
		t.Fatalf("placeholders:\n%s", out)
	}

	sb := v
	sb.SecureBoot = true
	sb.BluefinReason = []string{"with Secure Boot on, nope."}
	if out := IPXEScript("bluefin", sb); strings.Contains(out, "\nchain ") || !strings.Contains(out, "echo with Secure Boot on, nope.\n") || !strings.Contains(out, "switch to UEFI HTTP Boot") {
		t.Fatalf("Secure Boot never chainloads:\n%s", out)
	}

	installed := v
	installed.BluefinInstalled = true
	if out := IPXEScript("bluefin", installed); out != "#!ipxe\necho Booty: srv1 is an installed Bluefin Server host; booting from disk\nexit\n" {
		t.Fatalf("installed:\n%s", out)
	}
}

func biosVars() TemplateVars {
	const dir = "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/"
	return TemplateVars{
		Server: "192.168.1.10:8080", Hostname: "srv1",
		BluefinBootURL: dir + "bluefin-server-netboot.efi",
		BluefinBIOS: BluefinBIOS{
			Version:    "20260927.123",
			KernelURL:  dir + "bluefin-server-netboot_20260927.123.linux",
			InitrdURLs: []string{dir + "bluefin-server-netboot_20260927.123.ucode", dir + "bluefin-server-netboot_20260927.123.initrd"},
			Cmdline:    "usrhash=abc rd.systemd.pull=raw:rootdisk:" + dir + "bluefin-server_20260927.123.raw",
		},
	}
}

func labels(t *testing.T, script string) {
	t.Helper()
	seen := map[string]bool{}
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, ":") {
			if seen[l] {
				t.Errorf("label %s defined twice:\n%s", l, script)
			}
			seen[l] = true
		}
	}
	for _, l := range strings.Split(script, "\n") {
		if i := strings.Index(l, "goto "); i >= 0 {
			target := strings.Fields(l[i+5:])[0]
			if !strings.HasPrefix(target, "${") && !seen[":"+target] {
				t.Errorf("goto %s has no label:\n%s", target, script)
			}
		}
	}
}

func TestBluefinBIOSFragment(t *testing.T) {
	const dir = "http://192.168.1.10:8080/bluefin/aa-bb-cc-dd-ee-03/"
	for _, chain := range []bool{false, true} {
		v := biosVars()
		if chain {
			v.BluefinChainURL, v.BluefinChainCmdline, v.BluefinVersion = dir+"bluefin-server-netboot_20260927.123.efi", v.BluefinBIOS.Cmdline, "20260927.123"
		}
		out := IPXEScript("bluefin", v)
		labels(t, out)
		for _, want := range []string{
			"#!ipxe\niseq ${platform} pcbios && goto bios ||\n",
			"\n:bios\nset menu-timeout 5000\n:bios-start\nmenu Booty - Bluefin Server 20260927.123 (diskless, BIOS) - srv1\n",
			"item --key n bios-netboot   Boot Bluefin Server 20260927.123 diskless\n",
			"item --key d bios-disk      Boot from disk\n", "item --key s bios-shell     iPXE shell\n", "item --key r bios-reboot    Reboot\n",
			"choose --timeout ${menu-timeout} --default bios-netboot selected || goto bios-disk\n",
			":bios-netboot\ncpuid --ext 29 || goto bios-not64\nimgfree\n" +
				"kernel " + dir + "bluefin-server-netboot_20260927.123.linux usrhash=abc rd.systemd.pull=raw:rootdisk:" + dir + "bluefin-server_20260927.123.raw || goto bios-failed\n" +
				"initrd " + dir + "bluefin-server-netboot_20260927.123.ucode || goto bios-failed\n" +
				"initrd " + dir + "bluefin-server-netboot_20260927.123.initrd || goto bios-failed\n" +
				"boot || goto bios-failed\n",
			":bios-not64\necho Bluefin Server needs a 64-bit (x86-64) CPU",
			":bios-disk\nexit\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("chain=%v: missing %q:\n%s", chain, want, out)
			}
		}
		if strings.Contains(out, "initrd=") || strings.Contains(out, "[[") {
			t.Fatalf("chain=%v:\n%s", chain, out)
		}
	}

	t.Run("without microcode", func(t *testing.T) {
		v := biosVars()
		v.BluefinBIOS.InitrdURLs = v.BluefinBIOS.InitrdURLs[1:]
		out := IPXEScript("bluefin", v)
		if strings.Contains(out, ".ucode") || !strings.Contains(out, "|| goto bios-failed\ninitrd "+dir+"bluefin-server-netboot_20260927.123.initrd || goto bios-failed\nboot") {
			t.Fatalf("%s", out)
		}
	})

	t.Run("Secure Boot does not block BIOS", func(t *testing.T) {
		v := biosVars()
		v.SecureBoot = true
		if out := IPXEScript("bluefin", v); !strings.Contains(out, "\nkernel "+dir) {
			t.Fatalf("%s", out)
		}
	})

	t.Run("pending install is explained and ignored", func(t *testing.T) {
		v := biosVars()
		v.BluefinBIOS.InstallPending, v.BluefinBIOS.InstallDisk = true, "/dev/sda"
		out := IPXEScript("bluefin", v)
		if !strings.Contains(out, ":bios\necho\necho Booty: an install of Bluefin Server to /dev/sda is pending for srv1, but installing\necho needs UEFI (systemd-boot); this BIOS boot runs diskless and installs nothing.\n") || !strings.Contains(out, "--default bios-netboot") {
			t.Fatalf("%s", out)
		}
		v.BluefinBIOS.PreferDisk = true
		if out := IPXEScript("bluefin", v); !strings.Contains(out, "--default bios-disk selected") || !strings.Contains(out, "\nkernel ") {
			t.Fatalf("an installed host defaults to its disk but can still netboot:\n%s", out)
		}
	})

	t.Run("cannot boot", func(t *testing.T) {
		v := biosVars()
		v.BluefinBIOS = BluefinBIOS{Reason: []string{"the UKI is broken."}}
		out := IPXEScript("bluefin", v)
		labels(t, out)
		if strings.Contains(out, "\nkernel ") || strings.Contains(out, "bios-netboot") || !strings.Contains(out, "echo the UKI is broken.\n") || !strings.Contains(out, "--default bios-disk selected") {
			t.Fatalf("%s", out)
		}
	})

	t.Run("installed boots its disk on any platform", func(t *testing.T) {
		v := biosVars()
		v.BluefinInstalled = true
		if out := IPXEScript("bluefin", v); strings.Contains(out, "bios") {
			t.Fatalf("%s", out)
		}
	})
}

func TestOpenRequestDeniesPrivateTrees(t *testing.T) {
	dir := setupDataDir(t)
	for _, name := range []string{"auth/session.key", "cluster/pki/ca.key", "platform/gitea.token", "registry/x", "hardware.json"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := newHandler(Config{})
	for _, name := range []string{"auth/session.key", "auth/../auth/session.key", "cluster/pki/ca.key", "platform/gitea.token", "registry/x", "hardware.json"} {
		if r, err := h.open(name); err == nil {
			readAll(t, r)
			t.Errorf("%s must not be served over TFTP", name)
		}
	}
	if r, err := h.open("plain.txt"); err != nil {
		t.Fatal(err)
	} else {
		readAll(t, r)
	}
}

// TestOpenRequestDeniesLocalPathVolumes checks that TFTP does not serve the
// local-path PersistentVolumes homelab hosts keep in <dataDir>/local-path
// (S7).
func TestOpenRequestDeniesLocalPathVolumes(t *testing.T) {
	dir := setupDataDir(t)
	p := filepath.Join(dir, "local-path", "pvc-1_gitea_gitea-data", "gitea.db")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHandler(Config{})
	for _, name := range []string{"local-path/pvc-1_gitea_gitea-data/gitea.db", "sub/../local-path/pvc-1_gitea_gitea-data/gitea.db", "./local-path/pvc-1_gitea_gitea-data/gitea.db"} {
		if r, err := h.open(name); err == nil {
			readAll(t, r)
			t.Errorf("%s must not be served over TFTP", name)
		} else if !strings.Contains(err.Error(), "is not served") {
			t.Errorf("%s: error %q, want the deny list's \"is not served\"", name, err)
		}
	}
}
