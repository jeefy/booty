package server

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/spf13/viper"
)

const (
	// bluefinInstalledRoute is the report's path, which the audit log
	// records; bluefinInstalledPath adds the disk the install wrote.
	bluefinInstalledRoute = "/bluefin/" + bluefinDashMAC + "/installed"
	bluefinInstalledPath  = bluefinInstalledRoute + "?disk=/dev/vda"
)

// bluefinInstallBoot runs the live install boot's requests the way the lab
// journal shows them: the firmware's UKI fetch (stamps installServedAt and
// the IP), the initrd's bluefin-node.ign and, when booted (the node config
// carries booty-booted.service), the live system's POST /booted.
func bluefinInstallBoot(t *testing.T, srvURL string, booted bool) {
	t.Helper()
	if r := do(t, http.MethodGet, srvURL+bluefinBootPath, ""); r.status != 200 {
		t.Fatalf("install boot UKI: %+v", r)
	}
	if r := do(t, http.MethodGet, srvURL+bluefinNodePath, ""); r.status != 200 {
		t.Fatalf("install boot node config: %+v", r)
	}
	if !booted {
		return
	}
	if r := do(t, http.MethodPost, srvURL+"/booted?mac="+bluefinMAC, ""); r.status != 200 {
		t.Fatalf("install boot POST /booted: %+v", r)
	}
}

// TestBluefinInstalledReport: booty-install.service POSTs
// /bluefin/<mac>/installed?disk=<disk> once systemd-sysinstall has written
// the disk, then reboots. Under --doInstallClearOn=next-boot and booted
// that report, not the time since the install boot, marks the host
// installed, so an install cycle shorter than --installMinDuration no
// longer installs again forever (P9). Under ignition the Ignition fetch
// already did, so the report changes nothing. It counts only while an
// install of that disk was served and is still wanted, from whatever
// address it comes, and every report is audited.
func TestBluefinInstalledReport(t *testing.T) {
	const installing = `{"mac":"` + bluefinMAC + `","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda"}`
	for _, tc := range []struct {
		name   string
		mode   string
		host   string // registered before the boot; "" registers nothing
		boot   bool   // run the install boot before the report
		setup  func(t *testing.T)
		path   string // the report's path; "" is bluefinInstalledPath
		status int
		// installed is the state after the report: mode installed with
		// doInstall cleared; otherwise the host must be as before.
		installed bool
		// netboot is the status of the UKI fetch right after the report.
		netboot int
		log     string
	}{
		{name: "next-boot marks the host installed", mode: config.ClearOnNextBoot, host: installing, boot: true, status: 200, installed: true, netboot: 404, log: `trigger="install reported success"`},
		{name: "booted marks the host installed", mode: config.ClearOnBooted, host: installing, boot: true, status: 200, installed: true, netboot: 404, log: `trigger="install reported success"`},
		{
			name: "a reinstall of an installed host", mode: config.ClearOnNextBoot, boot: true, status: 200, installed: true, netboot: 404, log: `trigger="install reported success"`,
			host: `{"mac":"` + bluefinMAC + `","hostname":"srv1","os":"bluefin","mode":"installed","doInstall":true,"installDisk":"/dev/vda"}`,
		},
		{
			// The live system may have another address than the one its
			// install boot's fetches recorded.
			name: "a report from another address counts too", mode: config.ClearOnNextBoot, host: installing, boot: true, status: 200, installed: true, netboot: 404, log: `trigger="install reported success"`,
			setup: func(t *testing.T) {
				if _, err := hardware.Update(bluefinMAC, func(h *hardware.Host) { h.IP = "10.77.0.99" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "ignition already counted the install at the Ignition fetch", mode: config.ClearOnIgnition, host: installing, boot: true, status: 200, installed: true, netboot: 404, log: "already installed"},
		{name: "ignition leaves an install it has not counted alone", mode: config.ClearOnIgnition, host: installing, status: 200, netboot: 200, log: "counts the install at the Ignition fetch"},
		{
			// An edit that sends the whole record back keeps
			// installServedAt; the report is about the disk it was
			// rendered with.
			name: "a report for a disk the host no longer installs to", mode: config.ClearOnNextBoot, host: installing, boot: true, status: 409, netboot: 200, log: `installDisk=/dev/vdb`,
			setup: func(t *testing.T) {
				if _, err := hardware.Update(bluefinMAC, func(h *hardware.Host) { h.InstallDisk = "/dev/vdb" }); err != nil {
					t.Fatal(err)
				}
			},
		},
		{name: "a report without a disk", mode: config.ClearOnNextBoot, host: installing, boot: true, path: bluefinInstalledRoute, status: 409, netboot: 200, log: "not pending"},
		{name: "a preview", mode: config.ClearOnNextBoot, host: installing, boot: true, path: bluefinInstalledPath + "&preview=1", status: 400, netboot: 200},
		{name: "a host without doInstall", mode: config.ClearOnNextBoot, host: `{"mac":"` + bluefinMAC + `","hostname":"srv1","os":"bluefin"}`, boot: true, status: 409, netboot: 200, log: "not pending"},
		{name: "doInstall without installDisk", mode: config.ClearOnBooted, host: `{"mac":"` + bluefinMAC + `","hostname":"srv1","os":"bluefin","doInstall":true}`, boot: true, status: 409, netboot: 200, log: "not pending"},
		{name: "an install that was never served", mode: config.ClearOnNextBoot, host: installing, status: 409, netboot: 200, log: "not pending"},
		{name: "an unknown MAC", mode: config.ClearOnNextBoot, status: 404, netboot: 404},
		{
			name: "an unknown MAC under --autoRegister=bluefin", mode: config.ClearOnNextBoot, status: 404,
			setup: func(t *testing.T) { viper.Set(config.AutoRegister, "bluefin") },
		},
		{name: "a Flatcar host", mode: config.ClearOnNextBoot, host: `{"mac":"` + bluefinMAC + `","hostname":"srv1","os":"flatcar","doInstall":true}`, status: 404, netboot: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := newTestServer(t)
			installBluefinFixture(t, dir)
			viper.Set(config.DoInstallClearOn, tc.mode)
			viper.Set(config.InstallMinDuration, 3*time.Minute)
			if tc.host != "" {
				register(t, srv.URL, tc.host)
			}
			if tc.boot {
				bluefinInstallBoot(t, srv.URL, true)
			}
			if tc.setup != nil {
				tc.setup(t)
			}
			before, registered := hardware.Get(bluefinMAC)
			path := tc.path
			if path == "" {
				path = bluefinInstalledPath
			}

			logs := captureLogs(t)
			r := do(t, http.MethodPost, srv.URL+path, "")
			if r.status != tc.status {
				t.Fatalf("POST installed = %d %s, want %d", r.status, r.body, tc.status)
			}
			if want := map[bool]string{true: `{"status":"ok"}`, false: `"error":`}[tc.status == 200]; !strings.Contains(r.body, want) {
				t.Errorf("body %s, want it to contain %s", r.body, want)
			}
			if tc.log != "" && !strings.Contains(logs.String(), tc.log) {
				t.Errorf("the report logs %q:\n%s", tc.log, logs)
			}
			// The route is public, so the middleware audits none of it:
			// the handler records every report, anonymous.
			result := map[bool]string{true: "ok", false: "error"}[tc.status == 200]
			want := `"method":"POST","route":"` + bluefinInstalledRoute + `","target":"mac=` + bluefinMAC + `","status":` + strconv.Itoa(tc.status) + `,"result":"` + result + `"`
			if a := do(t, http.MethodGet, srv.URL+"/auth/audit?route="+bluefinInstalledRoute, ""); a.status != 200 || !strings.Contains(a.body, want) || !strings.Contains(a.body, `"auth":"anonymous"`) {
				t.Errorf("the audit log has the report as %s:\n%d %s", want, a.status, a.body)
			}

			h, ok := hardware.Get(bluefinMAC)
			switch {
			case !registered:
				if ok || len(hardware.Snapshot().UnknownHosts) != 0 {
					t.Fatalf("a report for an unknown MAC registers nothing and observes nothing: %+v %v", h, hardware.Snapshot().UnknownHosts)
				}
			case tc.installed:
				if h.DoInstall || !h.Installed() || h.InstallServedAt != "" {
					t.Fatalf("the report leaves the host installed: %+v", h)
				}
			default:
				if h.DoInstall != before.DoInstall || h.Mode != before.Mode || h.InstallServedAt != before.InstallServedAt {
					t.Fatalf("a refused report changes nothing:\n got %+v\nwant %+v", h, before)
				}
			}
			if registered && (h.IP != before.IP || h.Booted != before.Booted) {
				t.Errorf("the report is not a boot: it stamps neither the IP nor booted:\n got %+v\nwant %+v", h, before)
			}

			if tc.netboot != 0 {
				if r := do(t, http.MethodGet, srv.URL+bluefinBootPath, ""); r.status != tc.netboot {
					t.Fatalf("the netboot right after the report = %d %s, want %d", r.status, r.body, tc.netboot)
				}
			}
			if tc.installed && tc.status == 200 {
				hw, _ := net.ParseMAC(bluefinMAC)
				if url, handled := BluefinHTTPBoot(hw); url != "" || !handled {
					t.Fatalf("DHCP offers an installed host nothing: %q %v", url, handled)
				}
				// The unit may report again (a retry whose first answer was
				// lost): that changes nothing and is still a success.
				if r := do(t, http.MethodPost, srv.URL+path, ""); r.status != 200 {
					t.Fatalf("a repeated report = %d %s, want 200", r.status, r.body)
				}
				if h, _ := hardware.Get(bluefinMAC); h.DoInstall || !h.Installed() {
					t.Fatalf("a repeated report leaves the host installed: %+v", h)
				}
			}
		})
	}
}

// TestBluefinInstalledReportMethods: the report is a POST to the URL the
// install unit is given; GET and HEAD of the name answer 405 (and are not
// audited), and the other /bluefin/ names still refuse POST.
func TestBluefinInstalledReportMethods(t *testing.T) {
	srv, dir := newTestServer(t)
	if got, want := bluefinInstalledURL(bluefinMAC, "/dev/vda"), "http://192.168.1.10:8080"+bluefinInstalledPath; got != want {
		t.Fatalf("install report URL %q, want %q", got, want)
	}
	installBluefinFixture(t, dir)
	viper.Set(config.DoInstallClearOn, config.ClearOnNextBoot)
	const odd = "/dev/disk/by-id/ata-QEMU_HARDDISK+#1&x=%41"
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda"}`)
	bluefinInstallBoot(t, srv.URL, true)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, bluefinInstalledPath},
		{http.MethodPut, bluefinInstalledPath},
		{http.MethodPost, bluefinBootPath},
		{http.MethodPost, bluefinNodePath},
	} {
		if r := do(t, c.method, srv.URL+c.path, ""); r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d %s, want 405", c.method, c.path, r.status, r.body)
		}
	}
	if resp := head(t, srv.URL+bluefinInstalledPath); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("HEAD installed = %d, want 405", resp.StatusCode)
	}
	if h, _ := hardware.Get(bluefinMAC); !h.DoInstall || h.Installed() {
		t.Fatalf("only a POST reports: %+v", h)
	}
	if a := do(t, http.MethodGet, srv.URL+"/auth/audit?route="+bluefinInstalledRoute, ""); !strings.Contains(a.body, `"entries":[]`) {
		t.Fatalf("a 405 is not audited: %s", a.body)
	}
	// The disk survives the URL whatever it is named: the unit's URL for
	// an odd one is taken as that disk.
	if _, err := hardware.Update(bluefinMAC, func(h *hardware.Host) { h.InstallDisk = odd }); err != nil {
		t.Fatal(err)
	}
	u := strings.TrimPrefix(bluefinInstalledURL(bluefinMAC, odd), "http://192.168.1.10:8080")
	// The colon form of the MAC is accepted like on every /bluefin/ name.
	if r := do(t, http.MethodPost, srv.URL+strings.Replace(u, bluefinDashMAC, bluefinMAC, 1), ""); r.status != 200 {
		t.Fatalf("POST %s = %d %s", u, r.status, r.body)
	}
	if h, _ := hardware.Get(bluefinMAC); h.DoInstall || !h.Installed() {
		t.Fatalf("the report of the odd disk marks the host installed: %+v", h)
	}
}

// TestBluefinInstalledReportUnderOIDC: the install boot carries no
// credentials, so with --oidcIssuer the report works anonymously, like the
// rest of /bluefin/ and POST /booted, and is audited as anonymous.
func TestBluefinInstalledReportUnderOIDC(t *testing.T) {
	e := newAuthEnv(t)
	installBluefinFixture(t, viper.GetString(config.DataDir))
	viper.Set(config.DoInstallClearOn, config.ClearOnNextBoot)
	viper.Set(config.InstallMinDuration, 3*time.Minute)
	if st, body := e.do(t, "POST", "/register", e.tokens[auth.RoleOperator], map[string]any{"mac": bluefinMAC, "hostname": "srv1", "os": "bluefin", "doInstall": true, "installDisk": "/dev/vda"}); st != 200 {
		t.Fatalf("register = %d %s", st, body)
	}
	if st, body := e.do(t, "GET", bluefinBootPath, "", nil); st != 200 {
		t.Fatalf("anonymous install boot = %d %s", st, body)
	}
	if st, body := e.do(t, "POST", bluefinInstalledPath, "", nil); st != 200 {
		t.Fatalf("anonymous report = %d %s, want 200", st, body)
	}
	if h, _ := hardware.Get(bluefinMAC); h.DoInstall || !h.Installed() {
		t.Fatalf("the anonymous report marks the host installed: %+v", h)
	}
	if st, body := e.do(t, "GET", bluefinBootPath, "", nil); st != 404 {
		t.Fatalf("the netboot after the report = %d %s, want 404", st, body)
	}
	if st, body := e.do(t, "GET", "/auth/audit?route="+bluefinInstalledRoute, e.tokens[auth.RoleAdmin], nil); st != 200 || !strings.Contains(body, `"user":"","role":"none","method":"POST"`) ||
		!strings.Contains(body, `"target":"mac=`+bluefinMAC+`","status":200,"result":"ok"`) || !strings.Contains(body, `"auth":"anonymous"`) {
		t.Fatalf("the audit log has the anonymous report: %d %s", st, body)
	}
}

// TestMarkBluefinInstalledIf: the check runs again on the record being
// written, so a report that an edit of the host overtook marks nothing.
func TestMarkBluefinInstalledIf(t *testing.T) {
	srv, _ := newTestServer(t)
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin","doInstall":true,"installDisk":"/dev/vda","installServedAt":"2026-01-02T03:04:05Z"}`)
	var seen string
	h, err := markBluefinInstalledIf(bluefinMAC, "test", func(h *hardware.Host) bool { seen = h.InstallDisk; return false })
	if !errors.Is(err, errBluefinInstallChanged) || h != nil || seen != "/dev/vda" {
		t.Fatalf("a failed check = %+v, %v (saw %q), want nil, errBluefinInstallChanged", h, err, seen)
	}
	if h, _ := hardware.Get(bluefinMAC); !h.DoInstall || h.Installed() || h.InstallServedAt == "" {
		t.Fatalf("a failed check leaves the host alone: %+v", h)
	}
	if h, err := markBluefinInstalledIf(bluefinMAC, "test", func(*hardware.Host) bool { return true }); err != nil || h == nil || h.DoInstall || !h.Installed() || h.InstallServedAt != "" {
		t.Fatalf("a passed check marks the host installed: %+v, %v", h, err)
	}
	if h, err := markBluefinInstalledIf("aa:bb:cc:dd:ee:99", "test", func(*hardware.Host) bool { return true }); !errors.Is(err, hardware.ErrNotFound) || h != nil {
		t.Fatalf("an unregistered host = %+v, %v, want nil, ErrNotFound", h, err)
	}
}
