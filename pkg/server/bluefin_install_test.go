package server

import (
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v3_6 "github.com/coreos/ignition/v2/config/v3_6"
	ign36 "github.com/coreos/ignition/v2/config/v3_6/types"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	ign "github.com/jeefy/booty/pkg/ignition"
	"github.com/spf13/viper"
)

// installedNode decodes the Ignition config the live system keeps for
// systemd-sysinstall to store as the installed disk's ignition.config
// credential: its inline files by path and its units by name.
func installedNode(t *testing.T, files map[string]bluefinNodeFile) (ign36.Config, map[string]string, map[string]ign36.Unit) {
	t.Helper()
	f, ok := files["/etc/booty/installed.ign"]
	if !ok {
		t.Fatalf("the live config carries no /etc/booty/installed.ign: %v", files)
	}
	if f.mode != 0o600 || !f.overwrite || f.remote {
		t.Fatalf("/etc/booty/installed.ign is an inline 0600 file: %+v", f)
	}
	cfg, rpt, err := v3_6.Parse([]byte(f.contents))
	if err != nil || rpt.IsFatal() {
		t.Fatalf("Ignition 3.6 rejects the installed config: %v %s\n%s", err, rpt.String(), f.contents)
	}
	inline := map[string]string{}
	for _, file := range cfg.Storage.Files {
		if file.Contents.Source == nil {
			t.Fatalf("%s has no contents", file.Path)
		}
		inline[file.Path] = decodeDataURL(t, *file.Contents.Source)
	}
	units := map[string]ign36.Unit{}
	for _, u := range cfg.Systemd.Units {
		units[u.Name] = u
	}
	return cfg, inline, units
}

func TestBluefinInstallCarriesNodeConfig(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	viper.Set(config.SSHAuthorizedKeys, []string{"ssh-ed25519 AAAA... dogfood"})
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda","extensions":["zfs","k0s"]}`)

	live, files, units := bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
	inst := units[bluefinInstallUnit]
	if inst.Contents == nil {
		t.Fatalf("install unit: %+v", inst)
	}
	if !strings.Contains(*inst.Contents, " --load-credential=ignition.config:/etc/booty/installed.ign /dev/vda\n") {
		t.Fatalf("systemd-sysinstall stores the installed config as the ignition.config credential:\n%s", *inst.Contents)
	}

	cfg, inline, iunits := installedNode(t, files)
	sudoers := files[bluefinSudoersFile]
	if inline["/etc/hostname"] != "srv1\n" || sudoers.contents == "" || inline[bluefinSudoersFile] != sudoers.contents || len(inline) != 2 {
		t.Fatalf("the installed disk keeps the hostname and core's sudoers drop-in as the live system has it, and gets no other file: %v", inline)
	}
	for _, f := range cfg.Storage.Files {
		if f.Path == bluefinSudoersFile && (f.Mode == nil || *f.Mode != sudoers.mode) {
			t.Fatalf("%s keeps the live mode %#o: %+v", f.Path, sudoers.mode, f)
		}
	}
	if len(cfg.Passwd.Users) != 2 {
		t.Fatalf("exactly two users, root and core: %+v", cfg.Passwd.Users)
	}
	root := cfg.Passwd.Users[0]
	if root.Name != "root" || len(root.SSHAuthorizedKeys) != 1 || root.SSHAuthorizedKeys[0] != "ssh-ed25519 AAAA... dogfood" {
		t.Fatalf("root keys: %+v", root)
	}
	if root.PasswordHash == nil || *root.PasswordHash != "*" {
		t.Fatalf("root carries passwordHash \"*\": the image ships it locked, which a PAM-less sshd refuses even for keys: %+v", root)
	}
	var liveCore ign36.PasswdUser
	for _, u := range live.Passwd.Users {
		if u.Name == "core" {
			liveCore = u
		}
	}
	if len(liveCore.SSHAuthorizedKeys) != 1 || !reflect.DeepEqual(cfg.Passwd.Users[1], liveCore) {
		t.Fatalf("the installed disk keeps core exactly as the live system has it (groups, shell, keys), because the SSH actuator logs in as core: %+v, live %+v", cfg.Passwd.Users[1], liveCore)
	}
	if u, ok := iunits["sshd.service"]; !ok || u.Enabled == nil || !*u.Enabled || u.Contents != nil {
		t.Fatalf("the installed disk enables the image's sshd.service: %v", iunits)
	}

	zfs := "zfs_" + bluefinTestVersion + ".raw"
	u, ok := iunits["booty-sysext-zfs.service"]
	if !ok || u.Enabled == nil || !*u.Enabled || u.Contents == nil {
		t.Fatalf("zfs sysext unit: %+v", u)
	}
	source := "http://192.168.1.10:8080/data/bluefin/" + bluefinTestVersion + "/" + zfs
	for _, want := range []string{
		"Wants=network-online.target\n",
		"After=network-online.target\n",
		"After=systemd-sysext.service zfs-load-module.service nvidia-load.service\n",
		"ConditionPathExists=!/var/lib/extensions/" + zfs + "\n",
		"Type=oneshot\n",
		"RemainAfterExit=yes\n",
		"ExecStart=/usr/bin/curl -fsS --retry 10 --retry-delay 3 --retry-all-errors -o /var/lib/extensions/." + zfs + ".booty " + source + "\n",
		"ExecStart=/bin/bash -c 'echo \"" + sha256Hex("ZFS-"+bluefinTestVersion) + "  /var/lib/extensions/." + zfs + ".booty\" | /usr/bin/sha256sum -c -'\n",
		"ExecStart=/usr/bin/mv -f /var/lib/extensions/." + zfs + ".booty /var/lib/extensions/" + zfs + "\n",
		"ExecStart=/usr/bin/systemd-sysext refresh\n",
		"ExecStart=/usr/bin/systemctl daemon-reload\n",
		"ExecStart=/usr/bin/systemctl start --no-block bluefin-sysext-activate.service\n",
		"WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(*u.Contents, want) {
			t.Errorf("zfs sysext unit missing %q:\n%s", want, *u.Contents)
		}
	}
	unit := *u.Contents
	refresh := strings.Index(unit, "ExecStart=/usr/bin/systemd-sysext refresh\n")
	reload := strings.Index(unit, "ExecStart=/usr/bin/systemctl daemon-reload\n")
	activate := strings.Index(unit, "ExecStart=/usr/bin/systemctl start --no-block bluefin-sysext-activate.service\n")
	if refresh < 0 || reload < refresh || activate < reload || strings.LastIndex(unit, "ExecStart=") != activate {
		t.Errorf("on the first boot bluefin-sysext-activate was skipped before the merge, so the unit refreshes, reloads, then starts it again as its last step:\n%s", unit)
	}
	if strings.Contains(unit, "modprobe") || strings.Contains(unit, "start --no-block multi-user.target") {
		t.Errorf("on the first boot bluefin-sysext-activate was skipped before the merge; the unit starts it again, never modprobe (zfs loads only through bluefin-sysext-modules) nor a re-request of multi-user.target:\n%s", unit)
	}
	if r := do(t, http.MethodGet, strings.Replace(source, "http://192.168.1.10:8080", srv.URL, 1), ""); r.status != 200 || sha256Hex(r.body) != sha256Hex("ZFS-"+bluefinTestVersion) {
		t.Fatalf("the source serves the bytes the unit checks: %+v", r)
	}
	if len(iunits) != 2 {
		t.Fatalf("sshd and the zfs unit only: k0s and Booty's own units stay on the live system: %v", iunits)
	}

	viper.Set(config.Builtin, "none")
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda"}`)
	_, files, units = bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
	if _, ok := files["/etc/booty/installed.ign"]; ok {
		t.Fatalf("nothing to carry, no installed config: %v", files)
	}
	if inst := units[bluefinInstallUnit]; inst.Contents == nil || strings.Contains(*inst.Contents, "--load-credential") {
		t.Fatalf("nothing to carry, no credential: %+v", inst)
	}
}

// unitAfterLines are the After= lines of a unit, in order.
func unitAfterLines(contents string) []string {
	var after []string
	for line := range strings.SplitSeq(contents, "\n") {
		if strings.HasPrefix(line, "After=") {
			after = append(after, line)
		}
	}
	return after
}

// TestBluefinInstallFetchesSysextsOneAtATime checks that the installed
// disk's sysext units run one at a time in name order: each comes after
// bluefin-sysext-activate.service and after every earlier carried unit, so
// no refresh unmerges /usr while an earlier sysext's module load reads it.
// k0s and a name the release lacks are never carried, so never named.
func TestBluefinInstallFetchesSysextsOneAtATime(t *testing.T) {
	base := []string{
		"After=network-online.target",
		"After=systemd-sysext.service zfs-load-module.service nvidia-load.service",
		"After=bluefin-sysext-activate.service",
	}
	for _, tc := range []struct {
		name   string
		nvidia bool
		exts   string
		want   [][2]string // unit, the After= line naming the earlier units ("" for none)
	}{
		{
			name: "one carried extension",
			exts: `["zfs","k0s"]`,
			want: [][2]string{{"booty-sysext-zfs.service", ""}},
		},
		{
			name: "two carried extensions",
			exts: `["zfs","kubestellar","k0s"]`,
			want: [][2]string{
				{"booty-sysext-kubestellar.service", ""},
				{"booty-sysext-zfs.service", "After=booty-sysext-kubestellar.service"},
			},
		},
		{
			name: "a name the release lacks is skipped",
			exts: `["zfs","kubestellar","k0s","nvidia-container-toolkit"]`,
			want: [][2]string{
				{"booty-sysext-kubestellar.service", ""},
				{"booty-sysext-zfs.service", "After=booty-sysext-kubestellar.service"},
			},
		},
		{
			name:   "four carried extensions",
			nvidia: true,
			exts:   `["zfs","kubestellar","k0s","nvidia-open-595","nvidia-container-toolkit"]`,
			want: [][2]string{
				{"booty-sysext-kubestellar.service", ""},
				{"booty-sysext-nvidia-container-toolkit.service", "After=booty-sysext-kubestellar.service"},
				{"booty-sysext-nvidia-open-595.service", "After=booty-sysext-kubestellar.service booty-sysext-nvidia-container-toolkit.service"},
				{"booty-sysext-zfs.service", "After=booty-sysext-kubestellar.service booty-sysext-nvidia-container-toolkit.service booty-sysext-nvidia-open-595.service"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newTestServer(t)
			installBluefinFixture(t, dir)
			if tc.nvidia {
				addNvidiaSysexts(t, dir, bluefinTestVersion)
			}
			register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda","extensions":`+tc.exts+`}`)

			_, files, _ := bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
			cfg, _, _ := installedNode(t, files)
			var got []ign36.Unit
			for _, u := range cfg.Systemd.Units {
				if strings.HasPrefix(u.Name, "booty-sysext-") {
					got = append(got, u)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("want the units %v in that order, got %+v", tc.want, got)
			}
			for i, w := range tc.want {
				u := got[i]
				if u.Name != w[0] || u.Contents == nil {
					t.Fatalf("unit %d: want %s, got %+v", i, w[0], u)
				}
				want := slices.Clone(base)
				if w[1] != "" {
					want = append(want, w[1])
				}
				if after := unitAfterLines(*u.Contents); !slices.Equal(after, want) {
					t.Errorf("%s: After= lines\n got %q\nwant %q\n%s", u.Name, after, want, *u.Contents)
				}
				if strings.Contains(*u.Contents, "booty-sysext-k0s") {
					t.Errorf("%s names k0s, which is never carried:\n%s", u.Name, *u.Contents)
				}
			}
		})
	}
}

// bluefinLinkLines prints Ignition links as "path -> target overwrite=X
// hard=Y" (an unset field prints as <nil>), to compare and report them.
func bluefinLinkLines(links []ign36.Link) []string {
	lines := []string{}
	for _, l := range links {
		target, overwrite, hard := "<nil>", "<nil>", "<nil>"
		if l.Target != nil {
			target = *l.Target
		}
		if l.Overwrite != nil {
			overwrite = strconv.FormatBool(*l.Overwrite)
		}
		if l.Hard != nil {
			hard = strconv.FormatBool(*l.Hard)
		}
		lines = append(lines, l.Path+" -> "+target+" overwrite="+overwrite+" hard="+hard)
	}
	return lines
}

// TestBluefinZFSHostsImportPoolsAtBoot checks that a host with the zfs
// extension gets the two links `systemctl enable zfs-import-cache.service
// zfs-import.target` makes, on the live system and on the installed disk,
// so the pools in /etc/zfs/zpool.cache are imported at every boot, and
// that a host without zfs gets none (Z15).
func TestBluefinZFSHostsImportPoolsAtBoot(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	zfsLinks := []string{
		"/etc/systemd/system/zfs-import.target.wants/zfs-import-cache.service -> /usr/lib/systemd/system/zfs-import-cache.service overwrite=true hard=false",
		"/etc/systemd/system/zfs.target.wants/zfs-import.target -> /usr/lib/systemd/system/zfs-import.target overwrite=true hard=false",
	}
	for _, tc := range []struct {
		exts string
		want []string
	}{
		{exts: `["zfs","k0s"]`, want: zfsLinks},
		{exts: `["kubestellar","k0s"]`, want: []string{}},
	} {
		register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda","extensions":`+tc.exts+`}`)
		live, files, _ := bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
		if got := bluefinLinkLines(live.Storage.Links); !slices.Equal(got, tc.want) {
			t.Errorf("extensions %s: the live system's links\n got %q\nwant %q", tc.exts, got, tc.want)
		}
		installed, _, _ := installedNode(t, files)
		if got := bluefinLinkLines(installed.Storage.Links); !slices.Equal(got, tc.want) {
			t.Errorf("extensions %s: the installed disk's links\n got %q\nwant %q", tc.exts, got, tc.want)
		}
	}
}

// TestBluefinInstallUnitReportsThenReboots pins what booty-install.service
// does once the disk is written (P9): systemd-sysinstall runs with
// --reboot=no, the unit then reports the finished install to Booty, and it
// reboots through SuccessAction=reboot. A oneshot runs its ExecStart lines
// in order and stops at the first that fails, so the report runs only
// after systemd-sysinstall exited 0. The report's '-' keeps a report Booty
// never got from failing the unit, so the host still reboots into its
// disk. A failed systemd-sysinstall fails the unit, which then neither
// reports nor reboots: no Restart=, FailureAction= or OnFailure=.
// RemainAfterExit would keep the unit active, and SuccessAction= would
// then never fire.
func TestBluefinInstallUnitReportsThenReboots(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda"}`)

	_, _, units := bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
	inst := units[bluefinInstallUnit]
	if inst.Contents == nil {
		t.Fatalf("install unit: %+v", inst)
	}
	unit := *inst.Contents
	var execs []string
	for line := range strings.SplitSeq(unit, "\n") {
		if strings.HasPrefix(line, "ExecStart") {
			execs = append(execs, line)
		}
	}
	want := []string{
		"ExecStart=/usr/bin/systemd-sysinstall --erase=yes --confirm=no --variables=yes --reboot=no --definitions=/run/bluefin/boot/bluefin/repart.d --kernel=/run/bluefin/boot/EFI/Linux/bluefin-server-" + bluefinTestVersion + ".efi --load-credential=ignition.config:/etc/booty/installed.ign /dev/vda",
		"ExecStart=-/usr/bin/curl -fsS --max-time 10 --retry 5 --retry-connrefused -X POST http://192.168.1.10:8080/bluefin/" + bluefinDashMAC + "/installed?disk=/dev/vda",
	}
	if !slices.Equal(execs, want) {
		t.Errorf("systemd-sysinstall without rebooting, then the report, nothing else:\n got %q\nwant %q", execs, want)
	}
	for _, line := range []string{"Type=oneshot", "SuccessAction=reboot", "Wants=network-online.target", "After=network-online.target run-bluefin-boot.mount"} {
		if !slices.Contains(strings.Split(unit, "\n"), line) {
			t.Errorf("install unit lacks %q:\n%s", line, unit)
		}
	}
	for _, bad := range []string{"--reboot=yes", "RemainAfterExit", "Restart=", "FailureAction", "OnFailure", "systemctl reboot"} {
		if strings.Contains(unit, bad) {
			t.Errorf("install unit carries %q:\n%s", bad, unit)
		}
	}
}

// TestBluefinInstallUnitReportMarksInstalled ties the unit to the server
// (P9): the URL booty-install.service POSTs after systemd-sysinstall is the
// one handleBluefinInstalled answers, so under --doInstallClearOn=next-boot
// and booted an install cycle far shorter than --installMinDuration marks
// the host installed, and its next netboot is sent to the disk. The unit
// reports with every --builtin set, as it is rendered without one. The
// URL names the disk; systemd expands % specifiers in ExecStart, so the
// unit doubles the '%' of its escapes and systemd undoes that.
func TestBluefinInstallUnitReportMarksInstalled(t *testing.T) {
	for _, tc := range []struct{ name, mode, builtin, disk, url string }{
		{"next-boot", config.ClearOnNextBoot, config.DefaultBuiltin, "/dev/vda", "/installed?disk=/dev/vda"},
		{"booted", config.ClearOnBooted, config.DefaultBuiltin, "/dev/vda", "/installed?disk=/dev/vda"},
		{"next-boot with --builtin=none", config.ClearOnNextBoot, "none", "/dev/vda", "/installed?disk=/dev/vda"},
		{"booted with a by-id disk", config.ClearOnBooted, config.DefaultBuiltin, "/dev/disk/by-id/ata-QEMU_HARDDISK+#LAB1", "/installed?disk=/dev/disk/by-id/ata-QEMU_HARDDISK%%2B%%23LAB1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newTestServer(t)
			installBluefinFixture(t, dir)
			viper.Set(config.DoInstallClearOn, tc.mode)
			viper.Set(config.InstallMinDuration, time.Hour)
			viper.Set(config.Builtin, tc.builtin)
			register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"`+tc.disk+`"}`)

			// The install boot: UKI, the node config carrying the unit
			// and, when the booted fragment is built in, POST /booted.
			// Without it the report alone marks the host installed.
			booted := slices.Contains(strings.Split(tc.builtin, ","), ign.FeatureBooted)
			bluefinInstallBoot(t, srv.URL, booted)
			_, _, all := bluefinNodeAll(t, srv.URL, bluefinMAC, "?preview=1")
			if _, ok := all[ign.BootedUnitName]; ok != booted {
				t.Fatalf("--builtin=%s: node config carries %s = %v, want %v", tc.builtin, ign.BootedUnitName, ok, booted)
			}
			_, _, units := bluefinNode(t, srv.URL, bluefinMAC, "?preview=1")
			inst := units[bluefinInstallUnit]
			if inst.Contents == nil {
				t.Fatalf("install unit: %+v", inst)
			}
			var report string
			for line := range strings.SplitSeq(*inst.Contents, "\n") {
				if strings.HasPrefix(line, "ExecStart=-/usr/bin/curl ") {
					fields := strings.Fields(line)
					report = fields[len(fields)-1]
				}
			}
			const unitServer = "http://192.168.1.10:8080"
			if want := unitServer + "/bluefin/" + bluefinDashMAC + tc.url; report != want {
				t.Fatalf("install unit reports to %q, want %q:\n%s", report, want, *inst.Contents)
			}
			if h, _ := hardware.Get(bluefinMAC); !h.DoInstall || h.Installed() {
				t.Fatalf("the install boot alone leaves the install pending: %+v", h)
			}

			// systemd-sysinstall exited 0 seconds later: the unit reports,
			// with the URL systemd passes curl.
			sent := strings.ReplaceAll(strings.TrimPrefix(report, unitServer), "%%", "%")
			if r := do(t, http.MethodPost, srv.URL+sent, ""); r.status != 200 {
				t.Fatalf("POST %s = %d %s, want 200", sent, r.status, r.body)
			}
			if h, _ := hardware.Get(bluefinMAC); h.DoInstall || !h.Installed() {
				t.Fatalf("the report marks the host installed: %+v", h)
			}
			// The reboot's netboot, well inside --installMinDuration, gets
			// no install: the firmware boots the disk.
			if r := do(t, http.MethodGet, srv.URL+bluefinBootPath, ""); r.status != 404 {
				t.Fatalf("the netboot after the report = %d %s, want 404", r.status, r.body)
			}
		})
	}
}
