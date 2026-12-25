package infra

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

// node1BootyURL is node1's Booty as the workstation reaches it;
// node1BootyTimeout bounds the wait for its /healthz after booty.service
// restarted, and node1BootyPoll is how often it asks. Tests change them.
var (
	node1BootyURL     = labenv.Node1Booty
	node1BootyTimeout = 5 * time.Minute
	node1BootyPoll    = 2 * time.Second
)

// nodeBinaries maps each node path the lab installs to the Build field
// holding the new binary. Lab nodes run Bluefin Server, whose /usr is
// read-only, so they use pkg/platform's VarLib layout.
func nodeBinaries(b Build) map[string]string {
	return map[string]string{
		platform.VarLib.BootyBin():    b.Booty,
		platform.VarLib.BootyctlBin(): b.Bootyctl,
	}
}

// upgradeScript replaces path with the uploaded staged copy, but only when
// path exists, so a node that never had the binary does not gain it.
func upgradeScript(path, staged string) string {
	return fmt.Sprintf("if test -e %[1]s; then mv -f %[2]s %[1]s; else rm -f %[2]s; fi", labenv.ShellQuote(path), labenv.ShellQuote(staged))
}

// UpgradeInPlace moves a resumed lab onto b, the current build of #104
// (spec §4.8): on each running node among the domains in running it
// replaces /var/lib/booty/bin/booty and bootyctl and restarts booty.service
// where that unit exists; then, when node1 runs Booty, it waits for
// node1's /healthz and re-syncs the image in-cluster jobs use with
// `bootyctl platform bootstrap --booty-image`. booty.service is
// Type=simple, so `systemctl restart` returns before Booty listens. A
// node1 without booty.service (the phase 0 checkpoint, before `bootyctl
// up`) has no platform to re-sync, and phase 1's own bootstrap passes the
// new image. The lab Booty needs no step here: `lab up` already restarted
// it on the new binary. It returns one report note per action.
func UpgradeInPlace(ctx context.Context, env labenv.Env, b Build, running []string) ([]string, error) {
	var notes []string
	node1Booty := false
	for _, d := range running {
		m, ok := labenv.MachineByName(strings.TrimPrefix(d, labenv.Prefix+"-"))
		if !ok || m.Kind != labenv.KindNode {
			continue
		}
		r := env.Remote(m)
		for path, local := range nodeBinaries(b) {
			staged := path + ".lab-upgrade"
			if err := r.CopyTo(ctx, local, staged, 0o755); err != nil {
				return notes, err
			}
			if _, err := r.Run(ctx, upgradeScript(path, staged)); err != nil {
				return notes, err
			}
		}
		script := fmt.Sprintf("if systemctl cat %[1]s >/dev/null 2>&1; then systemctl restart %[1]s && echo restarted; fi", platform.BootyServiceUnit)
		out, err := r.Run(ctx, script)
		if err != nil {
			return notes, err
		}
		note := fmt.Sprintf("upgrade-in-place: %s got booty and bootyctl %s (PR %s)", m.Name, b.Version, b.PRSHA)
		if strings.TrimSpace(out) == "restarted" {
			note += ", " + platform.BootyServiceUnit + " restarted"
			node1Booty = node1Booty || m.Name == labenv.Node1.Name
		}
		notes = append(notes, note)
	}
	if !node1Booty {
		return notes, nil
	}
	// labBootyClient reaches node1 the same way: directly, never through a proxy.
	err := labenv.Eventually(ctx, node1BootyTimeout, node1BootyPoll, func(ctx context.Context) error {
		return expectStatus(ctx, labBootyClient, http.MethodGet, node1BootyURL+"/healthz", http.StatusOK)
	})
	if err != nil {
		return notes, fmt.Errorf("node1's Booty after the restart: %w", err)
	}
	if _, err := env.Remote(labenv.Node1).Bootyctl(ctx, "platform", "bootstrap", "--booty-image", b.Image); err != nil {
		return notes, fmt.Errorf("re-sync the in-cluster Booty image (start over with `lab run --fresh` if the token cache on node1 has expired): %w", err)
	}
	return append(notes, "upgrade-in-place: platform bootstrap re-synced --booty-image "+b.Image), nil
}
