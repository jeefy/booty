// Command booty-zfs-agent is Booty's per-node ZFS agent. It runs as a
// privileged DaemonSet pod (hostPID, nodes labelled booty.dev/zfs=true) and
// executes the host's zpool and zfs in the host mount namespace: chrooted
// into --host-root (/proc/1/root) to find the host's binaries, and through
// the host's `nsenter -t 1 -m --`. smartctl runs from the agent's own image
// when the image ships it (the -zfs-agent variant does), and on the host
// otherwise.
//
// Disks, pools and datasets found on the host are adopted into
// ZFSBlockDevice/ZFSPool/ZFSDataset objects (adopted objects are only
// observed) and their status is kept current; /metrics exports pool, vdev,
// disk and ARC stats; zed events (`zpool events -f`) become Kubernetes
// Events. ZFSJobs for the node are validated, rendered, checked against
// guardrails and run; pools and datasets users declare are created or
// grown. Nothing is destroyed implicitly.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	osexec "os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"regexp"

	"github.com/spf13/cobra"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

var (
	version   = "dev"
	timestamp = ""
)

type options struct {
	listen          string
	nodeName        string
	nsenter         bool
	probeTimeout    time.Duration
	debug           bool
	hostRoot        string
	interval        time.Duration
	smartEvery      time.Duration
	exclude         string
	maxDatasets     int
	kubeconfig      string
	noKube          bool
	maxFile         int64
	sshDir          string
	browseTokenFile string
}

func main() {
	if err := newRootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	o := options{}
	cmd := &cobra.Command{
		Use:          "booty-zfs-agent",
		Short:        "Booty per-node ZFS agent",
		Version:      version,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.nodeName == "" {
				return errors.New("--node-name (or NODE_NAME) is required")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			r, smartctl := agentRunner(o, osexec.LookPath)
			return run(ctx, o, r, smartctl)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", ":9850", "address for /healthz and /readyz")
	f.StringVar(&o.nodeName, "node-name", os.Getenv("NODE_NAME"), "Kubernetes node this agent manages (default $NODE_NAME)")
	f.BoolVar(&o.nsenter, "nsenter", true, "run host tools in the host mount namespace via 'nsenter -t 1 -m --' (needs hostPID and privileged; with --host-root it is the host's nsenter)")
	f.DurationVar(&o.probeTimeout, "probe-timeout", 5*time.Second, "timeout for the /readyz host tool probe")
	f.BoolVar(&o.debug, "debug", false, "debug logging")
	f.StringVar(&o.hostRoot, "host-root", "/", "host root as seen by the agent (/proc/1/root in the pod); when not / host tools are started chrooted there, through the host's /usr/bin/env")
	f.DurationVar(&o.interval, "interval", time.Minute, "reconcile interval")
	f.DurationVar(&o.smartEvery, "smart-interval", 30*time.Minute, "how often SMART data is refreshed per disk; a managed pool that stays not imported is looked for with zpool import at most once per this interval")
	f.StringVar(&o.exclude, "dataset-exclude", "", "regexp of dataset names not to adopt")
	f.IntVar(&o.maxDatasets, "max-datasets", 500, "cap on datasets adopted per node (0: none)")
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig (default: in-cluster)")
	f.BoolVar(&o.noKube, "no-kube", false, "observe and serve /metrics only, no Kubernetes writes")
	f.Int64Var(&o.maxFile, "max-download-bytes", agent.DefaultMaxFileBytes, "size cap for snapshot file downloads")
	f.StringVar(&o.sshDir, "ssh-dir", agent.DefaultSSHDir, "host directory (tmpfs) where replication ssh keys are staged per transfer")
	f.StringVar(&o.browseTokenFile, "browse-token-file", agent.DefaultBrowseTokenFile, "file holding the token Booty must send to browse snapshots (browsing is disabled while it is missing)")
	return cmd
}

// hostRunner builds the runner for the host tools. --host-root and
// --nsenter combine: the chroot finds the host's binaries, nsenter puts
// them in the host mount namespace so zfs sees and makes host mounts.
func hostRunner(o options) zexec.HostRunner {
	r := zexec.HostRunner{Nsenter: o.nsenter}
	if o.hostRoot != "/" && o.hostRoot != "" {
		r.Chroot = o.hostRoot
	}
	return r
}

// agentRunner runs host tools through hostRunner, and smartctl from the
// agent's own image when the image ships one: the -zfs-agent variant
// carries smartmontools, so SMART works on hosts without smartctl (Bluefin
// Server). The Booty image has none, and an agent run from it keeps using
// the host's smartctl. The string says which smartctl runs, for the
// startup log.
func agentRunner(o options, lookPath func(string) (string, error)) (zexec.Runner, string) {
	host := hostRunner(o)
	bin, err := lookPath("smartctl")
	if err != nil || !filepath.IsAbs(bin) {
		return host, "host"
	}
	return zexec.SplitRunner{Host: host, Local: zexec.HostRunner{}, Paths: map[string]string{"smartctl": bin}}, bin
}

func run(ctx context.Context, o options, r zexec.Runner, smartctl string) error {
	level := slog.LevelInfo
	if o.debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	log.Info("starting booty-zfs-agent", "version", version, "built", timestamp, "node", o.nodeName, "nsenter", o.nsenter, "hostRoot", o.hostRoot, "smartctl", smartctl)

	a := &agent.Agent{Node: o.nodeName, Runner: r, Host: agent.Host{Root: o.hostRoot}, Log: log, SMARTInterval: o.smartEvery, MaxDatasets: o.maxDatasets, SSHDir: o.sshDir}
	if o.exclude != "" {
		re, err := regexp.Compile(o.exclude)
		if err != nil {
			return fmt.Errorf("--dataset-exclude: %w", err)
		}
		a.DatasetExclude = re
	}
	if !o.noKube {
		var c *k8s.Client
		var err error
		if o.kubeconfig != "" {
			c, err = k8s.FromKubeconfig(o.kubeconfig)
		} else {
			c = k8s.InCluster()
		}
		if err != nil {
			return fmt.Errorf("kubernetes client: %w", err)
		}
		a.Kube = agent.KubeClient{C: c}
		a.Cluster = agent.KubeClient{C: c}
		if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
			a.Namespace = ns
		}
		a.Events = &agent.EventSink{Kube: a.Kube, Node: o.nodeName, Log: log}
	}
	mux := newMux(r, o.probeTimeout)
	mux.Handle("GET /metrics", a.MetricsHandler(filepath.Join(o.hostRoot, zexec.ARCStatsPath)))
	browse := agent.RequireBrowseToken(o.browseTokenFile, a.BrowseHandler(o.maxFile))
	mux.Handle("/api/v1/snapshots", browse)
	mux.Handle("/api/v1/snapshots/", browse)
	go loop(ctx, a, o.interval, log)
	if a.Events != nil {
		if s, ok := r.(zexec.Streamer); ok {
			go followEvents(ctx, a, s, log)
		}
	}

	srv := &http.Server{
		Addr:              o.listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()

	select {
	case err := <-errc:
		return fmt.Errorf("listen %s: %w", o.listen, err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func loop(ctx context.Context, a *agent.Agent, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := a.Reconcile(ctx); err != nil {
			log.Warn("reconcile", "error", err)
		}
		if err := a.ReconcileDesired(ctx); err != nil {
			log.Warn("desired state", "error", err)
		}
		if err := a.ReconcileJobs(ctx); err != nil {
			log.Warn("jobs", "error", err)
		}
		if err := a.ReconcilePolicies(ctx); err != nil {
			log.Warn("snapshot policies", "error", err)
		}
		if err := a.ReconcileReplication(ctx); err != nil {
			log.Warn("replication", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// followEvents forwards zed events, restarting the stream with backoff.
func followEvents(ctx context.Context, a *agent.Agent, s zexec.Streamer, log *slog.Logger) {
	since := time.Now()
	for ctx.Err() == nil {
		err := zexec.FollowZpoolEvents(ctx, s, func(ev zexec.ZEvent) error {
			return a.HandleZEvent(ctx, ev, since)
		})
		if ctx.Err() != nil {
			return
		}
		log.Warn("zpool events stream ended; restarting", "error", err)
		since = time.Now()
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}

// newMux serves /healthz (process liveness) and /readyz (the host zfs
// tooling answers `zfs version`).
func newMux(r zexec.Runner, probeTimeout time.Duration) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), probeTimeout)
		defer cancel()
		out, err := r.Run(ctx, "zfs", "version")
		if err != nil {
			http.Error(w, "zfs tooling unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(out)
	})
	return mux
}
