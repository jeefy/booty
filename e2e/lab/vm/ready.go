package vm

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Paths on the installed nodes, as `bootyctl up` lays them out on Bluefin
// Server's read-only /usr (pkg/platform VarLib and BootyServiceUnit).
const (
	nodeK0s       = "/var/lib/booty/bin/k0s"
	nodeBootyUnit = "booty.service"
)

// nodeGiteaHealthz is Gitea's health check on node1's NodePort, the URL
// through which Booty commits to the GitOps repo (pkg/platform
// DefaultGiteaHostURL).
const nodeGiteaHealthz = "http://127.0.0.1:30300/api/healthz"

// nodeDexDiscovery is the discovery document of the OIDC issuer the lab
// gives node1's Booty (phase 2), which Booty fetches on first use through
// the Envoy gateway's VIP.
const nodeDexDiscovery = "https://dex." + labenv.LabDomain + "/.well-known/openid-configuration"

// nodeFleetAPI is Flight Control's fleet list (pkg/fleet ListFleets) at the
// API host phase 6 enables, api.fleet.<lab domain>, which the Envoy
// gateway's VIP passes through to flightctl-api.
const nodeFleetAPI = "https://api.fleet." + labenv.LabDomain + "/api/v1/fleets"

// fleetAPIProbe returns a bash script that exits 0 once url answers with an
// HTTP status below 500. Without a token Flight Control answers 400 ("failed
// to get auth token"); until flightctl-api serves, the gateway resets the
// connection and curl prints 000. -k: node1 does not trust the chart's CA,
// which Booty's fleet client verifies with; the probe checks that the route
// reaches a serving flightctl-api, not the certificate.
func fleetAPIProbe(url string) string {
	return `code=$(curl -ksS -m 5 -o /dev/null -w '%{http_code}' ` + labenv.ShellQuote(url) +
		`) && [ "$code" -lt 500 ] || { echo "HTTP ${code:-000}" >&2; exit 1; }`
}

// readyPoll is how often WaitReady retries the cluster and Booty checks.
var readyPoll = 10 * time.Second

// node1Client reaches node1's Booty directly, without any proxy from the
// user's environment.
var node1Client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

// WaitSSH waits, within timeout, until every lab machine in man.Running
// answers SSH as root. It skips the other domains, such as the smoke VM,
// which have no installed system.
func WaitSSH(ctx context.Context, env labenv.Env, man Manifest, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, d := range man.Running {
		m, ok := labenv.MachineByName(shortName(d))
		if !ok {
			continue // e.g. the smoke VM, which has no installed system
		}
		if err := env.Remote(m).WaitSSH(ctx, timeout); err != nil {
			return fmt.Errorf("%s: %w", d, err)
		}
	}
	return nil
}

// WaitBooted waits, within timeout, until the VMs that StartRunning
// booted are ready again: WaitSSH, then ImportPools, then WaitReady. The
// three steps share one deadline. It returns ImportPools' notes, even when
// WaitReady fails after them, so the caller can still report them.
//
// The pools come first because a readiness check can depend on a volume on
// a ZFS pool, which cannot mount until the pool is imported: Flight
// Control's API waits for its database, whose volume is on zfs-dataset.
func WaitBooted(ctx context.Context, env labenv.Env, man Manifest, timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := WaitSSH(ctx, env, man, timeout); err != nil {
		return nil, err
	}
	notes, err := ImportPools(ctx, env, man)
	if err != nil {
		return notes, err
	}
	return notes, WaitReady(ctx, env, man, timeout)
}

// WaitReady waits, within timeout, until every lab machine in man.Running
// answers SSH as root (WaitSSH). When node1 runs and has k0s, it also waits
// for the API server's /readyz, node1's Ready condition, when the cluster
// has the gitea Deployment, Gitea's /api/healthz on node1's NodePort and,
// when it has the dex Deployment, the issuer's discovery document as node1
// fetches it and, when it has the flightctl-api Deployment, an answer from
// Flight Control's API through the gateway. When node1 has booty.service,
// it waits for Booty's /healthz on node1. After a boot, call WaitBooted
// instead: it imports the ZFS pools before these checks.
func WaitReady(ctx context.Context, env labenv.Env, man Manifest, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := WaitSSH(ctx, env, man, timeout); err != nil {
		return err
	}
	if !slices.ContainsFunc(man.Running, func(d string) bool { return shortName(d) == labenv.Node1.Name }) {
		return nil
	}
	node1 := env.Remote(labenv.Node1)
	if _, err := node1.Run(ctx, "test -x "+nodeK0s); err == nil {
		err := labenv.Eventually(ctx, timeout, readyPoll, func(ctx context.Context) error {
			if out, err := node1.Kubectl(ctx, "get", "--raw", "/readyz"); err != nil || strings.TrimSpace(out) != "ok" {
				return fmt.Errorf("API server /readyz: %q %v", out, err)
			}
			out, err := node1.Kubectl(ctx, "get", "node", labenv.Node1.Name, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			if err != nil || strings.TrimSpace(out) != "True" {
				return fmt.Errorf("node %s Ready=%q %v", labenv.Node1.Name, out, err)
			}
			// After a cold boot the API reports node1 Ready (and its pods'
			// old statuses) before the kubelet has restarted the pods. Ask
			// Gitea itself, as Booty reaches it, not its Deployment status.
			out, err = node1.Kubectl(ctx, "get", "deployment", "gitea", "-n", "gitea", "--ignore-not-found", "-o", "name")
			if err != nil {
				return fmt.Errorf("gitea Deployment: %w", err)
			}
			if strings.TrimSpace(out) != "" {
				if _, err := node1.Run(ctx, "curl -fsS -m 5 -o /dev/null "+nodeGiteaHealthz); err != nil {
					return fmt.Errorf("gitea %s: %w", nodeGiteaHealthz, err)
				}
			}
			// Dex turns Ready before the Envoy gateway serves its route, and
			// until Booty has discovered its issuer every bearer token gets
			// 401. Fetch the issuer's discovery document as Booty does.
			out, err = node1.Kubectl(ctx, "get", "deployment", "dex", "-n", "dex", "--ignore-not-found", "-o", "name")
			if err != nil {
				return fmt.Errorf("dex Deployment: %w", err)
			}
			if strings.TrimSpace(out) != "" {
				if _, err := node1.Run(ctx, "curl -fsS -m 5 -o /dev/null "+nodeDexDiscovery); err != nil {
					return fmt.Errorf("dex %s: %w", nodeDexDiscovery, err)
				}
			}
			// flightctl-api comes back after Booty does, and until it serves
			// the gateway resets Booty's connections to it, so Booty's fleet
			// calls fail with 503 (run 20261224T201130Z, phase8/baseline).
			// Ask the API through the gateway, as Booty reaches it.
			out, err = node1.Kubectl(ctx, "get", "deployment", "flightctl-api", "-n", "flightctl", "--ignore-not-found", "-o", "name")
			if err != nil {
				return fmt.Errorf("flightctl-api Deployment: %w", err)
			}
			if strings.TrimSpace(out) != "" {
				if _, err := node1.Run(ctx, fleetAPIProbe(nodeFleetAPI)); err != nil {
					return fmt.Errorf("flightctl %s: %w", nodeFleetAPI, err)
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("k0s on node1: %w", err)
		}
	}
	if _, err := node1.Run(ctx, "systemctl cat "+nodeBootyUnit+" >/dev/null 2>&1"); err == nil {
		err := labenv.Eventually(ctx, timeout, readyPoll, func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, labenv.Node1Booty+"/healthz", nil)
			if err != nil {
				return err
			}
			resp, err := node1Client.Do(req)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("node1 Booty /healthz: %s", resp.Status)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("booty on node1: %w", err)
		}
	}
	return nil
}
