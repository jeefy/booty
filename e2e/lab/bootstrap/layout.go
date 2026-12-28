package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/platform"
)

// The live checks of the install-layout spec §5 (docs/superpowers/specs/
// 2026-12-22-bootyctl-install-layout-design.md).

// ExecStartPaths returns the binary of each ExecStart entry in the output of
// `systemctl show -P ExecStart <unit>`, which prints one
// "{ path=… ; argv[]=… ; … }" line per entry.
func ExecStartPaths(show string) []string {
	var paths []string
	for _, line := range strings.Split(show, "\n") {
		line = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "{"), "}")
		for _, field := range strings.Split(line, " ; ") {
			if p, ok := strings.CutPrefix(strings.TrimSpace(field), "path="); ok {
				paths = append(paths, p)
				break
			}
		}
	}
	return paths
}

// ExecStartProblem requires show, the output of `systemctl show -P
// ExecStart`, to run exactly one binary, want.
func ExecStartProblem(show, want string) error {
	if paths := ExecStartPaths(show); len(paths) != 1 || paths[0] != want {
		return fmt.Errorf("ExecStart runs %q, want [%q]", paths, want)
	}
	return nil
}

// DataURL returns the URL of file, an absolute path under
// platform.DefaultDataDir, on the /data/ route of the Booty at base.
func DataURL(base, file string) (string, error) {
	rel, ok := strings.CutPrefix(file, platform.DefaultDataDir+"/")
	if !ok || rel == "" {
		return "", fmt.Errorf("%s is not under %s", file, platform.DefaultDataDir)
	}
	return strings.TrimRight(base, "/") + "/data/" + rel, nil
}

// tftpGetFile is where TFTPGetScript has busybox tftp write the file.
const tftpGetFile = "/tmp/booty-lab-tftp-get"

// TFTPGetScript is a busybox sh script that reads rel from the TFTP server at
// host (UDP 69) and prints "rc=<tftp's exit status>", tftp's messages and the
// file it got. It exits 0 whatever tftp does, so that `kubectl exec` fails
// only when the pod does. LocalPathHelperImage (busybox:1.37) has tftp.
func TFTPGetScript(host, rel string) string {
	q := labenv.ShellQuote
	return strings.Join([]string{
		"rm -f " + tftpGetFile,
		"out=$(tftp -g -r " + q(rel) + " -l " + tftpGetFile + " " + q(host) + " 2>&1)",
		"rc=$?",
		`printf 'rc=%s\n%s\n' "$rc" "$out"`,
		"if [ -f " + tftpGetFile + " ]; then cat " + tftpGetFile + "; rm -f " + tftpGetFile + "; fi",
		"exit 0",
	}, "\n") + "\n"
}

// TFTPExit returns the exit status of tftp that TFTPGetScript printed.
func TFTPExit(out string) (int, error) {
	first, _, _ := strings.Cut(out, "\n")
	v, ok := strings.CutPrefix(strings.TrimSpace(first), "rc=")
	if !ok {
		return 0, fmt.Errorf("TFTPGetScript printed no rc= line: %.200q", out)
	}
	rc, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("TFTPGetScript printed %q: %w", first, err)
	}
	return rc, nil
}

// TFTPDenied checks the output of TFTPGetScript for a read that Booty's deny
// list refused ("<rel> is not served", pkg/tftp) and that returned none of
// the file: secret is a string only the file holds.
func TFTPDenied(out, secret string) error {
	rc, err := TFTPExit(out)
	switch {
	case err != nil:
		return err
	case strings.Contains(out, secret):
		return fmt.Errorf("the file was served (tftp exit %d)", rc)
	case rc == 0:
		return errors.New("tftp exited 0")
	case !strings.Contains(out, "is not served"):
		return fmt.Errorf("tftp failed, but not with the deny list's \"is not served\": %.300q", out)
	}
	return nil
}

// HealthProbeUnit is the transient unit phase 1 fails on purpose on node2,
// so that node2's node-health report must list it.
const HealthProbeUnit = "booty-lab-health-probe.service"

// FailUnitScript starts unit as a transient oneshot running /bin/false and
// waits up to 30 seconds for systemd to mark it failed. A unit left failed
// by an earlier run is reset first: systemd-run refuses a loaded name.
func FailUnitScript(unit string) string {
	u := labenv.ShellQuote(unit)
	return "systemctl reset-failed " + u + " 2>/dev/null || true\n" +
		"systemd-run --quiet --unit=" + u + " -p Type=oneshot /bin/false || true\n" +
		"for ((i = 0; i < 30; i++)); do\n" +
		"  if systemctl is-failed --quiet " + u + "; then\n" +
		"    exit 0\n" +
		"  fi\n" +
		"  sleep 1\n" +
		"done\n" +
		"systemctl status --no-pager " + u + " >&2\n" +
		"exit 1\n"
}

// ResetFailedScript resets unit when it is failed, after which systemd
// unloads the transient unit. It succeeds when unit is not failed, so it can
// run whether or not FailUnitScript did.
func ResetFailedScript(unit string) string {
	u := labenv.ShellQuote(unit)
	return "if systemctl is-failed --quiet " + u + "; then\n  systemctl reset-failed " + u + "\nfi\n"
}

// HealthReportScript runs the node-health oneshot `bootyctl join` installs,
// which POSTs the node's failed units to Booty's /health and returns once
// the report is sent.
func HealthReportScript() string {
	return labenv.ShellQuote("systemctl", "start", platform.NodeHealthUnit)
}

// FailedUnitsProblem checks a host's last health report: with listed set
// its failedUnits must list unit, otherwise it must be [].
func FailedUnitsProblem(h *hardware.Health, unit string, listed bool) error {
	if h == nil {
		return errors.New("no health report")
	}
	got, err := json.Marshal(h.FailedUnits)
	if err != nil {
		return err
	}
	switch {
	case listed && !slices.Contains(h.FailedUnits, unit):
		return fmt.Errorf("failedUnits %s does not list %s", got, unit)
	case !listed && (h.FailedUnits == nil || len(h.FailedUnits) > 0):
		return fmt.Errorf("failedUnits %s, want []", got)
	}
	return nil
}
