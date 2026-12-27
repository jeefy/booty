package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
)

// fleetWrite is the server's write result.
type fleetWrite struct {
	Mode   string `json:"mode"`
	GitOps *struct {
		ResourceSync  string `json:"resourceSync"`
		RepositoryURL string `json:"repositoryURL"`
		Path          string `json:"path"`
		Patch         string `json:"patch"`
		Message       string `json:"message"`
	} `json:"gitops"`
	ImageCheck *imagecheck.Report `json:"imageCheck"`
}

func printFleetWrite(out io.Writer, name, verb string, raw []byte) error {
	var w fleetWrite
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	printImageReport(out, w.ImageCheck)
	if w.Mode != "patch" || w.GitOps == nil {
		_, err := fmt.Fprintf(out, "%s %s\n", verb, name)
		return err
	}
	g := w.GitOps
	_, _ = fmt.Fprintf(out, "%s\n", g.Message)
	if g.RepositoryURL != "" {
		_, _ = fmt.Fprintf(out, "repository: %s (path %s)\n", g.RepositoryURL, g.Path)
	}
	if g.Patch != "" {
		_, _ = fmt.Fprintf(out, "merge patch:\n%s", indent(g.Patch))
	}
	return nil
}

func newFleetFleetsCmd(opts *cliOptions) *cobra.Command {
	var asJSON bool
	list := func(cmd *cobra.Command, _ []string) error {
		var res struct {
			Items []struct {
				fleet.Fleet
				ManagedBy string `json:"managedBy"`
				OSImage   string `json:"osImage"`
			} `json:"items"`
		}
		raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/fleets", nil, &res)
		if err != nil {
			return err
		}
		if asJSON {
			return printRaw(cmd, raw)
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "NAME\tSELECTOR\tIMAGE\tVERSION\tGITOPS")
		for _, f := range res.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", f.Metadata.Name, f.Spec.Selector.String(), dash(f.OSImage),
				dash(f.Metadata.Annotations[fleet.AnnotationTemplateVersion]), dash(f.ManagedBy))
		}
		return tw.Flush()
	}
	cmd := &cobra.Command{Use: "fleets", Short: "Manage Flight Control fleets and rollouts", Args: cobra.NoArgs, RunE: list}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")
	ls := &cobra.Command{Use: "list", Short: "List fleets", Args: cobra.NoArgs, RunE: list}
	ls.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")

	get := &cobra.Command{
		Use: "get <name>", Short: "Show a fleet as YAML", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var d struct {
				Fleet json.RawMessage `json:"fleet"`
			}
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/fleets/"+url.PathEscape(args[0]), nil, &d); err != nil {
				return err
			}
			return printYAML(cmd, d.Fleet)
		},
	}

	var file, override string
	apply := &cobra.Command{
		Use: "apply -f <fleet.yaml>", Short: "Create or replace a fleet (prints a Git patch for GitOps-managed fleets)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := readObject(cmd, file)
			if err != nil {
				return err
			}
			md, _ := o["metadata"].(map[string]any)
			name, _ := md["name"].(string)
			if name == "" {
				return errors.New("metadata.name is required")
			}
			c := opts.client()
			path := "/api/fleet/fleets/" + url.PathEscape(name)
			method, verb := http.MethodPut, "replaced"
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, path, nil, nil); err != nil {
				method, verb, path = http.MethodPost, "created", "/api/fleet/fleets"
			}
			body := map[string]any{"fleet": o}
			if override != "" {
				body["imageCheckOverride"] = override
			}
			raw, err := c.doJSON(cmd.Context(), method, path, body, nil)
			if err != nil {
				return err
			}
			return printFleetWrite(cmd.OutOrStdout(), name, verb, raw)
		},
	}
	apply.Flags().StringVarP(&file, "file", "f", "", "Fleet manifest (YAML or JSON; - for stdin)")
	apply.Flags().StringVar(&override, "override-image-check", "", "Roll out an image the image check blocked: type the image reference (audited)")

	var confirm string
	del := &cobra.Command{
		Use: "delete <name> --confirm <name>", Short: "Delete a fleet (devices stay)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodDelete, "/api/fleet/fleets/"+url.PathEscape(args[0])+"?confirm="+url.QueryEscape(confirm), nil, nil)
			if err != nil {
				return err
			}
			return printFleetWrite(cmd.OutOrStdout(), args[0], "deleted", raw)
		},
	}
	del.Flags().StringVar(&confirm, "confirm", "", "Repeat the fleet name")

	versions := &cobra.Command{
		Use: "versions <name>", Short: "List a fleet's template versions (newest first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var res struct {
				Items []fleet.TemplateVersion `json:"items"`
			}
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/fleets/"+url.PathEscape(args[0])+"/templateversions", nil, &res); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tAGE\tIMAGE")
			for _, tv := range res.Items {
				img := fleet.FleetTemplate{Spec: tv.DeviceSpec()}.OSImage()
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", tv.Metadata.Name, tvAge(tv), dash(img))
			}
			return tw.Flush()
		},
	}

	rollout := &cobra.Command{
		Use: "rollout <name>", Short: "Show rollout progress per batch", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var rs fleet.RolloutStatus
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/fleets/"+url.PathEscape(args[0])+"/rollout", nil, &rs)
			if err != nil {
				return err
			}
			if asJSON {
				return printRaw(cmd, raw)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "state: %s  version: %s  up to date: %d/%d\n", rs.State, dash(rs.TemplateVersion), rs.UpToDate, rs.Devices)
			if rs.Message != "" {
				_, _ = fmt.Fprintf(out, "message: %s\n", rs.Message)
			}
			if rs.LastBatch != nil {
				_, _ = fmt.Fprintf(out, "last batch: %s %d%% (%d/%d ok, %d failed, %d timed out)\n", rs.LastBatch.BatchName,
					rs.LastBatch.SuccessPercentage, rs.LastBatch.Successful, rs.LastBatch.Total, rs.LastBatch.Failed, rs.LastBatch.TimedOut)
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "BATCH\tSTATE\tSELECTOR\tLIMIT\tTHRESHOLD\tUPDATED/MATCHING")
			for _, b := range rs.Batches {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d/%d\n", b.Name, b.State, dash(b.Selector), dash(b.Limit), b.SuccessThreshold, b.Updated, b.Matching)
			}
			return tw.Flush()
		},
	}
	rollout.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")

	var threshold string
	resume := &cobra.Command{
		Use: "resume <name> --confirm <name>", Short: "Continue a suspended rollout by lowering the fleet success threshold", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"confirm": confirm, "successThreshold": threshold}
			if override != "" {
				body["imageCheckOverride"] = override
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/fleets/"+url.PathEscape(args[0])+"/resume", body, nil)
			if err != nil {
				return err
			}
			return printFleetWrite(cmd.OutOrStdout(), args[0], "resumed", raw)
		},
	}
	resume.Flags().StringVar(&confirm, "confirm", "", "Repeat the fleet name")
	resume.Flags().StringVar(&threshold, "success-threshold", "", "New fleet successThreshold (default: the last batch's success)")
	resume.Flags().StringVar(&override, "override-image-check", "", "Sent as imageCheckOverride, as apply and rollback do; resume keeps the OS image, so the image check does not gate it")

	var to string
	rollback := &cobra.Command{
		Use: "rollback <name> --to <version> --confirm <name>", Short: "Set the fleet template back to an earlier template version", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{"confirm": confirm, "templateVersion": to}
			if override != "" {
				body["imageCheckOverride"] = override
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/fleets/"+url.PathEscape(args[0])+"/rollback", body, nil)
			if err != nil {
				return err
			}
			return printFleetWrite(cmd.OutOrStdout(), args[0], "rolled back", raw)
		},
	}
	rollback.Flags().StringVar(&confirm, "confirm", "", "Repeat the fleet name")
	rollback.Flags().StringVar(&to, "to", "", "Template version to restore (see versions)")
	rollback.Flags().StringVar(&override, "override-image-check", "", "Roll out an image the image check blocked: type the image reference (audited)")
	_ = rollback.MarkFlagRequired("to")

	cmd.AddCommand(ls, get, apply, del, versions, rollout, resume, rollback)
	return cmd
}

func tvAge(tv fleet.TemplateVersion) string {
	if tv.Metadata.CreationTimestamp == nil {
		return "-"
	}
	return age(tv.Metadata.CreationTimestamp.Format(time.RFC3339))
}
