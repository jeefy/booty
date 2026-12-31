//go:build lab

package lab_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/bootstrap"
	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/pkg/alerts"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/monitor"
	"github.com/jeefy/booty/pkg/platform"
)

// Phase 1 limits.
const (
	p1UpTimeout        = 20 * time.Minute
	p1BootstrapTimeout = 45 * time.Minute
	p1AppsTimeout      = 20 * time.Minute // B2: the harness waits for Synced/Healthy itself
	p1Poll             = 10 * time.Second
	// p1AppsHold is how long p1WaitAppsOK wants the Applications to stay
	// Synced/Healthy. Argo CD reports an Application Healthy for about a
	// second right after a sync, before its resources exist, and whenever
	// every pod of a crash-looping DaemonSet happens to be running. In run
	// 20261224T093657Z one such sample let phase1/velero pass under B16.
	p1AppsHold = 30 * time.Second
)

// p1Skip are the Applications argo-apps-healthy leaves to their own items:
// coredns-addon (a k0s-upgrade guard).
var p1Skip = []string{"coredns"}

// phase1Bootstrap brings up the solo homelab on node1, bootstraps the
// platform, checks its addons and joins node2 (spec §5.2 phase 1, checklist
// §1). It runs from the phase 0 checkpoint: node1 and node2 installed and
// provisioned, booty and bootyctl in platform.VarLib.BinDir.
func phase1Bootstrap(t *testing.T, l *labtest.Lab) {
	passed := map[string]bool{}
	need := func(c *labtest.C, items ...string) {
		for _, it := range items {
			if !passed[it] {
				c.Skipf("needs phase1/%s, which did not pass", it)
			}
		}
	}
	build, buildErr := infra.LoadBuild(l.State)
	minio, minioErr := infra.LoadMinIO(l.State)
	var joinURL, joinToken string

	l.Item(t, "up", p1UpTimeout+5*time.Minute, func(c *labtest.C) {
		// B24: a phase 0 checkpoint taken before B5's fix still has the
		// lab's old containerd drop-in, which sets the same config_path as
		// Booty's. Remove it so that the run tests Booty's drop-in alone.
		if _, err := l.Node1.Run(c.Ctx(), labenv.ShellQuote("rm", "-f", infra.StaleContainerdDropIn)); err != nil {
			c.Fatalf("remove %s on node1: %v", infra.StaleContainerdDropIn, err)
		}
		up := labenv.ShellQuote(labenv.RemoteBootyctl, "up", "--endpoint", labenv.Node1.IP,
			"--monitoring", "prometheus", "--exposure", "custom", "--domain", labenv.LabDomain,
			"--metallb-pool", labenv.MetalLBPool)
		out, err := l.Node1.Run(c.Ctx(), up)
		c.Artifact("up.log", []byte(out))
		if err != nil {
			c.Fatalf("bootyctl up: %v", err)
		}
		if !strings.Contains(out, "Solo homelab is up!") {
			c.Fatalf("bootyctl up did not print \"Solo homelab is up!\"; see up.log")
		}
		if !strings.Contains(out, "platform bootstrap --watch") {
			c.Errorf("bootyctl up's summary does not name `platform bootstrap --watch` (B1); see up.log")
		}
		p1CheckContainerdDropIn(c, l.Node1)
		p1WaitNodes(c, 10*time.Minute, "", labenv.Node1.Name)
		err = labenv.Eventually(c.Ctx(), 5*time.Minute, p1Poll, func(ctx context.Context) error {
			return p1Get(ctx, l.HTTP(), labenv.Node1Booty+"/healthz")
		})
		if err != nil {
			c.Fatalf("Booty on node1: %v", err)
		}
		// The B1 summary check and p1CheckContainerdDropIn's B24 checks go
		// on after an error, so the items that need up run only when none
		// of them failed.
		if !c.Failed() {
			passed["up"] = true
		}
	})

	// B24: phase 0 points docker.io at the lab cache in
	// /etc/containerd/certs.d, which k0s's containerd reads only through
	// Booty's drop-in. Solo renders no Spegel, so a docker.io pull on node1
	// must reach the cache directly, and its access log must show it.
	l.Item(t, "dockerio-cache", 10*time.Minute, func(c *labtest.C) {
		need(c, "up")
		since := time.Now().Add(-10 * time.Second)
		cleanup := p1PullOnNode1(c, l, "lab-cache-pull")
		defer cleanup()
		name, tag, _ := strings.Cut(platform.LocalPathHelperImage, ":")
		path := "/v2/library/" + name + "/manifests/" + tag
		err := labenv.Eventually(c.Ctx(), 2*time.Minute, p1Poll, func(ctx context.Context) error {
			log, err := infra.CacheLog(ctx, l.Env, since)
			if err != nil {
				return err
			}
			if !infra.CacheServed(log, labenv.Node1.IP, path) {
				return fmt.Errorf("%s logged no request from %s for %s", infra.CacheContainer, labenv.Node1.IP, path)
			}
			return nil
		})
		if err != nil {
			c.Errorf("B24: node1 pulled %s without the lab cache, so k0s's containerd does not read %s: %v", platform.LocalPathHelperImage, bootstrap.SpegelHostsFile, err)
		}
	})

	// Install-layout spec §5: `bootyctl up` with default flags runs k0s from
	// platform.VarLib on Bluefin Server, with no /usr/local shim.
	l.Item(t, "k0s-var-lib", 2*time.Minute, func(c *labtest.C) {
		need(c, "up")
		out, err := l.Node1.Run(c.Ctx(), labenv.ShellQuote("systemctl", "show", "-P", "ExecStart", k0s.ControllerUnit))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := bootstrap.ExecStartProblem(out, platform.VarLib.K0sBin()); err != nil {
			c.Artifact("execstart.txt", []byte(out))
			c.Errorf("node1 %s: %v", k0s.ControllerUnit, err)
		}
	})

	// Install-layout spec §5: Booty's /data/ route does not serve the k0s
	// binary platform.VarLib keeps in Booty's default data dir. The request
	// leaves redirects alone, like `curl -s` from the lab host.
	l.Item(t, "data-bin-404", 2*time.Minute, func(c *labtest.C) {
		need(c, "up")
		k0sBin := platform.VarLib.K0sBin()
		if _, err := l.Node1.Run(c.Ctx(), labenv.ShellQuote("test", "-f", k0sBin)); err != nil {
			c.Fatalf("%s is not on node1, so a 404 would prove nothing: %v", k0sBin, err)
		}
		target, err := bootstrap.DataURL(labenv.Node1Booty, k0sBin)
		if err != nil {
			c.Fatalf("%v", err)
		}
		client := *l.HTTP()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		req, err := http.NewRequestWithContext(c.Ctx(), http.MethodGet, target, nil)
		if err != nil {
			c.Fatalf("%v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			c.Fatalf("GET %s: %v", target, err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			c.Errorf("GET %s: %s, want %d", target, resp.Status, http.StatusNotFound)
		}
	})

	// Z2: node1 has ZFS loaded before phase 1: phase0/node1-provision
	// waits for it on a fresh run, and on a resume the boot units and
	// vm.ImportPools' zpool import load it. So `bootyctl up`, run without
	// --zfs, detects ZFS and labels node1.
	l.Item(t, "up-join-zfs-label", 3*time.Minute, func(c *labtest.C) {
		need(c, "up")
		for _, sub := range []string{"up", "join"} {
			help, err := l.Node1.Run(c.Ctx(), labenv.ShellQuote(labenv.RemoteBootyctl, sub, "--help"))
			if err != nil {
				c.Fatalf("bootyctl %s --help: %v", sub, err)
			}
			if !bootstrap.HasFlag(help, "zfs") {
				c.Errorf("Z2: `bootyctl %s` has no --zfs flag, so it cannot label ZFS-capable nodes %s=true", sub, platform.ZFSNodeLabel)
			}
		}
		p1WaitNodes(c, 2*time.Minute, platform.ZFSNodeLabel, labenv.Node1.Name)
	})

	// The AdGuard IPs are pinned before bootstrap renders the addons. Booty
	// keeps the ingress VIP, 10.77.0.200, for Envoy and refuses it as an
	// AdGuard IP (D-B7); the secondary's pin keeps it off the primary's .201.
	l.Item(t, "dns-config", 3*time.Minute, func(c *labtest.C) {
		need(c, "up")
		_, vipErr := l.Node1.Bootyctl(c.Ctx(), "platform", "dns", "--adguard-ip", labenv.GatewayIP)
		if err := bootstrap.CheckAdGuardVIPRejected(vipErr, p1MustStatus(c).State.Addons.DNS.AdGuardIP, labenv.GatewayIP); err != nil {
			// The pins below overwrite a wrongly accepted VIP, so the rest
			// of phase 1 still runs.
			c.Errorf("B7: %v", err)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "dns", "--adguard", "--adguard-replicas", "2",
			"--adguard-ip", labenv.AdGuardIP, "--adguard-secondary-ip", bootstrap.AdGuardSecondaryIP)
		if err != nil {
			// Before bootstrap nothing can be synced, so a "settings saved,
			// but not applied" error is expected; the state decides.
			c.Logf("platform dns: %v", err)
		} else {
			c.Logf("platform dns: %s", strings.TrimSpace(out))
		}
		dns := p1MustStatus(c).State.Addons.DNS
		if !dns.AdGuardEnabled || dns.AdGuardReplicas != 2 || dns.AdGuardIP != labenv.AdGuardIP || dns.AdGuardSecondaryIP != bootstrap.AdGuardSecondaryIP {
			c.Fatalf("DNS settings after `platform dns`: %+v", dns)
		}
		passed["dns-config"] = true
	})

	// B4: before bootstrap Booty must refuse --gitea-db postgres as well.
	// Day 0 always starts Gitea on SQLite, and nothing migrates it.
	l.Item(t, "gitea-db-postgres-before-bootstrap", 2*time.Minute, func(c *labtest.C) {
		need(c, "up")
		_, cliErr := l.Node1.Bootyctl(c.Ctx(), "platform", "config", "--gitea-db", "postgres")
		s := p1MustStatus(c)
		if err := bootstrap.CheckGiteaDBRejected(cliErr, s.State.GiteaDB); err != nil {
			if s.State.GiteaDB != platform.GiteaDBSQLite {
				// Before bootstrap Booty allows postgres -> sqlite, so put
				// it back and let phase1/bootstrap run on SQLite.
				if _, rerr := l.Node1.Bootyctl(c.Ctx(), "platform", "config", "--gitea-db", "sqlite"); rerr != nil {
					c.Logf("switch giteaDB back to sqlite: %v", rerr)
				}
			}
			c.Fatalf("before bootstrap (phase %q): %v", s.State.Bootstrap.Phase, err)
		}
	})

	l.Item(t, "bootstrap", p1BootstrapTimeout+5*time.Minute, func(c *labtest.C) {
		need(c, "up", "dns-config")
		if buildErr != nil {
			c.Fatalf("%v (run `hack/lab/lab up`)", buildErr)
		}
		if db := p1MustStatus(c).State.GiteaDB; db != platform.GiteaDBSQLite {
			c.Fatalf("giteaDB is %q before bootstrap, want %q", db, platform.GiteaDBSQLite)
		}
		s := p1RunBootstrap(c, build.Image, p1BootstrapTimeout)
		if got := s.State.Bootstrap.BootyImage; got != build.Image {
			c.Fatalf("bootstrap recorded bootyImage %q, want %q", got, build.Image)
		}
		passed["bootstrap"] = true
	})

	l.Item(t, "argo-apps-healthy", p1AppsTimeout+5*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		want := p1ExpectedApps(c)
		c.Logf("rendered Applications: %s", strings.Join(want, ", "))
		p1WaitAppsOK(c, p1AppsTimeout, func(live []bootstrap.App) []string {
			return bootstrap.AppProblems(bootstrap.AllNames(want, live, p1Skip...), live)
		})
		passed["argo-apps-healthy"] = true
	})

	// B23: Spegel is Ready only with a peer on another node, so Booty
	// renders it only in fleet mode. A solo node1 has no Spegel
	// Application, DaemonSet or mirror config.
	l.Item(t, "spegel-solo-off", 2*time.Minute, func(c *labtest.C) {
		need(c, "argo-apps-healthy")
		ctx := c.Ctx()
		if mode := p1MustStatus(c).State.Mode; mode != platform.ModeSolo {
			c.Fatalf("mode %q, want %q: this item runs before fleet-promote", mode, platform.ModeSolo)
		}
		if slices.Contains(p1ExpectedApps(c), "spegel") {
			c.Errorf("B23: Booty renders a spegel Application in solo mode")
		}
		apps, raw, err := p1Apps(ctx, l)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if slices.ContainsFunc(apps, func(a bootstrap.App) bool { return a.Name == "spegel" }) {
			c.Artifact("applications.json", []byte(raw))
			c.Errorf("B23: Argo CD has a spegel Application in solo mode")
		}
		out, err := l.Node1.Kubectl(ctx, "-n", "spegel", "get", "daemonsets", "--ignore-not-found", "-o", "name")
		if err != nil {
			c.Fatalf("%v", err)
		}
		if ds := strings.TrimSpace(out); ds != "" {
			c.Errorf("B23: solo mode runs %s in namespace spegel", ds)
		}
		mirror := "http://" + labenv.Node1.IP + ":" + strconv.Itoa(platform.DefaultSpegelHostPort)
		n, err := l.Node1.Run(ctx, labenv.ShellQuote("grep", "-csF", mirror, bootstrap.SpegelHostsFile)+" || true")
		if err != nil {
			c.Fatalf("%v", err)
		}
		if n = strings.TrimSpace(n); n != "" && n != "0" {
			c.Errorf("B23: %s on node1 names Spegel's mirror %s in solo mode", bootstrap.SpegelHostsFile, mirror)
		}
	})

	l.Item(t, "envoy-vip", 10*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		var addrs []string
		err := labenv.Eventually(c.Ctx(), 8*time.Minute, p1Poll, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", "envoy-gateway-system", "get", "gateways.gateway.networking.k8s.io", "homelab-gateway", "-o", "json")
			if err != nil {
				return err
			}
			if addrs, err = bootstrap.GatewayAddresses([]byte(out)); err != nil {
				return err
			}
			if len(addrs) == 0 {
				return errors.New("Gateway envoy-gateway-system/homelab-gateway has no address yet")
			}
			return nil
		})
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !slices.Equal(addrs, []string{labenv.GatewayIP}) {
			c.Fatalf("B7: Gateway homelab-gateway has addresses %v, want only %s; the lab's *.%s wildcard and every later phase need Envoy there", addrs, labenv.GatewayIP, labenv.LabDomain)
		}
		out, err := l.Node1.Kubectl(c.Ctx(), "get", "services", "-A", "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		holders, err := bootstrap.LBHolders([]byte(out), labenv.GatewayIP)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if len(holders) != 1 || !strings.HasPrefix(holders[0], "envoy-gateway-system/") {
			c.Fatalf("B7: %s is held by %v, want exactly one envoy-gateway-system Service", labenv.GatewayIP, holders)
		}
		// D-B7: no other Service can be handed the VIP later either.
		out, err = l.Node1.Kubectl(c.Ctx(), "-n", "metallb-system", "get", "ipaddresspools.metallb.io", "homelab-ingress", "-o", "json")
		if err != nil {
			c.Fatalf("B7: MetalLB pool homelab-ingress: %v", err)
		}
		vipPool, autoAssign, err := bootstrap.IngressPool([]byte(out))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !slices.Equal(vipPool, []string{labenv.GatewayIP + "/32"}) || autoAssign {
			c.Errorf("B7: MetalLB pool homelab-ingress has addresses %v and autoAssign %v, want [%s/32] and false", vipPool, autoAssign, labenv.GatewayIP)
		}
		if err := l.Set("envoyIP", labenv.GatewayIP); err != nil {
			c.Fatalf("%v", err)
		}
		passed["envoy-vip"] = true
	})

	l.Item(t, "platform-ca", 15*time.Minute, func(c *labtest.C) {
		need(c, "envoy-vip")
		var ca string
		err := labenv.Eventually(c.Ctx(), 5*time.Minute, p1Poll, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", "cert-manager", "get", "secret", "booty-local-ca-secret", "-o", "json")
			if err != nil {
				return err
			}
			ca, err = bootstrap.PlatformCA([]byte(out))
			return err
		})
		if err != nil {
			c.Fatalf("cert-manager/booty-local-ca-secret: %v", err)
		}
		for _, r := range []labenv.Remote{l.Node1, l.Node2} {
			if _, err := r.Run(c.Ctx(), bootstrap.InstallCAScript(ca)); err != nil {
				c.Fatalf("install the platform CA: %v", err)
			}
		}
		if err := l.Set("platformCA", ca); err != nil {
			c.Fatalf("%v", err)
		}
		target := "https://argocd." + labenv.LabDomain + "/"
		err = labenv.Eventually(c.Ctx(), 5*time.Minute, p1Poll, func(ctx context.Context) error {
			if _, err := l.Node1.Run(ctx, labenv.ShellQuote("curl", "-sS", "--fail", "-o", "/dev/null", target)); err != nil {
				return err
			}
			return p1Get(ctx, l.HTTP(), target)
		})
		if err != nil {
			c.Fatalf("%s through the platform CA: %v", target, err)
		}
	})

	// B4: after bootstrap Booty rejects --gitea-db postgres, and the test
	// repo and user must survive the request. The pre-bootstrap rejection
	// is phase1/gitea-db-postgres-before-bootstrap.
	l.Item(t, "gitea-db-postgres-rejected", 20*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		ctx := c.Ctx()
		p1WaitApps(c, 10*time.Minute, "gitea")
		out, err := l.Node1.Kubectl(ctx, "-n", "gitea", "get", "secret", "gitea-admin", "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		sec, err := bootstrap.SecretData([]byte(out))
		if err != nil {
			c.Fatalf("%v", err)
		}
		base := fmt.Sprintf("http://%s:%d", labenv.Node1.IP, platform.DefaultGiteaNodePort)
		admin := gitea.NewBasic(base, string(sec["username"]), string(sec["password"]))
		admin.HTTPClient = l.HTTP()
		n := strconv.FormatInt(time.Now().Unix(), 10)
		token, err := admin.CreateToken(ctx, string(sec["username"]), "booty-lab-b4-"+n,
			[]string{"write:admin", "write:organization", "write:repository", "write:user"})
		if err != nil {
			c.Fatalf("mint the admin token: %v", err)
		}
		api := bootstrap.API{Base: base, Client: l.HTTP(), Header: http.Header{"Authorization": {"token " + token}}}
		tc := gitea.New(base, token)
		tc.HTTPClient = l.HTTP()
		user, org := "lab-b4-"+n, "lab-b4-org-"+n
		newUser := map[string]any{"username": user, "email": user + "@" + labenv.LabDomain, "password": "Lab-" + n + "-pass", "must_change_password": false}
		if err := api.Do(ctx, http.MethodPost, "/api/v1/admin/users", newUser, http.StatusCreated, nil); err != nil {
			c.Fatalf("create test user: %v", err)
		}
		if err := tc.EnsureOrg(ctx, org, "booty-lab B4 probe"); err != nil {
			c.Fatalf("create test org: %v", err)
		}
		if _, err := tc.EnsureRepo(ctx, org, "survivor", "booty-lab B4 probe"); err != nil {
			c.Fatalf("create test repo: %v", err)
		}

		_, cliErr := l.Node1.Bootyctl(ctx, "platform", "config", "--gitea-db", "postgres")
		s := p1MustStatus(c)
		if err := bootstrap.CheckGiteaDBRejected(cliErr, s.State.GiteaDB); err != nil {
			if s.State.GiteaDB != platform.GiteaDBSQLite {
				// Booty refuses any giteaDB switch after bootstrap, sqlite
				// included, so only the checkpoint brings Gitea back.
				c.Fatalf("after bootstrap (phase %q): %v; restore the phase 0 checkpoint", s.State.Bootstrap.Phase, err)
			}
			c.Errorf("after bootstrap (phase %q): %v", s.State.Bootstrap.Phase, err)
		}
		p1WaitApps(c, 5*time.Minute, "gitea")
		if err := api.Do(ctx, http.MethodGet, "/api/v1/users/"+user, nil, http.StatusOK, nil); err != nil {
			c.Errorf("test user or admin token lost: %v", err)
		}
		if created, err := tc.EnsureRepo(ctx, org, "survivor", "booty-lab B4 probe"); err != nil {
			c.Errorf("test repo or admin token lost: %v", err)
		} else if created {
			c.Errorf("repo %s/survivor was gone after the request", org)
		}
	})

	l.Item(t, "argo-adoption", p1BootstrapTimeout+p1AppsTimeout+10*time.Minute, func(c *labtest.C) {
		need(c, "argo-apps-healthy")
		before := p1UIDs(c)
		since := p1NodeTime(c)
		p1RunBootstrap(c, build.Image, p1BootstrapTimeout)
		want := p1ExpectedApps(c)
		p1WaitAppsOK(c, p1AppsTimeout, func(live []bootstrap.App) []string {
			names := bootstrap.AllNames(want, live, p1Skip...)
			problems := bootstrap.AppProblems(names, live)
			for _, name := range bootstrap.Stale(live, since) {
				if slices.Contains(names, name) {
					problems = append(problems, name+": not reconciled since the re-run at "+since.Format(time.RFC3339))
				}
			}
			return problems
		})
		for _, ch := range bootstrap.UIDChanges(before, p1UIDs(c)) {
			c.Errorf("re-running bootstrap %s", ch)
		}
		out, err := l.Node1.Kubectl(c.Ctx(), "get", "events", "-A", "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		c.Artifact("events.json", []byte(out))
		evs, err := bootstrap.DeleteEvents([]byte(out), since)
		if err != nil {
			c.Fatalf("%v", err)
		}
		for _, ev := range evs {
			c.Errorf("delete event after re-running bootstrap: %s", ev)
		}
	})

	// B20: descheduler v0.37.0 decodes each plugin's args strictly, and
	// namespaceFilter is no DefaultEvictor arg, so every run of the CronJob
	// failed (BackoffLimitExceeded) and nothing was ever descheduled. Run
	// the CronJob once, keep the log, and want the Job to succeed without
	// evicting a velero pod.
	l.Item(t, "descheduler-runs", 10*time.Minute, func(c *labtest.C) {
		need(c, "argo-apps-healthy")
		ctx := c.Ctx()
		p1WaitApps(c, 5*time.Minute, "descheduler")
		job := fmt.Sprintf("lab-descheduler-%d", time.Now().Unix())
		if _, err := l.Node1.Kubectl(ctx, "-n", "kube-system", "create", "job", job, "--from=cronjob/descheduler"); err != nil {
			c.Fatalf("%v", err)
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if _, err := l.Node1.Kubectl(cctx, "-n", "kube-system", "delete", "job", job, "--ignore-not-found", "--wait=false"); err != nil {
				c.Errorf("clean up job %s: %v", job, err)
			}
		}()
		// A failed pod is enough: the Job's six retries would only repeat it.
		var counts string
		err := labenv.Eventually(ctx, 5*time.Minute, p1Poll, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", "kube-system", "get", "job", job, "-o", "jsonpath={.status.succeeded}/{.status.failed}")
			if err != nil {
				return err
			}
			counts = strings.TrimSpace(out)
			if counts == "/" {
				return fmt.Errorf("job %s has no finished pod yet", job)
			}
			return nil
		})
		logs, logErr := l.Node1.Kubectl(ctx, "-n", "kube-system", "logs", "job/"+job, "--tail=-1")
		c.Artifact("descheduler.log", []byte(logs))
		if err != nil {
			c.Fatalf("descheduler: %v", err)
		}
		if logErr != nil {
			c.Errorf("descheduler log: %v", logErr)
		}
		if counts != "1/" {
			c.Fatalf("B20: descheduler Job %s failed (succeeded/failed = %s); see descheduler.log", job, counts)
		}
		for _, pod := range bootstrap.EvictedPods(logs) {
			if strings.HasPrefix(pod, "velero/") {
				c.Errorf("descheduler evicted %s; the DefaultEvictor must leave namespace velero alone", pod)
			}
		}
	})

	l.Item(t, "alertmanager-proxy", 20*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		p1WaitApps(c, 5*time.Minute, "monitoring")
		if out, err := l.Node1.Bootyctl(c.Ctx(), "alert", "list"); err != nil {
			c.Errorf("bootyctl alert list: %v", err)
		} else {
			c.Logf("bootyctl alert list:\n%s", out)
		}
		// The web Alerts view calls these routes (web/src/views/AlertsView.vue).
		api := bootstrap.API{Base: labenv.Node1Booty, Client: l.HTTP()}
		watchdog := func(ctx context.Context, silenced bool) error {
			var resp struct {
				Alerts []alerts.Alert `json:"alerts"`
			}
			if err := api.Do(ctx, http.MethodGet, "/alerts/active", nil, http.StatusOK, &resp); err != nil {
				return err
			}
			for _, a := range resp.Alerts {
				if a.Name == "Watchdog" && a.Source == "prometheus" {
					if a.Silenced != silenced {
						return fmt.Errorf("Watchdog silenced=%t, want %t", a.Silenced, silenced)
					}
					return nil
				}
			}
			return errors.New("no Watchdog alert from Alertmanager in /alerts/active")
		}
		if err := labenv.Eventually(c.Ctx(), 10*time.Minute, p1Poll, func(ctx context.Context) error { return watchdog(ctx, false) }); err != nil {
			c.Fatalf("%v", err)
		}
		var sil monitor.Silence
		in := map[string]string{"alertName": "Watchdog", "comment": "booty-lab phase1", "duration": "10m"}
		if err := api.Do(c.Ctx(), http.MethodPost, "/alerts/silences", in, http.StatusCreated, &sil); err != nil {
			c.Fatalf("create silence: %v", err)
		}
		if sil.ID == "" {
			c.Fatalf("Alertmanager returned no silence ID")
		}
		listed := func(ctx context.Context, want bool) error {
			var resp struct {
				Silences []monitor.Silence `json:"silences"`
			}
			if err := api.Do(ctx, http.MethodGet, "/alerts/silences", nil, http.StatusOK, &resp); err != nil {
				return err
			}
			if got := slices.ContainsFunc(resp.Silences, func(s monitor.Silence) bool { return s.ID == sil.ID }); got != want {
				return fmt.Errorf("silence %s listed=%t, want %t", sil.ID, got, want)
			}
			return nil
		}
		err := labenv.Eventually(c.Ctx(), 2*time.Minute, 5*time.Second, func(ctx context.Context) error {
			return errors.Join(listed(ctx, true), watchdog(ctx, true))
		})
		if err != nil {
			c.Errorf("after creating the silence: %v", err)
		}
		if err := api.Do(c.Ctx(), http.MethodDelete, "/alerts/silences/"+url.PathEscape(sil.ID), nil, http.StatusOK, nil); err != nil {
			c.Fatalf("delete silence: %v", err)
		}
		err = labenv.Eventually(c.Ctx(), 2*time.Minute, 5*time.Second, func(ctx context.Context) error {
			return errors.Join(listed(ctx, false), watchdog(ctx, false))
		})
		if err != nil {
			c.Errorf("after deleting the silence: %v", err)
		}
		// The checks above (bootyctl alert list and the silence checks) go
		// on after an error, so ui-alerts runs only when none of them failed.
		if !c.Failed() {
			passed["alertmanager-proxy"] = true
		}
	})

	// Checklist §1, the web half of the Alertmanager proxy item: the Alerts
	// view lists Watchdog and silences and unsilences it. bootyctl has no
	// silence command, and the item does not ask for one.
	l.Item(t, "ui-alerts", 10*time.Minute, func(c *labtest.C) {
		need(c, "alertmanager-proxy")
		c.Playwright("specs/alerts.spec.ts", map[string]string{"LAB_BOOTY_URL": labenv.Node1Booty})
		// Cross-check through the API, and delete what the UI left behind.
		api := bootstrap.API{Base: labenv.Node1Booty, Client: l.HTTP()}
		var resp struct {
			Silences []monitor.Silence `json:"silences"`
		}
		if err := api.Do(c.Ctx(), http.MethodGet, "/alerts/silences", nil, http.StatusOK, &resp); err != nil {
			c.Fatalf("list silences: %v", err)
		}
		for _, s := range resp.Silences {
			if s.AlertName != "Watchdog" {
				continue
			}
			c.Errorf("the Alerts view left silence %s (%q) on Watchdog", s.ID, s.Comment)
			if err := api.Do(c.Ctx(), http.MethodDelete, "/alerts/silences/"+url.PathEscape(s.ID), nil, http.StatusOK, nil); err != nil {
				c.Errorf("delete silence %s: %v", s.ID, err)
			}
		}
	})

	// B18: k0s runs the scheduler and the controller-manager inside
	// `k0s controller`, with nothing for Prometheus to scrape, so the
	// chart's absent(up{job=...}) rules went pending at their first
	// evaluation and fired as critical 15 minutes later. Booty turns their
	// monitoring off on k0s. alertmanager-proxy saw Watchdog, so Prometheus
	// is evaluating its rules: neither alert may show up, pending or
	// firing, in Prometheus or in GET /alerts/active for two minutes.
	l.Item(t, "control-plane-alerts", 6*time.Minute, func(c *labtest.C) {
		need(c, "alertmanager-proxy")
		api := bootstrap.API{Base: labenv.Node1Booty, Client: l.HTTP()}
		down := func(name string) bool { return name == "KubeSchedulerDown" || name == "KubeControllerManagerDown" }
		err := labenv.EventuallyStable(c.Ctx(), 5*time.Minute, p1Poll, 2*time.Minute, func(ctx context.Context) error {
			prom, err := l.PromAlerts(ctx)
			if err != nil {
				return err
			}
			for _, a := range prom {
				if down(a.Name) {
					return fmt.Errorf("Prometheus has %s %s", a.State, a.Name)
				}
			}
			var resp struct {
				Alerts []alerts.Alert `json:"alerts"`
			}
			if err := api.Do(ctx, http.MethodGet, "/alerts/active", nil, http.StatusOK, &resp); err != nil {
				return err
			}
			for _, a := range resp.Alerts {
				if down(a.Name) {
					return fmt.Errorf("GET /alerts/active lists %s", a.Name)
				}
			}
			return nil
		})
		if err != nil {
			c.Fatalf("B18: %v", err)
		}
	})

	l.Item(t, "adguard", 30*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		ctx := c.Ctx()
		p1WaitApps(c, 10*time.Minute, "adguard")
		for _, d := range []string{"adguard-home", "adguard-home-secondary", "adguardhome-sync"} {
			if _, err := l.Node1.Kubectl(ctx, "-n", "adguard", "rollout", "status", "deployment/"+d, "--timeout=5m"); err != nil {
				c.Errorf("%v", err)
			}
		}
		out, err := l.Node1.Kubectl(ctx, "-n", "adguard", "get", "configmap", "adguard-bootstrap-config", "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		data, err := bootstrap.ConfigMapData([]byte(out))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !strings.Contains(data["AdGuardHome.yaml"], "schema_version: 28") {
			c.Errorf("adguard/adguard-bootstrap-config has no schema_version: 28")
		}
		for _, d := range []string{"adguard-home", "adguard-home-secondary"} {
			logs, err := l.Node1.Kubectl(ctx, "-n", "adguard", "logs", "deployment/"+d, "--all-containers")
			if err != nil {
				c.Errorf("%v", err)
				continue
			}
			c.Artifact(d+".log", []byte(logs))
			for _, line := range bootstrap.MigrationErrors(logs) {
				c.Errorf("%s: %s", d, line)
			}
		}
		name := "x." + labenv.LabDomain + "."
		for _, server := range []string{labenv.AdGuardIP, bootstrap.AdGuardSecondaryIP} {
			err := labenv.Eventually(ctx, 5*time.Minute, p1Poll, func(ctx context.Context) error {
				addrs, err := p1Resolve(ctx, server, name)
				if err != nil {
					return err
				}
				if !slices.Equal(addrs, []string{labenv.GatewayIP}) {
					return fmt.Errorf("%s answers %v, want [%s]", name, addrs, labenv.GatewayIP)
				}
				return nil
			})
			if err != nil {
				c.Errorf("AdGuard at %s: %v", server, err)
			}
		}
		var syncLogs string
		err = labenv.Eventually(ctx, 12*time.Minute, 30*time.Second, func(ctx context.Context) error {
			logs, err := l.Node1.Kubectl(ctx, "-n", "adguard", "logs", "deployment/adguardhome-sync")
			if err != nil {
				return err
			}
			syncLogs = logs
			if !bootstrap.SyncRan(logs) {
				return errors.New("adguardhome-sync has not logged a finished sync")
			}
			return nil
		})
		c.Artifact("adguardhome-sync.log", []byte(syncLogs))
		if err != nil {
			c.Errorf("%v", err)
		}
	})

	l.Item(t, "velero", 40*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		ctx := c.Ctx()
		if minioErr != nil {
			c.Fatalf("%v (run `hack/lab/lab up`)", minioErr)
		}
		cmd := l.Node1.Command(ctx, bootstrap.BackupsScript(minio))
		cmd.Stdin = strings.NewReader(minio.SecretKey + "\n")
		out, err := labenv.Output(cmd)
		if err != nil {
			c.Fatalf("platform backups --enable: %v", err)
		}
		c.Logf("platform backups: %s", strings.TrimSpace(out))
		passed["backups-enabled"] = true
		p1WaitApps(c, 10*time.Minute, "velero")
		err = labenv.Eventually(ctx, 10*time.Minute, p1Poll, func(ctx context.Context) error {
			phase, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "backupstoragelocations.velero.io", "default", "-o", "jsonpath={.status.phase}")
			if err != nil {
				return err
			}
			if phase != "Available" {
				return fmt.Errorf("BackupStorageLocation velero/default is %q", phase)
			}
			return nil
		})
		if err != nil {
			c.Fatalf("%v", err)
		}
		value := "lab-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		backup := "lab-t1-" + strconv.FormatInt(time.Now().Unix(), 10)
		restore := backup + "-restore"
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroTestObjects(value))); err != nil {
			c.Fatalf("create %s: %v", bootstrap.VeleroTestNamespace, err)
		}
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroBackup(backup, bootstrap.VeleroTestNamespace))); err != nil {
			c.Fatalf("create Backup %s: %v", backup, err)
		}
		p1WaitVelero(c, "backups.velero.io", "Backup", backup)
		if _, err := l.Node1.Kubectl(ctx, "delete", "namespace", bootstrap.VeleroTestNamespace, "--wait=true", "--timeout=5m"); err != nil {
			c.Fatalf("delete %s: %v", bootstrap.VeleroTestNamespace, err)
		}
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroRestore(restore, backup))); err != nil {
			c.Fatalf("create Restore %s: %v", restore, err)
		}
		p1WaitVelero(c, "restores.velero.io", "Restore", restore)
		out, err = l.Node1.Kubectl(ctx, "-n", bootstrap.VeleroTestNamespace, "get", "configmap", "lab-data", "-o", "json")
		if err != nil {
			c.Fatalf("restored ConfigMap: %v", err)
		}
		data, err := bootstrap.ConfigMapData([]byte(out))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if data["value"] != value {
			c.Errorf("restored ConfigMap value %q, want %q", data["value"], value)
		}
		if _, err := l.Node1.Kubectl(ctx, "delete", "namespace", bootstrap.VeleroTestNamespace, "--wait=false"); err != nil {
			c.Errorf("clean up %s: %v", bootstrap.VeleroTestNamespace, err)
		}
		if !c.Failed() {
			passed["velero"] = true
		}
	})

	// B22: Booty's Velero backs pod volumes up with its file-system backup
	// (defaultVolumesToFsBackup), which skips every hostPath PV. Booty's
	// local-path class makes local PVs (its defaultVolumeType annotation),
	// which the kubelet mounts into the pod's volumes directory, where the
	// node-agent reads them. Check that the claim's PV is local, back the
	// claim up, delete its namespace, restore it and read the marker back.
	// The podvolumebackups.yaml artifact shows what Velero backed up.
	l.Item(t, "velero-fsb", 30*time.Minute, func(c *labtest.C) {
		need(c, "velero")
		ctx := c.Ctx()
		ns := bootstrap.VeleroFSBNamespace
		marker := bootstrap.VeleroFSBDir + "/marker"
		value := "lab-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		backup := "lab-fsb-" + strconv.FormatInt(time.Now().Unix(), 10)
		restore := backup + "-restore"
		defer func() {
			_, _ = l.Node1.Kubectl(context.WithoutCancel(ctx), "delete", "namespace", ns, "--ignore-not-found", "--wait=false")
		}()
		holderReady := func(when string) {
			if _, err := l.Node1.Kubectl(ctx, "-n", ns, "wait", "pod/holder", "--for=condition=Ready", "--timeout=5m"); err != nil {
				c.Fatalf("pod %s/holder %s: %v", ns, when, err)
			}
		}
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroFSBObjects())); err != nil {
			c.Fatalf("create %s: %v", ns, err)
		}
		holderReady("before the backup")
		pv, err := l.Node1.Kubectl(ctx, "-n", ns, "get", "pvc", "data", "-o", "jsonpath={.spec.volumeName}")
		if pv = strings.TrimSpace(pv); err != nil || pv == "" {
			c.Fatalf("PVC %s/data is not bound (%q, %v)", ns, pv, err)
		}
		path, err := l.Node1.Kubectl(ctx, "get", "pv", pv, "-o", "jsonpath={.spec.local.path}")
		if err != nil {
			c.Fatalf("read PV %s: %v", pv, err)
		}
		if strings.TrimSpace(path) == "" {
			c.Errorf("B22: PV %s of the local-path claim %s/data is not a local volume, and Velero's file-system backup skips hostPath PVs", pv, ns)
		}
		if _, err := l.Node1.Kubectl(ctx, "-n", ns, "exec", "holder", "--", "sh", "-c", "printf %s "+value+" > "+marker); err != nil {
			c.Fatalf("write %s: %v", marker, err)
		}
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroBackup(backup, ns))); err != nil {
			c.Fatalf("create Backup %s: %v", backup, err)
		}
		defer func() {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if out, err := l.Node1.Kubectl(cctx, "-n", "velero", "get", "podvolumebackups.velero.io", "-l", "velero.io/backup-name="+backup, "-o", "yaml"); err == nil {
				c.Artifact("podvolumebackups.yaml", []byte(out))
			} else {
				c.Logf("list PodVolumeBackups: %v", err)
			}
		}()
		p1WaitVelero(c, "backups.velero.io", "Backup", backup)
		if phases, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "podvolumebackups.velero.io", "-l", "velero.io/backup-name="+backup, "-o", "jsonpath={.items[*].status.phase}"); err != nil {
			c.Errorf("list PodVolumeBackup phases of Backup %s: %v", backup, err)
		} else if phases = strings.TrimSpace(phases); phases != "Completed" {
			c.Errorf("B22: Backup %s has PodVolumeBackups in phases %q, want one Completed; see podvolumebackups.yaml", backup, phases)
		}
		if _, err := l.Node1.Kubectl(ctx, "delete", "namespace", ns, "--wait=true", "--timeout=5m"); err != nil {
			c.Fatalf("delete %s: %v", ns, err)
		}
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroRestore(restore, backup))); err != nil {
			c.Fatalf("create Restore %s: %v", restore, err)
		}
		p1WaitVelero(c, "restores.velero.io", "Restore", restore)
		holderReady("after the restore")
		got, err := l.Node1.Kubectl(ctx, "-n", ns, "exec", "holder", "--", "cat", marker)
		if got = strings.TrimSpace(got); err != nil || got != value {
			c.Errorf("B22: after a Velero backup and restore of a local-path claim, %s holds %q (%v), want %q; see podvolumebackups.yaml", marker, got, err, value)
		}
		if !c.Failed() {
			passed["velero-fsb"] = true
		}
	})

	// B25: Velero runs a repository-maintenance Job for each kopia
	// repository every hour, in namespace velero, and the Job's pod has the
	// server's emptyDir volumes. Both Schedules back up namespace velero by
	// file system. A backup that lists such a pod while it runs makes
	// PodVolumeBackups for those volumes, which fail once the pod has
	// finished, and the Backup ends PartiallyFailed. Booty's Velero values
	// give every maintenance pod Velero's exclude label through the global
	// podLabels of the chart's velero-repo-maintenance ConfigMap. Check the
	// ConfigMap, start a maintenance Job of phase1/velero-fsb's repository
	// by lowering its maintenance frequency, and check the label on the
	// Job's pod. Then back up namespace velero while that finished pod is
	// still there: the Backup must list no maintenance pod. A finished pod
	// races nothing, so without the fix the Backup completes and lists it.
	// The Backup is a plain one, not one made from a Schedule, so it counts
	// toward no Argo CD Application's health. Then `velero backup delete`,
	// the CHANGELOG's way (#188) to clear a PartiallyFailed Backup, must
	// remove the Backup for good: the backup sync undoes a `kubectl delete`.
	// Last, the velero Application must still be Synced and Healthy.
	l.Item(t, "velero-maint-excluded", 40*time.Minute, func(c *labtest.C) {
		need(c, "velero", "velero-fsb")
		ctx := c.Ctx()
		repo := bootstrap.VeleroFSBNamespace + "-default-kopia"
		out, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "configmap", "velero-repo-maintenance", "-o", "json")
		if err != nil {
			c.Fatalf("ConfigMap velero/velero-repo-maintenance: %v", err)
		}
		c.Artifact("velero-repo-maintenance.json", []byte(out))
		if labels, err := bootstrap.VeleroMaintenancePodLabels([]byte(out)); err != nil {
			c.Errorf("ConfigMap velero/velero-repo-maintenance: %v; see velero-repo-maintenance.json", err)
		} else if labels[bootstrap.VeleroExcludeLabel] != "true" {
			c.Errorf("B25: the global podLabels of ConfigMap velero/velero-repo-maintenance are %v, without %s=true; see velero-repo-maintenance.json", labels, bootstrap.VeleroExcludeLabel)
		}

		phase, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "backuprepositories.velero.io", repo, "-o", "jsonpath={.status.phase}")
		if phase = strings.TrimSpace(phase); err != nil || phase != "Ready" {
			c.Fatalf("BackupRepository velero/%s is %q (%v); phase1/velero-fsb's Backup makes it", repo, phase, err)
		}
		freq, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "backuprepositories.velero.io", repo, "-o", "jsonpath={.spec.maintenanceFrequency}")
		if freq = strings.TrimSpace(freq); err != nil || freq == "" {
			c.Fatalf("maintenance frequency of BackupRepository velero/%s: %q, %v", repo, freq, err)
		}
		jobNames := func(ctx context.Context) ([]string, error) {
			out, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "jobs.batch", "-l", "velero.io/repo-name="+repo, "-o", "jsonpath={.items[*].metadata.name}")
			return strings.Fields(out), err
		}
		before, err := jobNames(ctx)
		if err != nil {
			c.Fatalf("list the maintenance Jobs of %s: %v", repo, err)
		}
		setFreq := func(ctx context.Context, f string) error {
			_, err := l.Node1.Kubectl(ctx, "-n", "velero", "patch", "backuprepositories.velero.io", repo, "--type=merge", "-p", `{"spec":{"maintenanceFrequency":"`+f+`"}}`)
			return err
		}
		restored := false
		restore := func(ctx context.Context) {
			if restored {
				return
			}
			if err := setFreq(ctx, freq); err != nil {
				c.Errorf("set the maintenance frequency of BackupRepository velero/%s back to %s: %v", repo, freq, err)
				return
			}
			restored = true
		}
		defer restore(context.WithoutCancel(ctx))
		// phase1/velero-fsb made the repository more than a minute ago, so a
		// 1m frequency makes it due. A spec change makes Velero reconcile
		// the repository at once, and Velero reconciles every repository
		// every 5 minutes anyway.
		if err := setFreq(ctx, "1m"); err != nil {
			c.Fatalf("lower the maintenance frequency of BackupRepository velero/%s: %v", repo, err)
		}
		var job string
		var complete bool
		err = labenv.Eventually(ctx, 10*time.Minute, p1Poll, func(ctx context.Context) error {
			names, err := jobNames(ctx)
			if err != nil {
				return err
			}
			for _, n := range names {
				if slices.Contains(before, n) {
					continue
				}
				out, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "jobs.batch", n, "-o", `jsonpath={.status.conditions[?(@.status=="True")].type}`)
				if err != nil {
					return err
				}
				conds := strings.Fields(out)
				if !slices.Contains(conds, "Complete") && !slices.Contains(conds, "Failed") {
					return fmt.Errorf("maintenance Job velero/%s has not finished (conditions %q)", n, conds)
				}
				job, complete = n, slices.Contains(conds, "Complete")
				return nil
			}
			return fmt.Errorf("no new maintenance Job of %s yet (it had %q)", repo, before)
		})
		restore(ctx)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !complete {
			if out, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "jobs.batch", job, "-o", "yaml"); err == nil {
				c.Artifact("job.yaml", []byte(out))
			}
			c.Fatalf("maintenance Job velero/%s failed; see job.yaml", job)
		}
		out, err = l.Node1.Kubectl(ctx, "-n", "velero", "get", "pods", "-l", "batch.kubernetes.io/job-name="+job, "-o", "json")
		if err != nil {
			c.Fatalf("pods of Job velero/%s: %v", job, err)
		}
		pods, err := bootstrap.ObjectLabels([]byte(out))
		if err != nil || len(pods) == 0 {
			c.Fatalf("pods of Job velero/%s: %d, %v", job, len(pods), err)
		}
		for pod, labels := range pods {
			if labels[bootstrap.VeleroExcludeLabel] != "true" {
				c.Errorf("B25: maintenance pod %s has the labels %v, without %s=true", pod, labels, bootstrap.VeleroExcludeLabel)
			}
		}

		// The chart's Deployment selector (app.kubernetes.io/name and
		// app.kubernetes.io/instance) matches the node-agent pods too, so
		// `kubectl exec deploy/velero` can pick a node-agent pod, which has
		// no velero container. Only the server pod carries name=velero.
		out, err = l.Node1.Kubectl(ctx, "-n", "velero", "get", "pods", "-l", "name=velero", "--field-selector=status.phase=Running", "-o", "name")
		if err != nil {
			c.Fatalf("Velero server pod: %v", err)
		}
		server, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		if server == "" {
			c.Fatalf("no Running Velero server pod (label name=velero) in namespace velero")
		}
		backup := "lab-maint-" + strconv.FormatInt(time.Now().Unix(), 10)
		velero := func(ctx context.Context, args ...string) (string, error) {
			return l.Node1.Kubectl(ctx, append([]string{"-n", "velero", "exec", server, "-c", "velero", "--", "/velero"}, args...)...)
		}
		deleted := false
		defer func() {
			if deleted {
				return
			}
			if _, err := velero(context.WithoutCancel(ctx), "backup", "delete", backup, "--confirm"); err != nil {
				c.Logf("delete Backup %s: %v", backup, err)
			}
		}()
		if _, err := l.Node1.Run(ctx, bootstrap.ApplyScript(bootstrap.VeleroBackup(backup, "velero"))); err != nil {
			c.Fatalf("create Backup %s: %v", backup, err)
		}
		p1WaitVelero(c, "backups.velero.io", "Backup", backup)
		out, err = velero(ctx, "backup", "describe", backup, "--details", "-o", "json")
		c.Artifact("backup-describe.json", []byte(out))
		if err != nil {
			c.Fatalf("velero backup describe %s: %v", backup, err)
		}
		listed, err := bootstrap.VeleroBackupPods([]byte(out))
		if err != nil {
			c.Fatalf("%v; see backup-describe.json", err)
		}
		// The server pod is in every backup of namespace velero, so its entry
		// shows that the resource list was read.
		if !slices.ContainsFunc(listed, func(p string) bool {
			return strings.HasPrefix(p, "velero/velero-") && !bootstrap.IsVeleroMaintenancePod(p)
		}) {
			c.Errorf("Backup %s lists no Velero server pod (%q), so its resource list cannot show which pods it leaves out; see backup-describe.json", backup, listed)
		}
		if m := bootstrap.VeleroMaintenancePods(listed); len(m) > 0 {
			c.Errorf("B25: Backup %s of namespace velero lists the repository-maintenance pods %q; see backup-describe.json", backup, m)
		}

		if _, err := velero(ctx, "backup", "delete", backup, "--confirm"); err != nil {
			c.Fatalf("velero backup delete %s --confirm: %v", backup, err)
		}
		deleted = true
		// The backup sync is due every minute but skips a location synced
		// less than a minute ago, so it runs about every two minutes: a
		// Backup that it brings back from the bucket shows up within the
		// 3-minute hold.
		err = labenv.EventuallyStable(ctx, 5*time.Minute, p1Poll, 3*time.Minute, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", "velero", "get", "backups.velero.io", backup, "--ignore-not-found", "-o", "name")
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) != "" {
				return fmt.Errorf("Backup velero/%s still exists", backup)
			}
			return nil
		})
		if err != nil {
			c.Errorf("after velero backup delete %s --confirm: %v", backup, err)
		}
		// Argo CD counts the Backups of both Schedules toward the velero
		// Application's health, and a PartiallyFailed one turns it Degraded.
		// The lab's own Backups carry no tracking ID.
		p1WaitApps(c, 5*time.Minute, "velero")
	})

	l.Item(t, "addons", 2*time.Minute, func(c *labtest.C) {
		need(c, "up")
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "addons")
		c.Artifact("addons.txt", []byte(out))
		if err != nil {
			c.Fatalf("platform addons: %v", err)
		}
		rows, err := bootstrap.ParseAddons(out)
		if err != nil {
			c.Fatalf("%v", err)
		}
		backups := bootstrap.AddonWant{Name: "backups", State: "off"}
		if passed["backups-enabled"] {
			backups = bootstrap.AddonWant{Name: "backups", State: "on", Contains: []string{"bucket=" + minio.Bucket, "creds=true"}}
		}
		// B23: Spegel stays on in solo but deploys only in fleet mode.
		spegel := bootstrap.AddonWant{Name: "spegel", State: "on"}
		if p1MustStatus(c).State.Mode == platform.ModeSolo {
			spegel.Contains = []string{"(fleet only: deploys at fleet promote)"}
		}
		wants := []bootstrap.AddonWant{
			backups,
			{Name: "kured", State: "on"},
			{Name: "descheduler", State: "on"},
			spegel,
			{Name: "storage", State: "off"},
			{Name: "coredns", State: "on"},
			{Name: "adguard", State: "on", Contains: []string{"replicas=2", "ip=" + labenv.AdGuardIP}},
		}
		for _, p := range bootstrap.AddonProblems(rows, wants) {
			c.Errorf("platform addons: %s", p)
		}
	})

	// B17: Booty no longer renders the kured-uncordon safety-net CronJob,
	// whose /bin/sh was missing from its kubectl image so that it failed
	// every 10 minutes. kured uncordons the nodes it reboots itself.
	l.Item(t, "no-kured-uncordon", 2*time.Minute, func(c *labtest.C) {
		need(c, "argo-apps-healthy")
		out, err := l.Node1.Kubectl(c.Ctx(), "-n", "kube-system", "get", "cronjob", "kured-uncordon", "--ignore-not-found", "-o", "name")
		if err != nil {
			c.Fatalf("%v", err)
		}
		if name := strings.TrimSpace(out); name != "" {
			c.Errorf("B17: kube-system still has %s", name)
		}
	})

	// Z3: with BOOTY_IMAGE set and no --booty-image, a bootstrap must record
	// $BOOTY_IMAGE (what `platform status` shows), and nothing Booty renders
	// with it may fall back to the floating :latest tag. The lab's own
	// bootstrap passes --booty-image, so the probe runs pkg/platform's
	// bootstrap and render in-process, where both defaults live. A fix only
	// in the render's default leaves the recorded image empty and still
	// fails. It also checks that `bootyctl platform status` prints the
	// recorded image with its source.
	l.Item(t, "default-image-not-latest", 2*time.Minute, func(c *labtest.C) {
		need(c, "up")
		if buildErr != nil {
			c.Fatalf("%v (run `hack/lab/lab up`)", buildErr)
		}
		s := p1MustStatus(c)
		c.Logf("platform status shows Booty image %q from the lab's --booty-image", s.State.Bootstrap.BootyImage)
		if img := s.State.Bootstrap.BootyImage; img != "" {
			out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "status")
			if err != nil {
				c.Fatalf("platform status: %v", err)
			}
			if want := "Booty image: " + img + " (given)"; !strings.Contains(out, want) {
				c.Errorf("Z3: `bootyctl platform status` does not print %q:\n%s", want, out)
			}
		} else {
			c.Logf("no bootstrap has recorded a Booty image yet; skipping the platform status check")
		}
		prev, had := os.LookupEnv(config.BootyImageEnv)
		defer func() {
			if had {
				_ = os.Setenv(config.BootyImageEnv, prev)
			} else {
				_ = os.Unsetenv(config.BootyImageEnv)
			}
		}()
		if err := os.Setenv(config.BootyImageEnv, build.Image); err != nil {
			c.Fatalf("%v", err)
		}
		dir, err := os.MkdirTemp("", "booty-lab-z3-")
		if err != nil {
			c.Fatalf("%v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		image, err := bootstrap.RecordedBootyImage(c.Ctx(), dir, s.State, "")
		if err != nil {
			c.Fatalf("%v", err)
		}
		c.Logf("a bootstrap without --booty-image records Booty image %q", image)
		if image != build.Image {
			c.Errorf("Z3: with %s=%s and no --booty-image, a bootstrap records Booty image %q, so platform status does not show the image in use", config.BootyImageEnv, build.Image, image)
		}
		files, err := platform.RenderGitOpsRepo(platform.TemplateOptions{State: s.State, Repo: s.State.Bootstrap.Repo, BootyURL: s.BootyURL, BootyImage: image})
		if err != nil {
			c.Fatalf("%v", err)
		}
		if latest := bootstrap.FilesWith(files, bootstrap.LatestImage); len(latest) > 0 {
			c.Errorf("Z3: with %s=%s and no --booty-image, a bootstrap records %q and Booty renders %s in %s", config.BootyImageEnv, build.Image, image, bootstrap.LatestImage, strings.Join(latest, ", "))
		}
	})

	l.Item(t, "fleet-promote", 15*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		// The output carries the enrollment token: never log or save it.
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "promote", "--yes")
		if err != nil {
			c.Fatalf("fleet promote --yes: %v", err)
		}
		if joinURL, joinToken, err = bootstrap.ParsePromote(out); err != nil {
			c.Fatalf("%v", err)
		}
		if mode := p1MustStatus(c).State.Mode; mode != platform.ModeFleet {
			c.Fatalf("mode %q after fleet promote, want %q", mode, platform.ModeFleet)
		}
		p1WaitNodes(c, 10*time.Minute, "", labenv.Node1.Name)
		passed["fleet-promote"] = true
	})

	l.Item(t, "join-node2", 30*time.Minute, func(c *labtest.C) {
		need(c, "fleet-promote")
		// B24: as on node1 before `up`.
		if _, err := l.Node2.Run(c.Ctx(), labenv.ShellQuote("rm", "-f", infra.StaleContainerdDropIn)); err != nil {
			c.Fatalf("remove %s on node2: %v", infra.StaleContainerdDropIn, err)
		}
		cmd := l.Node2.Command(c.Ctx(), bootstrap.JoinScript(joinURL))
		cmd.Stdin = strings.NewReader(joinToken + "\n")
		out, err := labenv.Output(cmd)
		c.Artifact("join.log", []byte(out))
		if err != nil {
			c.Fatalf("bootyctl join on node2: %v", err)
		}
		if !strings.Contains(out, "Joined fleet at") {
			c.Fatalf("bootyctl join did not print \"Joined fleet at\"; see join.log")
		}
		p1CheckContainerdDropIn(c, l.Node2)
		p1WaitNodes(c, 15*time.Minute, "", labenv.Node1.Name, labenv.Node2.Name)
		var h hardware.Host
		api := bootstrap.API{Base: labenv.Node1Booty, Client: l.HTTP()}
		if err := api.Do(c.Ctx(), http.MethodGet, "/hosts?mac="+url.QueryEscape(labenv.Node2.MAC), nil, http.StatusOK, &h); err != nil {
			c.Fatalf("node2 in hosts: %v", err)
		}
		if h.Hostname != labenv.Node2.Name || h.Role != hardware.RoleWorker {
			c.Errorf("host %s: hostname %q role %q, want %q %q", labenv.Node2.MAC, h.Hostname, h.Role, labenv.Node2.Name, hardware.RoleWorker)
		}
		passed["join-node2"] = true
	})

	// B23: Booty renders Spegel from fleet-promote on, and Spegel is Ready
	// only with a peer on another node, so it waits for node2. Until then
	// its pod on node1 fails the chart's 180 s startup probe and backs off
	// for up to 5 minutes.
	l.Item(t, "spegel-healthy", 15*time.Minute, func(c *labtest.C) {
		need(c, "join-node2")
		p1WaitApps(c, 10*time.Minute, "spegel")
		out, err := l.Node1.Kubectl(c.Ctx(), "-n", "spegel", "get", "daemonsets", "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := bootstrap.DaemonSetsReady([]byte(out)); err != nil {
			c.Fatalf("B23: %v", err)
		}
		passed["spegel-healthy"] = true
	})

	// B24: Booty's containerd drop-in sets config_path to
	// /etc/containerd/certs.d, where Spegel writes its mirror config. The
	// default config_path, a two-directory list, reaches no hosts.toml in
	// containerd 2.3, which leaves the CRI image config out of `crictl
	// info`, so the item checks the drop-in by use: a pull on node1 must
	// reach Spegel's registry.
	l.Item(t, "spegel-mirror", 10*time.Minute, func(c *labtest.C) {
		need(c, "spegel-healthy")
		ctx := c.Ctx()
		// Phase 0 writes this file too (docker.io through the lab cache), so
		// look for the mirror target only Spegel writes: its host port on
		// node1's IP. The lab keeps Booty's default port.
		mirror := "http://" + labenv.Node1.IP + ":" + strconv.Itoa(platform.DefaultSpegelHostPort)
		if _, err := l.Node1.Run(ctx, labenv.ShellQuote("grep", "-qF", mirror, bootstrap.SpegelHostsFile)); err != nil {
			c.Fatalf("Spegel wrote no %s mirror into %s on node1: %v", mirror, bootstrap.SpegelHostsFile, err)
		}
		before, err := p1SpegelRequests(ctx, l)
		if err != nil {
			c.Fatalf("query Spegel's request count before the pull: %v", err)
		}
		cleanup := p1PullOnNode1(c, l, "lab-spegel-pull")
		defer cleanup()
		err = labenv.Eventually(ctx, 3*time.Minute, p1Poll, func(ctx context.Context) error {
			after, err := p1SpegelRequests(ctx, l)
			if err != nil {
				return err
			}
			if after <= before {
				return fmt.Errorf("Spegel's registry counted %v requests before the pull and %v after", before, after)
			}
			return nil
		})
		if err != nil {
			c.Errorf("B24: containerd on node1 pulled %s without asking Spegel, so it does not read %s: %v", platform.LocalPathHelperImage, bootstrap.SpegelHostsFile, err)
		}
	})

	// Install-layout spec §5: node2's health report, sent by the node-health
	// script `bootyctl join` installs under platform.VarLib, lists a unit that
	// failed and is [] once that unit is reset. The report is triggered, not
	// left to the timer.
	l.Item(t, "node-health-failed-units", 5*time.Minute, func(c *labtest.C) {
		need(c, "join-node2")
		unit := bootstrap.HealthProbeUnit
		defer func() {
			// Reset the unit even when the item fails or times out.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if _, err := l.Node2.Run(ctx, bootstrap.ResetFailedScript(unit)); err != nil {
				c.Errorf("reset %s on node2: %v", unit, err)
			}
		}()
		if _, err := l.Node2.Run(c.Ctx(), bootstrap.FailUnitScript(unit)); err != nil {
			c.Fatalf("fail %s on node2: %v", unit, err)
		}
		p1HealthReport(c, unit, true)
		if _, err := l.Node2.Run(c.Ctx(), bootstrap.ResetFailedScript(unit)); err != nil {
			c.Fatalf("reset %s on node2: %v", unit, err)
		}
		p1HealthReport(c, unit, false)
	})

	// Z2: `bootyctl join` detects ZFS on node2 as up did on node1, so both
	// nodes carry the label the ZFS agent schedules on.
	l.Item(t, "zfs-label", 5*time.Minute, func(c *labtest.C) {
		need(c, "join-node2")
		p1WaitNodes(c, 2*time.Minute, platform.ZFSNodeLabel, labenv.Node1.Name, labenv.Node2.Name)
	})

	// B26: k0s, containerd, the kubelet, the control plane and the pods that
	// run as root share root's inotify instances, about 140 on node1 once
	// the platform is up, and the kernel allows 128 per user. `bootyctl up`
	// and `join` write Booty's sysctl drop-in and apply it before k0s
	// starts, so both nodes must run with at least its limits. The journal
	// counts in the artifacts are not judged: under the kernel's limits the
	// lab found the errors in node1's boots from phase 6 on.
	l.Item(t, "inotify-limits", 5*time.Minute, func(c *labtest.C) {
		need(c, "join-node2")
		want := k0s.InotifySysctlFile()
		for _, node := range []labenv.Remote{l.Node1, l.Node2} {
			name := node.Machine.Name
			got, err := node.Run(c.Ctx(), labenv.ShellQuote("cat", want.Path))
			if err != nil {
				c.Errorf("B26: %v", err)
			} else if got != want.Contents {
				c.Errorf("B26: %s on %s is %q, want %q", want.Path, name, got, want.Contents)
			}
			out, err := node.Run(c.Ctx(), bootstrap.InotifyScript())
			c.Artifact(name+"-inotify.txt", []byte(out))
			if err != nil {
				c.Errorf("B26: %v", err)
				continue
			}
			for _, p := range bootstrap.InotifyProblems(out) {
				c.Errorf("B26: %s: %s", name, p)
			}
		}
	})

	// B6 runs last, after the join, so k0s has had every chance to
	// reconcile its own CoreDNS over Booty's Corefile.
	l.Item(t, "coredns-addon", 10*time.Minute, func(c *labtest.C) {
		need(c, "bootstrap")
		p1WaitApps(c, 5*time.Minute, "coredns")
		want := "template IN A " + labenv.LabDomain
		end := time.Now().Add(3 * time.Minute)
		for {
			apps, _, err := p1Apps(c.Ctx(), l)
			if err != nil {
				c.Fatalf("%v", err)
			}
			if p := bootstrap.AppProblems([]string{"coredns"}, apps); len(p) > 0 {
				c.Fatalf("B6: %s", strings.Join(p, "; "))
			}
			out, err := l.Node1.Kubectl(c.Ctx(), "-n", "kube-system", "get", "configmap", "coredns", "-o", "json")
			if err != nil {
				c.Fatalf("%v", err)
			}
			data, err := bootstrap.ConfigMapData([]byte(out))
			if err != nil {
				c.Fatalf("%v", err)
			}
			if !strings.Contains(data["Corefile"], want) {
				c.Artifact("Corefile", []byte(data["Corefile"]))
				c.Fatalf("B6: kube-system/coredns lost Booty's %q", want)
			}
			if time.Now().After(end) {
				return
			}
			select {
			case <-c.Ctx().Done():
				c.Fatalf("%v", c.Ctx().Err())
			case <-time.After(15 * time.Second):
			}
		}
	})
}

// p1Status reads `bootyctl platform status --json`. A failed bootstrap
// makes bootyctl print the JSON and exit non-zero, so stdout is parsed even
// when the command fails.
func p1Status(ctx context.Context, l *labtest.Lab) (bootstrap.Status, error) {
	out, err := l.Node1.Bootyctl(ctx, "platform", "status", "--json")
	s, perr := bootstrap.ParseStatus(out)
	if perr != nil {
		if err != nil {
			return s, err
		}
		return s, perr
	}
	return s, nil
}

// p1MustStatus is p1Status that ends the item on error.
func p1MustStatus(c *labtest.C) bootstrap.Status {
	s, err := p1Status(c.Ctx(), c.Lab())
	if err != nil {
		c.Fatalf("%v", err)
	}
	return s
}

// p1RunBootstrap runs `platform bootstrap --booty-image image` and polls the
// status JSON until that run is ready. It polls instead of using `--watch`
// so that a failed run leaves its last status as an artifact.
func p1RunBootstrap(c *labtest.C, image string, timeout time.Duration) bootstrap.Status {
	l := c.Lab()
	prev := p1MustStatus(c).State.Bootstrap.StartedAt
	if _, err := l.Node1.Bootyctl(c.Ctx(), "platform", "bootstrap", "--booty-image", image); err != nil {
		c.Fatalf("platform bootstrap: %v", err)
	}
	var last bootstrap.Status
	var failed error
	err := labenv.Eventually(c.Ctx(), timeout, p1Poll, func(ctx context.Context) error {
		s, err := p1Status(ctx, l)
		if err != nil {
			return err
		}
		last = s
		err = bootstrap.BootstrapDone(s, prev)
		if errors.Is(err, bootstrap.ErrBootstrapFailed) {
			failed = err
			return nil
		}
		return err
	})
	if failed != nil || err != nil {
		if data, merr := json.MarshalIndent(last.State.Bootstrap, "", "  "); merr == nil {
			c.Artifact("bootstrap-status.json", data)
		}
		c.Fatalf("%v", errors.Join(failed, err))
	}
	return last
}

// p1ExpectedApps renders the GitOps repo from the live state and returns
// the Applications it defines.
func p1ExpectedApps(c *labtest.C) []string {
	s := p1MustStatus(c)
	files, err := platform.RenderGitOpsRepo(platform.TemplateOptions{
		State: s.State, Repo: s.State.Bootstrap.Repo, BootyImage: s.State.Bootstrap.BootyImage, BootyURL: s.BootyURL,
	})
	if err != nil {
		c.Fatalf("render the GitOps repo: %v", err)
	}
	apps, err := bootstrap.ExpectedApps(files)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return apps
}

// p1Apps returns the live Argo CD Applications and the raw JSON.
func p1Apps(ctx context.Context, l *labtest.Lab) ([]bootstrap.App, string, error) {
	out, err := l.Node1.Kubectl(ctx, "-n", "argocd", "get", "applications.argoproj.io", "-o", "json")
	if err != nil {
		return nil, out, err
	}
	apps, err := bootstrap.ParseApps([]byte(out))
	return apps, out, err
}

// p1WaitApps waits until the named Applications have stayed Synced/Healthy
// for p1AppsHold.
func p1WaitApps(c *labtest.C, timeout time.Duration, names ...string) {
	p1WaitAppsOK(c, timeout, func(live []bootstrap.App) []string { return bootstrap.AppProblems(names, live) })
}

// p1WaitAppsOK polls the live Applications until problems has returned none
// on every poll for p1AppsHold.
func p1WaitAppsOK(c *labtest.C, timeout time.Duration, problems func(live []bootstrap.App) []string) {
	var raw string
	err := labenv.EventuallyStable(c.Ctx(), timeout, p1Poll, p1AppsHold, func(ctx context.Context) error {
		apps, out, err := p1Apps(ctx, c.Lab())
		if err != nil {
			return err
		}
		raw = out
		if p := problems(apps); len(p) > 0 {
			return errors.New(strings.Join(p, "; "))
		}
		return nil
	})
	if err != nil {
		c.Artifact("applications.json", []byte(raw))
		c.Fatalf("Argo CD Applications: %v", err)
	}
}

// p1WaitNodes waits until the named nodes are Ready and, when label is set,
// carry label=true.
func p1WaitNodes(c *labtest.C, timeout time.Duration, label string, names ...string) {
	err := labenv.Eventually(c.Ctx(), timeout, p1Poll, func(ctx context.Context) error {
		out, err := c.Lab().Node1.Kubectl(ctx, "get", "nodes", "-o", "json")
		if err != nil {
			return err
		}
		nodes, err := bootstrap.ParseNodes([]byte(out))
		if err != nil {
			return err
		}
		if p := bootstrap.NodeProblems(nodes, names, label); len(p) > 0 {
			return errors.New(strings.Join(p, "; "))
		}
		return nil
	})
	if err != nil {
		c.Fatalf("nodes: %v", err)
	}
}

// p1SpegelRequests is how many registry requests (/v2/...) Spegel has
// served on every node, from the http_request_duration_seconds histogram
// its ServiceMonitor scrapes. No series yet counts as 0.
func p1SpegelRequests(ctx context.Context, l *labtest.Lab) (float64, error) {
	samples, err := l.PromQuery(ctx, `sum(http_request_duration_seconds_count{namespace="spegel",handler="/v2/*"})`)
	if err != nil {
		return 0, err
	}
	var n float64
	for _, s := range samples {
		n += s.Value
	}
	return n, nil
}

// p1CheckContainerdDropIn checks that `bootyctl up` or `join` left Booty's
// containerd drop-in on node (B24).
func p1CheckContainerdDropIn(c *labtest.C, node labenv.Remote) {
	want := k0s.ContainerdRegistryFile()
	got, err := node.Run(c.Ctx(), labenv.ShellQuote("cat", want.Path))
	if err != nil {
		c.Errorf("B24: %v", err)
		return
	}
	if got != want.Contents {
		c.Errorf("B24: %s on %s is %q, want %q", want.Path, node.Machine.Name, got, want.Contents)
	}
}

// p1PullOnNode1 runs a pod on node1 that pulls platform.LocalPathHelperImage
// from docker.io even when node1 has it, and waits until the pod is done.
// The returned func deletes the pod.
func p1PullOnNode1(c *labtest.C, l *labtest.Lab, prefix string) func() {
	pod := prefix + "-" + strconv.FormatInt(time.Now().Unix(), 10)
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := l.Node1.Kubectl(ctx, "-n", "default", "delete", "pod", pod, "--ignore-not-found", "--wait=false"); err != nil {
			c.Errorf("clean up pod %s: %v", pod, err)
		}
	}
	if _, err := l.Node1.Run(c.Ctx(), bootstrap.ApplyScript(bootstrap.PullPod(pod, labenv.Node1.Name, platform.LocalPathHelperImage))); err != nil {
		cleanup()
		c.Fatalf("create pod %s: %v", pod, err)
	}
	var failed bool
	err := labenv.Eventually(c.Ctx(), 5*time.Minute, p1Poll, func(ctx context.Context) error {
		out, err := l.Node1.Kubectl(ctx, "-n", "default", "get", "pod", pod, "-o", "jsonpath={.status.phase} {.status.containerStatuses[0].state}")
		if err != nil {
			return err
		}
		phase, state, _ := strings.Cut(strings.TrimSpace(out), " ")
		switch phase {
		case "Succeeded":
			return nil
		case "Failed":
			failed = true
			return nil
		}
		return fmt.Errorf("pod %s is %q (%s)", pod, phase, state)
	})
	if failed || err != nil {
		yctx, cancel := context.WithTimeout(context.WithoutCancel(c.Ctx()), 30*time.Second)
		out, yerr := l.Node1.Kubectl(yctx, "-n", "default", "get", "pod", pod, "-o", "yaml")
		cancel()
		if yerr != nil {
			c.Errorf("save pod %s: %v", pod, yerr)
		} else {
			c.Artifact(pod+".yaml", []byte(out))
		}
		cleanup()
		if failed {
			c.Fatalf("pod %s failed pulling %s on node1; see %s.yaml", pod, platform.LocalPathHelperImage, pod)
		}
		c.Fatalf("pull %s on node1: %v; see %s.yaml", platform.LocalPathHelperImage, err, pod)
	}
	return cleanup
}

// p1UIDs snapshots the UIDs of the objects Argo CD adoption must not replace.
func p1UIDs(c *labtest.C) map[string]string {
	out, err := c.Lab().Node1.Kubectl(c.Ctx(), "get", "namespaces,deployments,statefulsets,daemonsets,services,persistentvolumeclaims", "-A", "-o", "json")
	if err != nil {
		c.Fatalf("%v", err)
	}
	uids, err := bootstrap.ObjectUIDs([]byte(out))
	if err != nil {
		c.Fatalf("%v", err)
	}
	return uids
}

// p1NodeTime returns node1's clock, which stamps the cluster's events.
func p1NodeTime(c *labtest.C) time.Time {
	out, err := c.Lab().Node1.Run(c.Ctx(), "date -u +%Y-%m-%dT%H:%M:%SZ")
	if err != nil {
		c.Fatalf("%v", err)
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(out))
	if err != nil {
		c.Fatalf("node1 date: %v", err)
	}
	return t
}

// p1HealthReport runs node2's node-health oneshot, which returns once Booty
// stored the report, and requires that report to pass
// bootstrap.FailedUnitsProblem for unit.
func p1HealthReport(c *labtest.C, unit string, listed bool) {
	l := c.Lab()
	if _, err := l.Node2.Run(c.Ctx(), bootstrap.HealthReportScript()); err != nil {
		c.Fatalf("node2 %s: %v", platform.NodeHealthUnit, err)
	}
	var h hardware.Host
	api := bootstrap.API{Base: labenv.Node1Booty, Client: l.HTTP()}
	if err := api.Do(c.Ctx(), http.MethodGet, "/hosts?mac="+url.QueryEscape(labenv.Node2.MAC), nil, http.StatusOK, &h); err != nil {
		c.Fatalf("node2 in hosts: %v", err)
	}
	stage := "reset"
	if listed {
		stage = "failed"
	}
	if err := bootstrap.FailedUnitsProblem(h.Health, unit, listed); err != nil {
		if data, merr := json.MarshalIndent(h.Health, "", "  "); merr == nil {
			c.Artifact("health-"+stage+".json", data)
		}
		if out, ferr := l.Node2.Run(c.Ctx(), "systemctl --failed --no-legend --plain"); ferr == nil {
			c.Artifact("failed-units-"+stage+".txt", []byte(out))
		}
		c.Fatalf("node2's health report with %s %s: %v", unit, stage, err)
	}
	c.Logf("node2's health report with %s %s: failedUnits %q, received %s", unit, stage, h.Health.FailedUnits, h.Health.ReceivedAt)
}

// p1Get requires a 2xx answer for GET target.
func p1Get(ctx context.Context, client *http.Client, target string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s: %s", target, resp.Status)
	}
	return nil
}

// p1Resolve asks the DNS server at server:53 for name's addresses, the
// equivalent of `dig @server name`.
func p1Resolve(ctx context.Context, server, name string) ([]string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
		},
	}
	return r.LookupHost(ctx, name)
}

// p1WaitVelero waits until the Velero Backup or Restore name is final and
// requires Completed.
func p1WaitVelero(c *labtest.C, resource, kind, name string) {
	var final error
	err := labenv.Eventually(c.Ctx(), 10*time.Minute, p1Poll, func(ctx context.Context) error {
		phase, err := c.Lab().Node1.Kubectl(ctx, "-n", "velero", "get", resource, name, "-o", "jsonpath={.status.phase}")
		if err != nil {
			return err
		}
		done, ferr := bootstrap.VeleroDone(kind, name, strings.TrimSpace(phase))
		if ferr != nil {
			final = ferr
			return nil
		}
		if !done {
			return fmt.Errorf("%s %s is %q", kind, name, phase)
		}
		return nil
	})
	if final != nil || err != nil {
		if out, kerr := c.Lab().Node1.Kubectl(c.Ctx(), "-n", "velero", "get", resource, name, "-o", "yaml"); kerr == nil {
			c.Artifact(strings.ToLower(kind)+".yaml", []byte(out))
		}
		c.Fatalf("%v", errors.Join(final, err))
	}
}
