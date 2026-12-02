// Command booty-zfs-agent is Booty's per-node ZFS agent. It runs as a
// privileged DaemonSet pod (hostPID, nodes labelled booty.dev/zfs=true) and
// executes zpool, zfs and smartctl in the host mount namespace through
// `nsenter -t 1 -m --`.
//
// Phase Z1 is a skeleton: flags, logging and health endpoints. Discovery
// and reconcile loops arrive in Z2.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

var (
	version   = "dev"
	timestamp = ""
)

type options struct {
	listen       string
	nodeName     string
	nsenter      bool
	probeTimeout time.Duration
	debug        bool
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
			return run(ctx, o, zexec.HostRunner{Nsenter: o.nsenter})
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.listen, "listen", ":9850", "address for /healthz and /readyz")
	f.StringVar(&o.nodeName, "node-name", os.Getenv("NODE_NAME"), "Kubernetes node this agent manages (default $NODE_NAME)")
	f.BoolVar(&o.nsenter, "nsenter", true, "run host tools via `nsenter -t 1 -m --` (needs hostPID and privileged)")
	f.DurationVar(&o.probeTimeout, "probe-timeout", 5*time.Second, "timeout for the /readyz host tool probe")
	f.BoolVar(&o.debug, "debug", false, "debug logging")
	return cmd
}

func run(ctx context.Context, o options, r zexec.Runner) error {
	level := slog.LevelInfo
	if o.debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	log.Info("starting booty-zfs-agent", "version", version, "built", timestamp, "node", o.nodeName, "nsenter", o.nsenter)

	srv := &http.Server{
		Addr:              o.listen,
		Handler:           newMux(r, o.probeTimeout),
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
