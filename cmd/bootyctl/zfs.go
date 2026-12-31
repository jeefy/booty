package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	"github.com/jeefy/booty/pkg/zfs/service"
	"gopkg.in/yaml.v3"
)

func newZFSCmd(opts *cliOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "zfs",
		Short: "Inspect and change ZFS pools, datasets, disks, protection and jobs",
	}
	cmd.AddCommand(
		newZFSListCmd(opts),
		newZFSGetCmd(opts),
		newZFSPreviewCmd(opts),
		newZFSApplyCmd(opts),
		newZFSJobCmd(opts),
		newZFSSnapshotsCmd(opts),
	)
	return cmd
}

func zfsResources() string {
	var rs []string
	for _, k := range service.Kinds {
		rs = append(rs, k.Resource)
	}
	return strings.Join(rs, "|")
}

func newZFSListCmd(opts *cliOptions) *cobra.Command {
	var ns string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list <" + zfsResources() + ">",
		Short: "List ZFS objects of one kind",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, ok := service.KindByResource(args[0])
			if !ok {
				return fmt.Errorf("unknown resource %q (want %s)", args[0], zfsResources())
			}
			path := "/api/zfs/" + k.Resource
			if ns != "" {
				path += "?namespace=" + url.QueryEscape(ns)
			}
			var res struct {
				Items []map[string]any `json:"items"`
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, path, nil, &res)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				_, _ = out.Write(raw)
				_, _ = fmt.Fprintln(out)
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAMESPACE\tNAME\tNODE\tSTATUS")
			for _, o := range res.Items {
				md, _ := o["metadata"].(map[string]any)
				spec, _ := o["spec"].(map[string]any)
				st, _ := o["status"].(map[string]any)
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", dash(md["namespace"]), dash(md["name"]), dash(spec["nodeName"]), zfsStatus(st))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "", "Namespace (namespaced kinds; default all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print raw JSON")
	return cmd
}

func dash(v any) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return "-"
}

// zfsStatus summarises status: health, phase or state, followed by a
// job's progress (status.progressPct, a decimal string) as a percentage.
func zfsStatus(st map[string]any) string {
	for _, k := range []string{"health", "phase", "state"} {
		if s, ok := st[k].(string); ok && s != "" {
			if p, ok := st["progressPct"].(string); ok && p != "" {
				return s + " " + p + "%"
			}
			return s
		}
	}
	return "-"
}

func newZFSGetCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "get <resource> [namespace] <name>",
		Short: "Show one ZFS object as YAML",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, ok := service.KindByResource(args[0])
			if !ok {
				return fmt.Errorf("unknown resource %q (want %s)", args[0], zfsResources())
			}
			if k.Namespaced != (len(args) == 3) {
				return fmt.Errorf("%s needs %s arguments", k.Kind, map[bool]string{true: "<namespace> <name>", false: "<name>"}[k.Namespaced])
			}
			path := "/api/zfs/" + k.Resource
			for _, a := range args[1:] {
				path += "/" + url.PathEscape(a)
			}
			raw, err := opts.client().doJSON(cmd.Context(), http.MethodGet, path, nil, nil)
			if err != nil {
				return err
			}
			y, err := jsonToYAML(raw)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(y)
			return err
		},
	}
}

// readObject reads a YAML/JSON manifest from a file ("-" for stdin).
func readObject(cmd *cobra.Command, file string) (map[string]any, error) {
	if file == "" {
		return nil, errors.New("-f is required")
	}
	r := io.Reader(cmd.InOrStdin())
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, err
	}
	var o map[string]any
	if err := yaml.Unmarshal(b, &o); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", file, err)
	}
	return o, nil
}

func printPreview(out io.Writer, p service.Preview) {
	_, _ = fmt.Fprintf(out, "%s %s", p.Kind, nonEmpty(p.Name, "(new)"))
	if p.Node != "" {
		_, _ = fmt.Fprintf(out, " on %s", p.Node)
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintf(out, "\nCommands:\n%s\n", indent(p.CLI))
	if len(p.Findings) > 0 {
		_, _ = fmt.Fprintln(out, "\nGuardrails:")
		for _, f := range p.Findings {
			_, _ = fmt.Fprintf(out, "  [%s] %s: %s\n", f.Severity, f.Code, f.Message)
		}
	}
	if g := p.GitOps; g != nil {
		_, _ = fmt.Fprintf(out, "\nGitOps-managed by %s; ", g.Instance)
		if g.Committable {
			_, _ = fmt.Fprintf(out, "Booty commits %s.\n", g.Path)
		} else {
			_, _ = fmt.Fprintf(out, "commit this patch to its source:\n%s", indent(g.Patch))
		}
	}
	switch {
	case p.Blocked:
		_, _ = fmt.Fprintln(out, "\nBLOCKED by guardrails.")
	case p.ConfirmName != "":
		_, _ = fmt.Fprintf(out, "\nConfirm with: --confirm %q\n", p.ConfirmName)
	}
}

func indent(s string) string {
	s = strings.TrimRight(s, "\n")
	return "  " + strings.ReplaceAll(s, "\n", "\n  ") + "\n"
}

func newZFSPreviewCmd(opts *cliOptions) *cobra.Command {
	var file string
	var gitops bool
	cmd := &cobra.Command{
		Use:   "preview -f <manifest>",
		Short: "Show the host commands, guardrails and GitOps patch for a ZFS object without changing anything",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := readObject(cmd, file)
			if err != nil {
				return err
			}
			var p service.Preview
			if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/zfs/preview", service.PreviewRequest{Object: o, GitOps: gitops}, &p); err != nil {
				return err
			}
			printPreview(cmd.OutOrStdout(), p)
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "Manifest file (YAML or JSON; - for stdin)")
	cmd.Flags().BoolVar(&gitops, "gitops", false, "Preview committing a new object to Booty's GitOps repo")
	return cmd
}

// postConfirmed posts in and, on a 422 refusal, prints the preview.
func postConfirmed(cmd *cobra.Command, opts *cliOptions, path string, in, out any) error {
	raw, err := opts.client().doJSON(cmd.Context(), http.MethodPost, path, in, out)
	if err != nil {
		var refused struct {
			Preview *service.Preview `json:"preview"`
		}
		if json.Unmarshal(raw, &refused) == nil && refused.Preview != nil {
			printPreview(cmd.ErrOrStderr(), *refused.Preview)
		}
	}
	return err
}

func newZFSApplyCmd(opts *cliOptions) *cobra.Command {
	var file, confirm string
	var gitops, dryRun bool
	cmd := &cobra.Command{
		Use:   "apply -f <manifest> --confirm <name>",
		Short: "Create or patch a desired-state ZFS object (GitOps-managed objects are committed or returned as a patch)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := readObject(cmd, file)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if dryRun {
				var p service.Preview
				if _, err := opts.client().doJSON(cmd.Context(), http.MethodPost, "/api/zfs/preview", service.PreviewRequest{Object: o, GitOps: gitops}, &p); err != nil {
					return err
				}
				printPreview(out, p)
				return nil
			}
			var res service.ApplyResult
			if err := postConfirmed(cmd, opts, "/api/zfs/objects", service.ApplyRequest{Object: o, Confirm: confirm, GitOps: gitops}, &res); err != nil {
				return err
			}
			switch res.Mode {
			case service.ModeCommitted:
				_, _ = fmt.Fprintf(out, "committed %s (%s); Argo CD syncs it\n", res.Path, res.Commit)
			case service.ModePatch:
				_, _ = fmt.Fprintf(out, "%s %s is managed by %s; nothing changed. Commit this patch to its source:\n%s",
					res.Preview.Kind, res.Preview.Name, res.Preview.GitOps.Instance, res.Preview.GitOps.Patch)
			default:
				_, _ = fmt.Fprintf(out, "applied %s %s\n", res.Preview.Kind, res.Preview.Name)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "Manifest file (YAML or JSON; - for stdin)")
	cmd.Flags().StringVar(&confirm, "confirm", "", "Typed confirmation: the pool name, dataset path or object name")
	cmd.Flags().BoolVar(&gitops, "gitops", false, "Commit a new object to Booty's GitOps repo instead of applying it")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Only preview")
	return cmd
}

func newZFSJobCmd(opts *cliOptions) *cobra.Command {
	jobCmd := &cobra.Command{Use: "job", Short: "Run one-shot ZFS operations (scrub, replace, snapshot, rollback, ...)"}
	var (
		req    service.JobRequest
		target string
		params []string
	)
	create := &cobra.Command{
		Use:   "create <action> --target <Kind>/<name> --confirm <name>",
		Short: "Create a ZFSJob (every real run needs --confirm, and so does --dry-run of a destructive action)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, name, ok := strings.Cut(target, "/")
			if !ok || kind == "" || name == "" {
				return errors.New("--target must be <Kind>/<name>, e.g. ZFSPool/tank")
			}
			req.Action = zfsAction(args[0])
			req.TargetRef.Kind, req.TargetRef.Name = kind, name
			req.Parameters = map[string]string{}
			for _, p := range params {
				k, v, ok := strings.Cut(p, "=")
				if !ok {
					return fmt.Errorf("--param %q: want key=value", p)
				}
				req.Parameters[k] = v
			}
			var res service.JobResult
			if err := postConfirmed(cmd, opts, "/api/zfs/jobs", req, &res); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			printPreview(out, res.Preview)
			_, _ = fmt.Fprintf(out, "\ncreated ZFSJob %s/%s%s\n", res.Namespace, res.Name, map[bool]string{true: " (dry run)"}[req.DryRun])
			return nil
		},
	}
	create.Flags().StringVar(&target, "target", "", "Target <Kind>/<object name> (ZFSPool, ZFSDataset, ZFSBlockDevice); the object name is the NAME column of bootyctl zfs list")
	create.Flags().StringArrayVar(&params, "param", nil, "Action parameter key=value (repeatable)")
	create.Flags().StringVar(&req.Confirm, "confirm", "", "Typed confirmation: the pool name, the dataset path, or a device's /dev/disk/by-id base name")
	create.Flags().BoolVar(&req.DryRun, "dry-run", false, "Create a dry-run job: the agent only plans and reports")
	create.Flags().StringVarP(&req.Namespace, "namespace", "n", "", "Job namespace (default booty-zfs)")
	create.Flags().StringVar(&req.NodeName, "node", "", "Node (default: the target's node)")
	jobCmd.AddCommand(create)
	return jobCmd
}

func zfsAction(a string) zfsv1.JobAction { return zfsv1.JobAction(a) }

func newZFSSnapshotsCmd(opts *cliOptions) *cobra.Command {
	cmd := &cobra.Command{Use: "snapshots", Short: "List, browse, download from and diff snapshots"}
	var node string
	mk := func(use, short, ep string, nargs int, keys []string, download bool) *cobra.Command {
		var output string
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.ExactArgs(nargs),
			RunE: func(cmd *cobra.Command, args []string) error {
				q := url.Values{}
				for i, a := range args {
					q.Set(keys[i], a)
				}
				if node != "" {
					q.Set("node", node)
				}
				resp, err := zfsGet(cmd, opts, "/api/zfs/snapshots/"+ep+"?"+q.Encode())
				if err != nil {
					return err
				}
				defer func() { _ = resp.Body.Close() }()
				w := cmd.OutOrStdout()
				if download && output != "-" {
					if output == "" {
						output = args[len(args)-1][strings.LastIndexByte(args[len(args)-1], '/')+1:]
					}
					f, err := os.Create(output)
					if err != nil {
						return err
					}
					defer func() { _ = f.Close() }()
					w = f
				}
				if !download {
					b, err := io.ReadAll(resp.Body)
					if err != nil {
						return err
					}
					y, err := jsonToYAML(b)
					if err != nil {
						_, err = w.Write(b)
						return err
					}
					_, err = w.Write(y)
					return err
				}
				n, err := io.Copy(w, resp.Body)
				if err == nil && output != "-" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (%d bytes)\n", output, n)
				}
				return err
			},
		}
		if download {
			c.Flags().StringVarP(&output, "output", "o", "", "Output file (- for stdout; default the file name)")
		}
		return c
	}
	cmd.PersistentFlags().StringVar(&node, "node", "", "Node (default: from the dataset's ZFSDataset/ZFSPool)")
	cmd.AddCommand(
		mk("list <dataset>", "List snapshots of a dataset", "list", 1, []string{"dataset"}, false),
		mk("browse <dataset> <snapshot> [path]", "List a directory inside a snapshot", "browse", 3, []string{"dataset", "snapshot", "path"}, false),
		mk("download <dataset> <snapshot> <path>", "Download a file from a snapshot", "file", 3, []string{"dataset", "snapshot", "path"}, true),
		mk("diff <dataset> <from> [to]", "Show what changed between snapshots (or a snapshot and live)", "diff", 3, []string{"dataset", "from", "to"}, false),
	)
	for _, c := range cmd.Commands() {
		if c.Name() == "browse" || c.Name() == "diff" {
			c.Args = cobra.RangeArgs(2, 3)
		}
	}
	return cmd
}

// zfsGet streams a GET; a non-2xx answer becomes an error.
func zfsGet(cmd *cobra.Command, opts *cliOptions, path string) (*http.Response, error) {
	c := opts.client()
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("GET %s (%d): %s", path, resp.StatusCode, e.Error)
		}
		return nil, fmt.Errorf("GET %s (%d): %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

// jsonToYAML re-renders a JSON document as YAML.
func jsonToYAML(b []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return yaml.Marshal(v)
}
