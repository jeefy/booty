package bootstrap

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/platform"
)

// controllerExecStart is `systemctl show -P ExecStart k0scontroller.service`
// for pkg/platform's SoloControllerUnit under the var-lib layout.
var controllerExecStart = "{ path=" + platform.VarLib.K0sBin() + " ; argv[]=" + platform.VarLib.K0sBin() +
	" controller -c /etc/k0s/k0s.yaml --enable-worker --no-taints --disable-components=helm,autopilot ; ignore_errors=no ;" +
	" start_time=[Tue 2026-12-22 10:00:00 UTC] ; stop_time=[n/a] ; pid=1234 ; code=(null) ; status=0/0 }\n"

func TestExecStartPaths(t *testing.T) {
	for _, tc := range []struct {
		name, show string
		want       []string
	}{
		{"one entry", controllerExecStart, []string{platform.VarLib.K0sBin()}},
		{"two entries", "{ path=/usr/bin/true ; argv[]=/usr/bin/true ; ignore_errors=no }\n{ path=/usr/bin/false ; argv[]=/usr/bin/false ; ignore_errors=yes }\n", []string{"/usr/bin/true", "/usr/bin/false"}},
		{"no ExecStart", "\n", nil},
		{"path only in argv", "{ argv[]=/bin/echo path=/x ; ignore_errors=no }\n", nil},
	} {
		got := ExecStartPaths(tc.show)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: ExecStartPaths = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExecStartProblem(t *testing.T) {
	k0s := platform.VarLib.K0sBin()
	if err := ExecStartProblem(controllerExecStart, k0s); err != nil {
		t.Errorf("var-lib controller: %v", err)
	}
	usrLocal := strings.ReplaceAll(controllerExecStart, k0s, platform.UsrLocal.K0sBin())
	for name, show := range map[string]string{
		"usr-local": usrLocal,
		"none":      "",
		"two":       controllerExecStart + controllerExecStart,
	} {
		err := ExecStartProblem(show, k0s)
		if err == nil {
			t.Errorf("%s: ExecStartProblem = nil, want an error", name)
			continue
		}
		if !strings.Contains(err.Error(), k0s) {
			t.Errorf("%s: error %q does not name %s", name, err, k0s)
		}
	}
}

func TestHealthProbeScripts(t *testing.T) {
	if !strings.HasPrefix(HealthProbeUnit, "booty-lab-") || !strings.HasSuffix(HealthProbeUnit, ".service") {
		t.Errorf("HealthProbeUnit %q must be a booty-lab-* service", HealthProbeUnit)
	}
	fail := FailUnitScript(HealthProbeUnit)
	for _, want := range []string{
		"systemctl reset-failed " + HealthProbeUnit + " 2>/dev/null || true\n",
		"systemd-run --quiet --unit=" + HealthProbeUnit + " -p Type=oneshot /bin/false || true\n",
		"if systemctl is-failed --quiet " + HealthProbeUnit + "; then\n",
	} {
		if !strings.Contains(fail, want) {
			t.Errorf("FailUnitScript lacks %q:\n%s", want, fail)
		}
	}
	reset := ResetFailedScript(HealthProbeUnit)
	if want := "if systemctl is-failed --quiet " + HealthProbeUnit + "; then\n  systemctl reset-failed " + HealthProbeUnit + "\nfi\n"; reset != want {
		t.Errorf("ResetFailedScript =\n%s\nwant\n%s", reset, want)
	}
	if got, want := HealthReportScript(), "systemctl start "+platform.NodeHealthUnit; got != want {
		t.Errorf("HealthReportScript = %q, want %q", got, want)
	}
	for name, s := range map[string]string{"FailUnitScript": fail, "ResetFailedScript": reset, "HealthReportScript": HealthReportScript()} {
		for _, tool := range []string{"awk", "find", "xargs", "ping", "smartctl"} {
			if strings.Contains(s, tool) {
				t.Errorf("%s uses %s, which Bluefin Server nodes may lack", name, tool)
			}
		}
	}
}

func TestFailedUnitsProblem(t *testing.T) {
	report := func(raw string) *hardware.Health {
		t.Helper()
		var h hardware.Health
		if err := json.Unmarshal([]byte(raw), &h); err != nil {
			t.Fatal(err)
		}
		return &h
	}
	unit := HealthProbeUnit
	listed := report(`{"failedUnits":["other.service","` + unit + `"]}`)
	empty := report(`{"failedUnits":[]}`)
	null := report(`{"failedUnits":null}`)
	for _, tc := range []struct {
		name   string
		h      *hardware.Health
		listed bool
		want   string // "" for no problem, else a substring of the error
	}{
		{"listed", listed, true, ""},
		{"empty when listed wanted", empty, true, "does not list " + unit},
		{"no report", nil, true, "no health report"},
		{"empty", empty, false, ""},
		{"still listed", listed, false, `["other.service","` + unit + `"], want []`},
		{"null", null, false, "null, want []"},
		{"no report when empty wanted", nil, false, "no health report"},
	} {
		err := FailedUnitsProblem(tc.h, unit, tc.listed)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: FailedUnitsProblem = %v, want nil", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: FailedUnitsProblem = %v, want an error containing %q", tc.name, err, tc.want)
		}
	}
}

func TestDataURL(t *testing.T) {
	got, err := DataURL("http://10.77.0.11:8080", platform.VarLib.K0sBin())
	if want := "http://10.77.0.11:8080/data/bin/k0s"; err != nil || got != want {
		t.Errorf("DataURL(k0s) = %q, %v, want %q", got, err, want)
	}
	for _, file := range []string{platform.UsrLocal.K0sBin(), platform.DefaultDataDir, platform.DefaultDataDir + "x/bin/k0s"} {
		if got, err := DataURL("http://10.77.0.11:8080", file); err == nil {
			t.Errorf("DataURL(%q) = %q, want an error: not under %s", file, got, platform.DefaultDataDir)
		}
	}
}

func TestTFTPGetScript(t *testing.T) {
	got := TFTPGetScript("127.0.0.1", "local-path/pvc-x_lab-csi_p4-local/config.yaml")
	for _, want := range []string{
		"out=$(tftp -g -r local-path/pvc-x_lab-csi_p4-local/config.yaml -l /tmp/booty-lab-tftp-get 127.0.0.1 2>&1)",
		`printf 'rc=%s\n%s\n' "$rc" "$out"`,
		"exit 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("TFTPGetScript has no %q:\n%s", want, got)
		}
	}
	if got := TFTPGetScript("127.0.0.1", "a b'c"); !strings.Contains(got, `-r 'a b'\''c' -l`) {
		t.Errorf("rel is not shell-quoted:\n%s", got)
	}
}

// What TFTPGetScript prints in busybox:1.37 against pkg/tftp: a served file,
// a file the deny list refuses, a missing file, and no server at all.
const (
	tftpOutServed  = "rc=0\nlocal-path/pvc-lab_l 100% |********************************|    20  0:00:00 ETA\nlocal-path/pvc-lab_l 100% |********************************|    20  0:00:00 ETA\nbooty-lab-s7-canary\n"
	tftpOutDenied  = "rc=1\ntftp: server error: (1) local-path/pvc-lab_lab-csi_p4-local/marker is not served\n"
	tftpOutMissing = "rc=1\ntftp: server error: (1) openat missing.bin: no such file or directory\n"
	tftpOutTimeout = "rc=1\ntftp: timeout\n"
)

func TestTFTPExit(t *testing.T) {
	for out, want := range map[string]int{tftpOutServed: 0, tftpOutDenied: 1, "rc=124\n": 124} {
		if got, err := TFTPExit(out); err != nil || got != want {
			t.Errorf("TFTPExit(%q) = %d, %v, want %d", out, got, err, want)
		}
	}
	for _, out := range []string{"", "tftp: timeout\n", "rc=x\n"} {
		if got, err := TFTPExit(out); err == nil {
			t.Errorf("TFTPExit(%q) = %d, want an error", out, got)
		}
	}
}

func TestTFTPDenied(t *testing.T) {
	const secret = "booty-lab-s7-canary"
	if err := TFTPDenied(tftpOutDenied, secret); err != nil {
		t.Errorf("denied read: %v", err)
	}
	for out, want := range map[string]string{
		tftpOutServed:  "was served",
		tftpOutMissing: "tftp failed, but not with",
		tftpOutTimeout: "tftp failed, but not with",
		"rc=0\n":       "exited 0",
		"oops\n":       "no rc= line",
	} {
		if err := TFTPDenied(out, secret); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("TFTPDenied(%q) = %v, want an error containing %q", out, err, want)
		}
	}
}
