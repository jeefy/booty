package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
)

// imageCheckResp is GET/POST /api/fleet/imagechecks.
type imageCheckResp struct {
	Enabled bool               `json:"enabled"`
	Report  *imagecheck.Report `json:"report"`
}

func printImageReport(out io.Writer, r *imagecheck.Report) {
	if r == nil {
		return
	}
	_, _ = fmt.Fprintf(out, "image check %s: %s\n", r.Image, r.State)
	if r.Error != "" {
		_, _ = fmt.Fprintf(out, "  error: %s\n", r.Error)
	}
	if r.State == imagecheck.StateDone {
		v := r.Vulnerabilities
		_, _ = fmt.Fprintf(out, "  vulnerabilities: %d (critical %d, high %d, medium %d, low %d)\n", v.Total, v.Counts["CRITICAL"], v.Counts["HIGH"], v.Counts["MEDIUM"], v.Counts["LOW"])
		sig := "not checked"
		if r.Signature.Checked {
			sig = "NOT verified"
			if r.Signature.Verified {
				sig = "verified by " + r.Signature.Signer
			}
		}
		_, _ = fmt.Fprintf(out, "  signature: %s\n", sig)
		for _, s := range r.Decision.Reasons {
			_, _ = fmt.Fprintf(out, "  BLOCKED: %s\n", s)
		}
		for _, s := range r.Decision.Warnings {
			_, _ = fmt.Fprintf(out, "  warning: %s\n", s)
		}
	}
}

func newFleetImageCheckCmd(opts *cliOptions) *cobra.Command {
	var force, wait, asJSON bool
	cmd := &cobra.Command{
		Use:   "image-check <image>",
		Short: "Scan an OS image (Trivy + Cosign) against the rollout policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			var res imageCheckResp
			raw, err := c.doJSON(cmd.Context(), http.MethodPost, "/api/fleet/imagechecks", map[string]any{"image": args[0], "force": force}, &res)
			if err != nil {
				return err
			}
			for wait && res.Report != nil && res.Report.State == imagecheck.StateRunning {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(5 * time.Second):
				}
				if raw, err = c.doJSON(cmd.Context(), http.MethodGet, "/api/fleet/imagechecks?image="+url.QueryEscape(args[0]), nil, &res); err != nil {
					return err
				}
			}
			if asJSON {
				return printRaw(cmd, raw)
			}
			if !res.Enabled {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "image checks are off (bootyctl platform fleet --image-checks)")
				return err
			}
			printImageReport(cmd.OutOrStdout(), res.Report)
			if res.Report != nil && res.Report.Decision.Blocked {
				return errors.New("image blocked by policy")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Rescan even if a recent result exists")
	cmd.Flags().BoolVarP(&wait, "wait", "w", false, "Wait for the check to finish")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")
	return cmd
}

// newFleetTelemetryCmd prints the workstation otelcol config, or adds
// Booty's telemetry provider (GET /api/fleet/telemetryconfig, which carries
// Flight Control's CA) to a fleet.
func newFleetTelemetryCmd(opts *cliOptions) *cobra.Command {
	var domain string
	var off bool
	cmd := &cobra.Command{
		Use:   "telemetry [fleet]",
		Short: "Print the workstation otelcol config, or add Booty's telemetry provider to a fleet template (--off removes it)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && off {
				return errors.New("--off needs a fleet: bootyctl fleet telemetry <fleet> --off")
			}
			c := opts.client()
			if len(args) == 1 {
				if cmd.Flags().Changed("domain") {
					return errors.New("--domain applies only to the printed config; for a fleet, Booty's provider uses the platform's fleet domain")
				}
				var provider map[string]any
				if !off {
					var tc struct {
						Provider map[string]any `json:"provider"`
					}
					if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/api/fleet/telemetryconfig", nil, &tc); err != nil {
						return err
					}
					if tc.Provider == nil {
						return errors.New("booty returned no telemetry provider")
					}
					provider = tc.Provider
				}
				var d struct {
					Fleet fleet.Fleet `json:"fleet"`
				}
				path := "/api/fleet/fleets/" + url.PathEscape(args[0])
				if _, err := c.doJSON(cmd.Context(), http.MethodGet, path, nil, &d); err != nil {
					return err
				}
				d.Fleet.Spec.Template.SetTelemetry(provider)
				raw, err := c.doJSON(cmd.Context(), http.MethodPut, path, map[string]any{"fleet": d.Fleet}, nil)
				if err != nil {
					return err
				}
				return printFleetWrite(cmd.OutOrStdout(), args[0], "updated", raw)
			}
			if domain == "" {
				var st struct {
					Domain string `json:"domain"`
				}
				if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/api/fleet/status", nil, &st); err == nil {
					domain = st.Domain
				}
				if domain == "" {
					return errors.New("cannot determine the fleet domain; pass --domain")
				}
			}
			_, err := fmt.Fprint(cmd.OutOrStdout(), fleet.OTelConfig(fleet.TelemetryEndpoint(domain)))
			return err
		},
	}
	cmd.Flags().StringVar(&domain, "domain", "", "Fleet domain of the printed config (default: from the platform config; not with a fleet)")
	cmd.Flags().BoolVar(&off, "off", false, "Remove the telemetry provider from the fleet")
	return cmd
}

func newFleetHealthCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "health <device>",
		Short: "Show a workstation's telemetry (CPU, memory, disk, battery, temperature, last report)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var h map[string]any
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/devices/"+url.PathEscape(args[0])+"/health", nil, &h); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(h, "", "  ")
			_, err := fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(b)))
			return err
		},
	}
}
