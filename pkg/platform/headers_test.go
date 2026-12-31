package platform

import (
	"slices"
	"strings"
	"testing"
)

// TestRenderedHeadersDescribeThreeWaySync: syncManagedGitOps hands every
// rendered file to gitea.SyncManagedFiles, which leaves a file alone once it
// was edited in Git, and deletes it when its addon is disabled
// (DisabledAddonDeletePaths). The header of the rendered values files and of
// Flight Control's CA bundle hook says both, and no rendered file may claim
// that edits are overwritten.
func TestRenderedHeadersDescribeThreeWaySync(t *testing.T) {
	const dexHeader = "# Rendered by Booty (addons.dex). Booty updates this file on every sync\n" +
		"# until it is edited in Git; after that the sync leaves it alone and new\n" +
		"# Booty defaults for it stop applying. Disabling the addon deletes this\n" +
		"# file, edited or not.\n"
	if got := renderedHeader("addons.dex"); got != dexHeader {
		t.Errorf("renderedHeader(addons.dex) =\n%s\nwant\n%s", got, dexHeader)
	}

	st := fleetState()
	st.Monitoring = MonitoringPrometheus
	st.Addons.Fleet.Telemetry = true
	st.Addons.Fleet.ImageChecks.Enabled = true
	files := RenderAddonFiles("http://git/r.git", st)
	headers := map[string]string{
		"dex/values.yaml":                     "addons.dex",
		"flightctl/values.yaml":               "addons.fleet",
		"flightctl/extra/ca-bundle-hook.yaml": "addons.fleet",
		"fleet-telemetry/values.yaml":         "addons.fleet.telemetry",
		"trivy/values.yaml":                   "addons.fleet.imageChecks",
	}
	for path, section := range headers {
		b, ok := files[path]
		if !ok {
			t.Fatalf("%s not rendered", path)
		}
		if want := renderedHeader(section); !strings.HasPrefix(string(b), want) {
			t.Errorf("%s header:\n%s\nwant prefix:\n%s", path, firstLines(string(b), 4), want)
		}
	}
	for path, b := range files {
		if strings.Contains(string(b), "overwritten") {
			t.Errorf("%s claims edits are overwritten; the three-way sync leaves edited files alone", path)
		}
	}

	// The header's last sentence: with the addons off, the sync deletes
	// each of these files, whatever Git holds. Files a chart's delete hook
	// needs (deleteHookFiles) wait until the Argo CD Application is gone,
	// so appGone reports every Application gone.
	off := fleetState()
	off.Addons.Dex.Enabled = false
	off.Addons.Fleet.Enabled = false
	deletes := DisabledAddonDeletePaths(off, func(string) bool { return true })
	for path := range headers {
		if !slices.Contains(deletes, path) {
			t.Errorf("%s is not deleted when its addon is disabled, but its header says it is", path)
		}
	}
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
