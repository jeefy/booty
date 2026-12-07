package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	version   = "dev"
	timestamp = ""
)

type cliOptions struct {
	serverURL string
	timeout   time.Duration
}

// defaultRequestTimeout bounds one API call. Config changes wait for the
// GitOps commit and Alertmanager sync (with retries), so 30s was too short.
const defaultRequestTimeout = 2 * time.Minute

// client returns an API client honouring --server and --timeout.
func (o *cliOptions) client() *apiClient {
	c := newAPIClient(o.serverURL)
	c.http.Timeout = o.timeout
	return c
}

func newRootCmd() *cobra.Command {
	opts := &cliOptions{}
	defaultServer := strings.TrimSpace(os.Getenv("BOOTY_SERVER"))
	if defaultServer == "" {
		defaultServer = "http://127.0.0.1:8080"
	}

	root := &cobra.Command{
		Use:           "bootyctl",
		Short:         "Manage a Booty homelab platform (solo or fleet)",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&opts.serverURL, "server", defaultServer, "Booty HTTP API URL (env: BOOTY_SERVER)")
	defaultTimeout := defaultRequestTimeout
	if v := strings.TrimSpace(os.Getenv("BOOTY_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			defaultTimeout = d
		}
	}
	root.PersistentFlags().DurationVar(&opts.timeout, "timeout", defaultTimeout, "Per-request timeout for Booty API calls; 0 disables it (env: BOOTY_TIMEOUT)")

	root.AddCommand(
		newVersionCmd(),
		newStatusCmd(opts),
		newKubeconfigCmd(opts),
		newUpCmd(),
		newJoinCmd(),
		newFleetCmd(opts),
		newAppCmd(opts),
		newAlertCmd(opts),
		newPlatformCmd(opts),
		newZFSCmd(opts),
		newLoginCmd(opts),
		newLogoutCmd(opts),
		newWhoamiCmd(opts),
	)
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print bootyctl version",
		Run: func(cmd *cobra.Command, args []string) {
			if timestamp != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bootyctl %s (%s)\n", version, timestamp)
				return
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bootyctl %s\n", version)
		},
	}
}

func newStatusCmd(opts *cliOptions) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show Booty platform and cluster status",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			st, raw, err := c.platformStatus(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(raw))
				return nil
			}
			cl, _ := c.clusterStatus(cmd.Context())
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Mode:        %s\n", st.State.Mode)
			_, _ = fmt.Fprintf(out, "Cluster:     %s\n", st.State.ClusterName)
			_, _ = fmt.Fprintf(out, "Endpoint:    %s\n", nonEmpty(st.State.ControlPlaneEndpoint, "<unset>"))
			_, _ = fmt.Fprintf(out, "Exposure:    %s", st.State.Networking.Exposure)
			if st.State.Networking.Domain != "" {
				_, _ = fmt.Fprintf(out, " (domain=%s)", st.State.Networking.Domain)
			}
			if st.State.Networking.MetalLBPool != "" {
				_, _ = fmt.Fprintf(out, " (metallb=%s)", st.State.Networking.MetalLBPool)
			}
			_, _ = fmt.Fprintln(out)
			_, _ = fmt.Fprintf(out, "Monitoring:  %s\n", st.State.Monitoring)
			_, _ = fmt.Fprintf(out, "Gitea DB:    %s\n", st.State.GiteaDB)
			_, _ = fmt.Fprintf(out, "Addons:      backups=%s, kured=%s, descheduler=%s, spegel=%s, coredns=%s, adguard=%s\n",
				onOff(st.State.Addons.Backups.Enabled),
				onOff(st.State.Addons.Kured.Enabled),
				onOff(st.State.Addons.Descheduler.Enabled),
				onOff(st.State.Addons.Spegel.Enabled),
				onOff(st.State.Addons.DNS.CoreDNSEnabled),
				onOff(st.State.Addons.DNS.AdGuardEnabled),
			)
			_, _ = fmt.Fprintf(out, "Bootstrap:   %s\n", st.State.Bootstrap.Phase)
			if st.State.PromotedAt != "" {
				_, _ = fmt.Fprintf(out, "Promoted At: %s\n", st.State.PromotedAt)
			}
			if cl != nil {
				_, _ = fmt.Fprintf(out, "Kubernetes:  %s (%s, cni=%s, connected=%v, nodes=%d)\n", cl.Distribution, cl.ControlPlane, cl.CNI, cl.Connected, cl.Nodes)
			}
			if st.CanPromote {
				_, _ = fmt.Fprintf(out, "Next step:   run `bootyctl fleet promote` to scale from solo to multi-node fleet (irreversible)\n")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON status")
	return cmd
}

func newKubeconfigCmd(opts *cliOptions) *cobra.Command {
	var outFile string
	cmd := &cobra.Command{
		Use:   "kubeconfig",
		Short: "Fetch an admin kubeconfig from Booty",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			data, err := c.kubeconfig(cmd.Context())
			if err != nil {
				return err
			}
			if outFile == "" || outFile == "-" {
				_, err = cmd.OutOrStdout().Write(data)
				return err
			}
			if err := os.WriteFile(outFile, data, 0o600); err != nil {
				return fmt.Errorf("writing %s: %w", outFile, err)
			}
			// WriteFile's mode applies only on create; tighten an existing file.
			if err := os.Chmod(outFile, 0o600); err != nil {
				return fmt.Errorf("chmod %s: %w", outFile, err)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Wrote admin kubeconfig to %s (mode 0600)\n", outFile)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outFile, "output", "o", "", "Write kubeconfig to file instead of stdout (mode 0600)")
	return cmd
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func main() {
	if err := newRootCmd().Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
