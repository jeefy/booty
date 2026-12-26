package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
