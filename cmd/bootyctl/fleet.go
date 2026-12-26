package main

import (
	"bufio"
	"errors"
	"fmt"
	"strings"

	"github.com/jeefy/booty/pkg/platform"
	"github.com/spf13/cobra"
)

func newFleetCmd(opts *cliOptions) *cobra.Command {
	fleet := &cobra.Command{
		Use:   "fleet",
		Short: "Promote solo -> fleet, enroll cluster nodes, and manage Flight Control devices",
	}
	fleet.AddCommand(
		newFleetPromoteCmd(opts),
		newFleetTokenCmd(opts),
		newFleetTaintCPCmd(opts),
	)
	addFlightctlCmds(fleet, opts)
	return fleet
}

func newFleetPromoteCmd(opts *cliOptions) *cobra.Command {
	var (
		yes         bool
		endpoint    string
		metallbPool string
		domain      string
		monitoring  string
		enablePXE   bool
		pxeChanged  bool
	)
	cmd := &cobra.Command{
		Use:   "promote",
		Short: "Promote this node from solo mode to fleet mode (one-way, irreversible)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if monitoring != "" {
				if err := platform.ValidateMonitoring(monitoring); err != nil {
					return err
				}
			}
			c := opts.client()
			st, _, err := c.platformStatus(cmd.Context())
			if err != nil {
				return err
			}
			if st.State.Mode == platform.ModeFleet {
				return platform.ErrAlreadyFleet
			}
			if st.State.Mode != platform.ModeSolo {
				return platform.ErrPlatformDisabled
			}

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintln(out, "WARNING: Promoting from solo mode to fleet mode is ONE-WAY and IRREVERSIBLE.")
			_, _ = fmt.Fprintln(out, "         Downgrading from fleet mode back to solo mode is NOT supported.")
			_, _ = fmt.Fprintln(out)
			for _, w := range st.PromoteWarnings {
				_, _ = fmt.Fprintf(out, "  - %s\n", w)
			}
			_, _ = fmt.Fprintln(out)

			if !yes {
				_, _ = fmt.Fprint(out, "Type 'yes' to promote this cluster to fleet mode: ")
				reader := bufio.NewReader(cmd.InOrStdin())
				line, _ := reader.ReadString('\n')
				if strings.ToLower(strings.TrimSpace(line)) != "yes" {
					return errors.New("promotion cancelled")
				}
			}

			req := platform.PromoteRequest{
				Confirm:     true,
				Endpoint:    endpoint,
				MetalLBPool: metallbPool,
				Domain:      domain,
				Monitoring:  platform.MonitoringProfile(monitoring),
			}
			pxeChanged = cmd.Flags().Changed("enable-pxe")
			if pxeChanged {
				req.PXEEnabled = &enablePXE
			}
			res, err := c.promote(cmd.Context(), req)
			if err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "Promoted cluster %q to fleet mode (endpoint=%s).\n", res.State.ClusterName, res.State.ControlPlaneEndpoint)
			if res.EnrollmentToken != "" {
				base := nonEmpty(st.BootyURL, opts.serverURL)
				_, _ = fmt.Fprintf(out, "\nInitial enrollment token (expires %s):\n  %s\n\n", res.TokenExpiresAt, res.EnrollmentToken)
				_, _ = fmt.Fprintf(out, "Join a Linux worker node with:\n  sudo bootyctl join %s --token %s\n", base, res.EnrollmentToken)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the irreversible solo -> fleet promotion without an interactive prompt")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "Reachable control-plane IP or hostname (defaults to current solo endpoint)")
	cmd.Flags().StringVar(&metallbPool, "metallb-pool", "", "Optional MetalLB L2 IP range (e.g. 192.168.50.200-192.168.50.220)")
	cmd.Flags().StringVar(&domain, "domain", "", "Optional custom domain (switches exposure from simple to custom)")
	cmd.Flags().StringVar(&monitoring, "monitoring", "", "Optional monitoring profile upgrade ('lite' or 'prometheus')")
	cmd.Flags().BoolVar(&enablePXE, "enable-pxe", false, "Enable PXE/netboot provisioning alongside OS-agnostic Linux join")
	return cmd
}

func newFleetTokenCmd(opts *cliOptions) *cobra.Command {
	var (
		ttl    string
		note   string
		revoke bool
	)
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Mint or revoke fleet enrollment tokens (fleet mode only)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			out := cmd.OutOrStdout()
			if revoke {
				if err := c.revokeFleetTokens(cmd.Context()); err != nil {
					return err
				}
				_, _ = fmt.Fprintln(out, "Revoked all active fleet enrollment tokens.")
				return nil
			}
			res, err := c.mintFleetToken(cmd.Context(), ttl, note)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Token:        %s\n", res.Token)
			_, _ = fmt.Fprintf(out, "Expires At:   %s\n", res.ExpiresAt)
			_, _ = fmt.Fprintf(out, "Join Command: %s\n", res.JoinCommand)
			return nil
		},
	}
	cmd.Flags().StringVar(&ttl, "ttl", "24h", "Token lifetime (Go duration, e.g. 12h, 24h)")
	cmd.Flags().StringVar(&note, "note", "", "Optional description recorded for this token")
	cmd.Flags().BoolVar(&revoke, "revoke", false, "Revoke all active enrollment tokens instead of minting a new one")
	return cmd
}

func newFleetTaintCPCmd(opts *cliOptions) *cobra.Command {
	var (
		node   string
		remove bool
	)
	cmd := &cobra.Command{
		Use:   "taint-cp",
		Short: "Add or remove the control-plane NoSchedule taint on a node (fleet mode)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(node) == "" {
				return errors.New("--node is required")
			}
			c := opts.client()
			if err := c.taintControlPlane(cmd.Context(), node, !remove); err != nil {
				return err
			}
			if remove {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed control-plane NoSchedule taint from %s.\n", node)
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Applied control-plane NoSchedule taint to %s.\n", node)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Kubernetes node name of the control-plane host")
	cmd.Flags().BoolVar(&remove, "remove", false, "Remove the taint instead of applying it")
	return cmd
}
