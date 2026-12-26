package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// Flight Control (flightctl) commands under `bootyctl fleet`; they mirror
// /api/fleet/.

func addFlightctlCmds(fleet *cobra.Command, opts *cliOptions) {
	fleet.AddCommand(
		newFleetEnrollmentsCmd(opts),
		newFleetBundleCmd(opts),
		newFleetDevicesCmd(opts),
		newFleetFleetsCmd(opts),
		newFleetEventsCmd(opts),
		newFleetConsoleCmd(opts),
		newFleetImageCheckCmd(opts),
		newFleetTelemetryCmd(opts),
		newFleetHealthCmd(opts),
	)
}

func printRaw(cmd *cobra.Command, raw []byte) error {
	_, err := fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(raw)))
	return err
}

func printYAML(cmd *cobra.Command, raw []byte) error {
	y, err := jsonToYAML(raw)
	if err != nil {
		return err
	}
	_, err = cmd.OutOrStdout().Write(y)
	return err
}

func age(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return "-"
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func labelString(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

// parseLabels reads k=v pairs (repeated or comma-separated).
func parseLabels(in []string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range in {
		for _, kv := range strings.Split(s, ",") {
			if kv = strings.TrimSpace(kv); kv == "" {
				continue
			}
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return nil, fmt.Errorf("label %q is not key=value", kv)
			}
			out[k] = v
		}
	}
	return out, nil
}

type cliER struct {
	Metadata struct {
		Name              string `json:"name"`
		CreationTimestamp string `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Labels map[string]string `json:"labels"`
	} `json:"spec"`
	State string `json:"state"`
}

func newFleetEnrollmentsCmd(opts *cliOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "enrollments",
		Aliases: []string{"enrollment", "er"},
		Short:   "List, approve and deny Flight Control enrollment requests",
	}
	var state string
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List enrollment requests (default: pending)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := "/api/fleet/enrollmentrequests"
			if state != "all" {
				path += "?state=" + url.QueryEscape(state)
			}
			var res struct {
				Items []cliER `json:"items"`
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, path, nil, &res)
			if err != nil {
				return err
			}
			if asJSON {
				return printRaw(cmd, raw)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tSTATE\tAGE\tLABELS")
			for _, e := range res.Items {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Metadata.Name, e.State, age(e.Metadata.CreationTimestamp), labelString(e.Spec.Labels))
			}
			return tw.Flush()
		},
	}
	list.Flags().StringVar(&state, "state", "pending", "pending|approved|denied|all")
	list.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")

	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Show one enrollment request as YAML",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/enrollmentrequests/"+url.PathEscape(args[0]), nil, nil)
			if err != nil {
				return err
			}
			return printYAML(cmd, raw)
		},
	}

	var labels []string
	var targetFleet, variant, gpu, ring, site string
	var replace bool
	approve := &cobra.Command{
		Use:   "approve <name>",
		Short: "Approve an enrollment request, setting labels and the target fleet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := parseLabels(labels)
			if err != nil {
				return err
			}
			for k, v := range map[string]string{"variant": variant, "gpu": gpu, "ring": ring, "site": site} {
				if v != "" {
					l[k] = v
				}
			}
			body := map[string]any{"labels": l, "fleet": targetFleet, "replaceLabels": replace}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/enrollmentrequests/"+url.PathEscape(args[0])+"/approve", body, nil)
			if err != nil {
				return err
			}
			var st struct {
				Labels map[string]string `json:"labels"`
			}
			_ = json.Unmarshal(raw, &st)
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "approved %s (labels %s)\n", args[0], labelString(st.Labels))
			return err
		},
	}
	approve.Flags().StringVar(&targetFleet, "fleet", "", "Target fleet: adds its selector labels and fleet=<name>")
	approve.Flags().StringVar(&variant, "variant", "", "variant label (e.g. bluefin-dx)")
	approve.Flags().StringVar(&gpu, "gpu", "", "gpu label (e.g. nvidia)")
	approve.Flags().StringVar(&ring, "ring", "", "ring label (e.g. canary, stable)")
	approve.Flags().StringVar(&site, "site", "", "site label")
	approve.Flags().StringArrayVarP(&labels, "label", "l", nil, "Extra label key=value (repeatable)")
	approve.Flags().BoolVar(&replace, "replace-labels", false, "Drop the labels the agent asked for")

	deny := &cobra.Command{
		Use:   "deny <name>",
		Short: "Deny an enrollment request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/enrollmentrequests/"+url.PathEscape(args[0])+"/deny", map[string]any{}, nil); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "denied %s\n", args[0])
			return err
		},
	}
	cmd.AddCommand(list, get, approve, deny)
	return cmd
}

func newFleetBundleCmd(opts *cliOptions) *cobra.Command {
	var ttl, format, out string
	var labels []string
	cmd := &cobra.Command{
		Use:   "bundle",
		Short: "Create a Flight Control agent enrollment bundle (short-lived certificate)",
		Long: `Create an enrollment bundle: /etc/flightctl/config.yaml with an embedded
enrollment certificate valid for --ttl.

--format selects the output: config (config.yaml), ignition (an Ignition
3.4 snippet), shell (a self-contained install command), install (a
single-use curl | sudo sh command valid 15 minutes) or qr (a PNG of the
install command, written to --output).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := parseLabels(labels)
			if err != nil {
				return err
			}
			var b struct {
				ConfigYAML     string `json:"configYAML"`
				Ignition       string `json:"ignition"`
				ShellCommand   string `json:"shellCommand"`
				InstallCommand string `json:"installCommand"`
				QRPNG          string `json:"qrPNG"`
				ExpiresAt      string `json:"expiresAt"`
				CSRName        string `json:"csrName"`
			}
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/enrollment-bundles", map[string]any{"ttl": ttl, "labels": l}, &b); err != nil {
				return err
			}
			var data []byte
			switch format {
			case "config":
				data = []byte(b.ConfigYAML)
			case "ignition":
				data = []byte(b.Ignition + "\n")
			case "shell":
				data = []byte(b.ShellCommand + "\n")
			case "install":
				data = []byte(b.InstallCommand + "\n")
			case "qr":
				if out == "" || out == "-" {
					return errors.New("--format qr needs --output <file.png>")
				}
				if data, err = base64.StdEncoding.DecodeString(b.QRPNG); err != nil || len(data) == 0 {
					return errors.New("the server returned no QR code")
				}
			default:
				return fmt.Errorf("unknown --format %q", format)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "enrollment certificate %s expires %s\n", b.CSRName, b.ExpiresAt)
			if out == "" || out == "-" {
				_, err = cmd.OutOrStdout().Write(data)
				return err
			}
			return os.WriteFile(out, data, 0o600)
		},
	}
	cmd.Flags().StringVar(&ttl, "ttl", "7d", "Certificate validity (1h..365d, e.g. 24h, 30d)")
	cmd.Flags().StringVar(&format, "format", "config", "config|ignition|shell|install|qr")
	cmd.Flags().StringVarP(&out, "output", "o", "", "Write to a file (0600) instead of stdout")
	cmd.Flags().StringArrayVarP(&labels, "label", "l", nil, "Default label the agent reports, key=value (repeatable)")
	return cmd
}

type cliDevice struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
		Owner  string            `json:"owner"`
	} `json:"metadata"`
	Status *struct {
		Summary  struct{ Status string } `json:"summary"`
		Updated  struct{ Status string } `json:"updated"`
		LastSeen string                  `json:"lastSeen"`
		OS       struct{ Image string }  `json:"os"`
	} `json:"status"`
}

func newFleetDevicesCmd(opts *cliOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "devices",
		Aliases: []string{"device", "dev"},
		Short:   "List and label Flight Control devices",
	}
	var selector, status, updated, fleetName string
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List devices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			for k, v := range map[string]string{"labelSelector": selector, "status": status, "updated": updated, "fleet": fleetName} {
				if v != "" {
					q.Set(k, v)
				}
			}
			path := "/api/fleet/devices"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			var res struct {
				Items []cliDevice `json:"items"`
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, path, nil, &res)
			if err != nil {
				return err
			}
			if asJSON {
				return printRaw(cmd, raw)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tSTATUS\tUPDATED\tLAST SEEN\tOWNER\tLABELS")
			for _, d := range res.Items {
				st, up, seen := "-", "-", "-"
				if d.Status != nil {
					st, up, seen = dash(d.Status.Summary.Status), dash(d.Status.Updated.Status), age(d.Status.LastSeen)
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", d.Metadata.Name, st, up, seen, dash(d.Metadata.Owner), labelString(d.Metadata.Labels))
			}
			return tw.Flush()
		},
	}
	list.Flags().StringVarP(&selector, "selector", "l", "", "Label selector (ring=canary,site=home)")
	list.Flags().StringVar(&status, "status", "", "Summary status (Online, Degraded, Error, Rebooting, PoweredOff, Unknown)")
	list.Flags().StringVar(&updated, "updated", "", "Update status (UpToDate, OutOfDate, Updating, Unknown)")
	list.Flags().StringVar(&fleetName, "fleet", "", "Devices owned by this fleet")
	list.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")

	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Show one device as YAML",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/devices/"+url.PathEscape(args[0]), nil, nil)
			if err != nil {
				return err
			}
			return printYAML(cmd, raw)
		},
	}

	label := &cobra.Command{
		Use:   "label <name> key=value... [key-]...",
		Short: "Set (key=value) or remove (key-) device labels",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := opts.client()
			var d cliDevice
			path := "/api/fleet/devices/" + url.PathEscape(args[0])
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, path, nil, &d); err != nil {
				return err
			}
			l := map[string]string{}
			for k, v := range d.Metadata.Labels {
				l[k] = v
			}
			for _, a := range args[1:] {
				if k, ok := strings.CutSuffix(a, "-"); ok && !strings.Contains(a, "=") {
					delete(l, k)
					continue
				}
				k, v, ok := strings.Cut(a, "=")
				if !ok || k == "" {
					return fmt.Errorf("%q is neither key=value nor key-", a)
				}
				l[k] = v
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodPut, path+"/labels", map[string]any{"labels": l}, nil); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s labels: %s\n", args[0], labelString(l))
			return err
		},
	}
	cmd.AddCommand(list, get, label, newFleetResumeCmd(opts), newFleetDecommissionCmd(opts), newFleetRenderedCmd(opts))
	return cmd
}

func newFleetResumeCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <name>",
		Short: "Resume a device paused after a spec conflict",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var res struct {
				Resumed int `json:"resumed"`
			}
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/devices/"+url.PathEscape(args[0])+"/resume", map[string]any{}, &res); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: resumed %d device(s)\n", args[0], res.Resumed)
			return err
		},
	}
}

func newFleetDecommissionCmd(opts *cliOptions) *cobra.Command {
	var target, confirm string
	cmd := &cobra.Command{
		Use:   "decommission <name> --confirm <name>",
		Short: "Decommission a device (Unenroll or FactoryReset); irreversible",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if confirm != args[0] {
				return fmt.Errorf("type the device name: --confirm %s", args[0])
			}
			body := map[string]any{"target": target, "confirm": confirm}
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/fleet/devices/"+url.PathEscape(args[0])+"/decommission", body, nil); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: decommission (%s) requested\n", args[0], target)
			return err
		},
	}
	cmd.Flags().StringVar(&target, "target", "Unenroll", "Unenroll or FactoryReset")
	cmd.Flags().StringVar(&confirm, "confirm", "", "The device name, to confirm")
	return cmd
}

func newFleetRenderedCmd(opts *cliOptions) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "rendered <name>",
		Short: "Show a device's rendered spec and its drift from the fleet template",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var v struct {
				Fleet, Base, TemplateVersion, FleetTemplateVersion, RenderedVersion string
				Outdated, ConflictPaused                                            bool
				Diff                                                                []struct {
					Path, Op      string
					Parameterized bool
				}
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/devices/"+url.PathEscape(args[0])+"/rendered", nil, &v)
			if err != nil || asJSON {
				if err != nil {
					return err
				}
				return printRaw(cmd, raw)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "fleet: %s  base: %s  template: %s (fleet at %s)  rendered: %s\n", dash(v.Fleet), v.Base, dash(v.TemplateVersion), dash(v.FleetTemplateVersion), dash(v.RenderedVersion))
			if v.Outdated {
				_, _ = fmt.Fprintln(out, "device renders an outdated template version")
			}
			if v.ConflictPaused {
				_, _ = fmt.Fprintln(out, "device is paused after a conflict (bootyctl fleet devices resume)")
			}
			if len(v.Diff) == 0 {
				_, err = fmt.Fprintln(out, "no drift")
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "PATH\tCHANGE\tPARAMETERIZED")
			for _, d := range v.Diff {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%v\n", d.Path, d.Op, d.Parameterized)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")
	return cmd
}

func newFleetEventsCmd(opts *cliOptions) *cobra.Command {
	var device, fleetName, reason, since string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "events",
		Short: "List Flight Control events (newest first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			for k, v := range map[string]string{"device": device, "fleet": fleetName, "reason": reason, "since": since} {
				if v != "" {
					q.Set(k, v)
				}
			}
			if limit > 0 {
				q.Set("limit", fmt.Sprint(limit))
			}
			var res struct {
				Items []struct {
					Metadata struct {
						CreationTimestamp string `json:"creationTimestamp"`
					} `json:"metadata"`
					InvolvedObject struct{ Kind, Name string } `json:"involvedObject"`
					Reason         string                      `json:"reason"`
					Type           string                      `json:"type"`
					Message        string                      `json:"message"`
				} `json:"items"`
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, "/api/fleet/events?"+q.Encode(), nil, &res)
			if err != nil {
				return err
			}
			if asJSON {
				return printRaw(cmd, raw)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "AGE\tTYPE\tOBJECT\tREASON\tMESSAGE")
			for _, e := range res.Items {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%s\t%s\n", age(e.Metadata.CreationTimestamp), dash(e.Type), e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason, e.Message)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&device, "device", "", "Only events for this device")
	cmd.Flags().StringVar(&fleetName, "fleet", "", "Only events for this fleet")
	cmd.Flags().StringVar(&reason, "reason", "", "Only this reason (e.g. DeviceDisconnected)")
	cmd.Flags().StringVar(&since, "since", "", "Only newer events (1h or RFC 3339)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum events (default 200)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")
	return cmd
}
