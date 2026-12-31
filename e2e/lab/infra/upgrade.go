package infra

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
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

// inClusterImageTimeout bounds the wait, after the bootstrap re-sync, until
// every in-cluster workload on the Booty image's repository runs the new
// image and has rolled out; Argo CD applies the bootstrap's commit on its
// own poll, minutes later. inClusterImagePoll is how often it asks. Tests
// change them.
var (
	inClusterImageTimeout = 15 * time.Minute
	inClusterImagePoll    = 10 * time.Second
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
// node1's /healthz and re-syncs the image in-cluster workloads use with
// `bootyctl platform bootstrap --booty-image`. booty.service is
// Type=simple, so `systemctl restart` returns before Booty listens. The
// bootstrap only commits to the GitOps repo, which Argo CD applies on its
// own poll, so it then waits until every in-cluster workload on b.Image's
// repository runs b.Image (the agent DaemonSet its ZFS agent image) and
// has rolled out (inClusterRollout), and fails otherwise: the phases must
// test the build the report names. A DaemonSet that targets a node the
// checkpoint left shut off never replaces its pods on the other nodes, so
// the wait deletes those that are stale with
// `kubectl delete pod --wait=false` for its controller to recreate them
// from the new template, and checks the new pods there. A node1
// without booty.service (the phase 0 checkpoint, before `bootyctl up`) has
// no platform to re-sync, and phase 1's own bootstrap passes the new
// image. The lab Booty needs no step here: `lab up` already restarted it
// on the new binary. It returns one report note per action.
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
	node1 := env.Remote(labenv.Node1)
	if _, err := node1.Bootyctl(ctx, "platform", "bootstrap", "--booty-image", b.Image); err != nil {
		return notes, fmt.Errorf("re-sync the in-cluster Booty image (start over with `lab run --fresh` if the token cache on node1 has expired): %w", err)
	}
	notes = append(notes, "upgrade-in-place: platform bootstrap started with --booty-image "+b.Image)
	gone := goneNodes(running)
	var (
		done    rollout             // the look that found nothing lagging
		lagging rollout             // the last look that found workloads lagging
		deleted []string            // the stale pods the lab deleted
		rolled  map[string][]string // workload id -> nodes where the lab deleted its pods
	)
	err = labenv.Eventually(ctx, inClusterImageTimeout, inClusterImagePoll, func(ctx context.Context) error {
		out, err := node1.Kubectl(ctx, "get", inClusterKinds, "-A", "-o", "json")
		if err != nil {
			return err
		}
		r, err := inClusterRollout([]byte(out), b.Image, gone)
		if err != nil {
			return err
		}
		lags := r.lagging()
		if len(lags) > 0 {
			lagging = r
		}
		for _, p := range r.deletes {
			if _, err := node1.Kubectl(ctx, "-n", p.namespace, "delete", "pod", p.name, "--wait=false"); err != nil {
				return fmt.Errorf("delete stale pod %s: %w", p, err)
			}
			deleted = append(deleted, p.String())
			if rolled == nil {
				rolled = map[string][]string{}
			}
			if !slices.Contains(rolled[p.workload], p.node) {
				rolled[p.workload] = append(rolled[p.workload], p.node)
				sort.Strings(rolled[p.workload])
			}
		}
		if len(lags) > 0 {
			return lagError(lags)
		}
		done = r
		return nil
	})
	if err != nil {
		return notes, inClusterError(b.Image, err, lagging, deleted)
	}
	return append(notes, inClusterNote(b.Image, done.workloads, rolled)), nil
}

// lagError is what lagged at a look at the cluster.
type lagError []string

func (e lagError) Error() string { return strings.Join(e, "; ") }

// inClusterError is the error of a wait for the in-cluster image that
// failed with err. lagging is the last look that found workloads lagging,
// which err does not name when the looks after it failed on ssh, kubectl
// or the JSON; deleted are the stale pods the lab deleted. It ends with
// where to look.
func inClusterError(image string, err error, lagging rollout, deleted []string) error {
	var lag lagError
	if lags := lagging.lagging(); len(lags) > 0 && !errors.As(err, &lag) {
		err = fmt.Errorf("%w (last seen lagging: %s)", err, strings.Join(lags, "; "))
	}
	if len(deleted) > 0 {
		noun := "pod"
		if len(deleted) > 1 {
			noun = "pods"
		}
		err = fmt.Errorf("%w; the lab deleted stale %s %s", err, noun, strings.Join(deleted, ", "))
	}
	k0s := platform.VarLib.K0sBin()
	namespaces := lagging.podNamespaces()
	if len(namespaces) == 0 {
		namespaces = []string{"<namespace>"}
	}
	pods := make([]string, len(namespaces))
	for i, ns := range namespaces {
		pods[i] = fmt.Sprintf("`%s kubectl -n %s get pods -o wide`", k0s, ns)
	}
	// bootyctl is not on node1's PATH and needs the server and the token
	// cache: name it the way labenv.Remote.Bootyctl runs it.
	status := fmt.Sprintf("BOOTY_TOKEN_CACHE=%s %s --server %s platform status", labenv.RemoteTokenCache, platform.VarLib.BootyctlBin(), labenv.Node1Booty)
	return fmt.Errorf("in-cluster workloads on %s do not all run %s: %w; Argo CD applies the bootstrap's commit on its own poll, so see `%s kubectl -n argocd get applications` on node1, "+
		"%s on node1 for pods that do not become ready, and `%s` on node1 for a bootstrap run that failed before it committed, or start over with `lab run --fresh`",
		imageRepository(image), image, err, k0s, strings.Join(pods, " and "), status)
}

// goneNodes returns the names of the lab nodes whose domains are not among
// running, the domains a checkpoint left running.
func goneNodes(running []string) []string {
	var gone []string
	for _, m := range labenv.Machines() {
		if m.Kind == labenv.KindNode && !slices.Contains(running, m.Domain()) {
			gone = append(gone, m.Name)
		}
	}
	return gone
}

// inClusterNote is the report note of a finished wait: workloads are the
// in-cluster workloads on image's repository, which all run image or its
// ZFS agent image, and rolled maps a workload's id to the nodes where the
// lab deleted its stale pods.
func inClusterNote(image string, workloads []rolloutWorkload, rolled map[string][]string) string {
	if len(workloads) == 0 {
		return "upgrade-in-place: no in-cluster workload uses " + imageRepository(image)
	}
	noun := "workloads"
	if len(workloads) == 1 {
		noun = "workload"
	}
	labels := make([]string, len(workloads))
	for i, w := range workloads {
		labels[i] = w.label(rolled[w.id])
	}
	return fmt.Sprintf("upgrade-in-place: in-cluster workloads run %s (%d %s: %s)", wantImages(image), len(workloads), noun, strings.Join(labels, ", "))
}
