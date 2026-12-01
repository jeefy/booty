package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func newAppCmd(opts *cliOptions) *cobra.Command {
	appCmd := &cobra.Command{
		Use:   "app",
		Short: "Browse, install, and manage homelab applications",
	}

	appCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List installed applications and their sync/health status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Apps []struct {
					Name         string `json:"name"`
					Namespace    string `json:"namespace"`
					Version      string `json:"version"`
					SyncStatus   string `json:"syncStatus"`
					HealthStatus string `json:"healthStatus"`
					Hostname     string `json:"hostname"`
				} `json:"apps"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/apps", nil, &resp); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(resp.Apps) == 0 {
				_, _ = fmt.Fprintln(out, "No apps installed yet. Run `bootyctl app catalog` or `bootyctl app search <query>`.")
				return nil
			}
			_, _ = fmt.Fprintf(out, "%-20s %-16s %-12s %-12s %-12s %s\n", "NAME", "NAMESPACE", "VERSION", "SYNC", "HEALTH", "HOST")
			for _, a := range resp.Apps {
				_, _ = fmt.Fprintf(out, "%-20s %-16s %-12s %-12s %-12s %s\n",
					a.Name, a.Namespace, a.Version, nonEmpty(a.SyncStatus, "-"), nonEmpty(a.HealthStatus, "-"), nonEmpty(a.Hostname, "-"))
			}
			return nil
		},
	})

	appCmd.AddCommand(&cobra.Command{
		Use:   "catalog",
		Short: "List Booty's curated one-click homelab app presets",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Apps []struct {
					ID          string `json:"id"`
					Category    string `json:"category"`
					Version     string `json:"version"`
					Description string `json:"description"`
				} `json:"apps"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/apps/catalog", nil, &resp); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "%-18s %-14s %-10s %s\n", "PRESET", "CATEGORY", "VERSION", "DESCRIPTION")
			for _, a := range resp.Apps {
				_, _ = fmt.Fprintf(out, "%-18s %-14s %-10s %s\n", a.ID, a.Category, a.Version, a.Description)
			}
			return nil
		},
	})

	appCmd.AddCommand(&cobra.Command{
		Use:   "search <query>",
		Short: "Search Artifact Hub for Helm charts",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Results []struct {
					RepoName    string `json:"repoName"`
					Name        string `json:"name"`
					Version     string `json:"version"`
					Stars       int    `json:"stars"`
					Description string `json:"description"`
				} `json:"results"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/apps/catalog/search?q="+url.QueryEscape(args[0]), nil, &resp); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, r := range resp.Results {
				_, _ = fmt.Fprintf(out, "%s/%s\t%s\t★%d\t%s\n", r.RepoName, r.Name, r.Version, r.Stars, r.Description)
			}
			return nil
		},
	})

	var (
		presetID    string
		repoURL     string
		chart       string
		chartVer    string
		namespace   string
		valuesFile  string
		expose      bool
		hostname    string
		serviceName string
		servicePort int
	)
	installCmd := &cobra.Command{
		Use:   "install [name]",
		Short: "Install a curated preset or Helm/OCI chart via GitOps",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			valuesYAML := ""
			if valuesFile != "" {
				raw, err := os.ReadFile(valuesFile)
				if err != nil {
					return err
				}
				valuesYAML = string(raw)
			}
			if presetID == "" && repoURL == "" && name != "" {
				presetID = name
			}
			c := newAPIClient(opts.serverURL)
			var out map[string]any
			_, err := c.doJSON(cmd.Context(), http.MethodPost, "/apps", map[string]any{
				"name":        name,
				"presetId":    presetID,
				"namespace":   namespace,
				"repoURL":     repoURL,
				"chart":       chart,
				"version":     chartVer,
				"valuesYAML":  valuesYAML,
				"expose":      expose,
				"hostname":    hostname,
				"serviceName": serviceName,
				"servicePort": servicePort,
			}, &out)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Installed %v (version %v)\n", out["name"], out["version"])
			return nil
		},
	}
	installCmd.Flags().StringVar(&presetID, "preset", "", "Curated preset ID (e.g. homepage, jellyfin)")
	installCmd.Flags().StringVar(&repoURL, "repo", "", "Helm repository URL (https://... or oci://...)")
	installCmd.Flags().StringVar(&chart, "chart", "", "Helm chart name")
	installCmd.Flags().StringVar(&chartVer, "version", "", "Helm chart version")
	installCmd.Flags().StringVar(&namespace, "namespace", "", "Target Kubernetes namespace")
	installCmd.Flags().StringVarP(&valuesFile, "values", "f", "", "Path to values.yaml file")
	installCmd.Flags().BoolVar(&expose, "expose", true, "Create an Envoy Gateway HTTPRoute")
	installCmd.Flags().StringVar(&hostname, "hostname", "", "Custom HTTPRoute hostname")
	installCmd.Flags().StringVar(&serviceName, "service", "", "Backend Kubernetes Service name")
	installCmd.Flags().IntVar(&servicePort, "port", 0, "Backend Kubernetes Service port")
	appCmd.AddCommand(installCmd)

	appCmd.AddCommand(&cobra.Command{
		Use:   "uninstall <name>",
		Short: "Remove an installed application from GitOps",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodDelete, "/apps/"+url.PathEscape(args[0]), nil, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Uninstalled %s\n", args[0])
			return nil
		},
	})

	repoCmd := &cobra.Command{
		Use:   "repo",
		Short: "Manage third-party Helm repositories",
	}
	repoCmd.AddCommand(&cobra.Command{
		Use:   "add <name> <url>",
		Short: "Register an HTTP or OCI Helm repository",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/apps/repos", map[string]string{
				"name": args[0],
				"url":  args[1],
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Added Helm repo %s (%s)\n", args[0], args[1])
			return nil
		},
	})
	repoCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List registered custom Helm repositories",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Repos []struct {
					Name string `json:"name"`
					URL  string `json:"url"`
					OCI  bool   `json:"oci"`
				} `json:"repos"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/apps/repos", nil, &resp); err != nil {
				return err
			}
			for _, r := range resp.Repos {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-18s %s\n", r.Name, r.URL)
			}
			return nil
		},
	})
	appCmd.AddCommand(repoCmd)

	return appCmd
}

func newAlertCmd(opts *cliOptions) *cobra.Command {
	alertCmd := &cobra.Command{
		Use:   "alert",
		Short: "Configure alert receivers (Discord, Slack, ntfy, Pushover, SMTP, Webhook) and test routing",
	}

	alertCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List configured alert receivers",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Receivers []struct {
					ID         string   `json:"id"`
					Name       string   `json:"name"`
					Type       string   `json:"type"`
					Enabled    bool     `json:"enabled"`
					Severities []string `json:"severities"`
				} `json:"receivers"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodGet, "/alerts/receivers", nil, &resp); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "%-14s %-22s %-10s %-8s %s\n", "ID", "NAME", "TYPE", "ENABLED", "SEVERITIES")
			for _, r := range resp.Receivers {
				sevs := strings.Join(r.Severities, ",")
				if sevs == "" {
					sevs = "all"
				}
				_, _ = fmt.Fprintf(out, "%-14s %-22s %-10s %-8v %s\n", r.ID, r.Name, r.Type, r.Enabled, sevs)
			}
			return nil
		},
	})

	var (
		recType    string
		recName    string
		webhookURL string
		topic      string
		serverURL  string
		token      string
		userKey    string
		severities string
	)
	addCmd := &cobra.Command{
		Use:   "add",
		Short: "Add an alert receiver",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var sevs []string
			for _, s := range strings.Split(severities, ",") {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					sevs = append(sevs, trimmed)
				}
			}
			c := newAPIClient(opts.serverURL)
			var out map[string]any
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/alerts/receivers", map[string]any{
				"name":       recName,
				"type":       recType,
				"enabled":    true,
				"webhookURL": webhookURL,
				"serverURL":  serverURL,
				"topic":      topic,
				"token":      token,
				"userKey":    userKey,
				"severities": sevs,
			}, &out); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Saved receiver %v (id=%v)\n", out["name"], out["id"])
			return nil
		},
	}
	addCmd.Flags().StringVar(&recType, "type", "discord", "Receiver type: discord, slack, ntfy, pushover, email, webhook")
	addCmd.Flags().StringVar(&recName, "name", "Homelab Alerts", "Display name")
	addCmd.Flags().StringVar(&webhookURL, "webhook", "", "Webhook URL (Discord/Slack/Webhook)")
	addCmd.Flags().StringVar(&serverURL, "ntfy-url", "", "ntfy server URL (default https://ntfy.sh)")
	addCmd.Flags().StringVar(&topic, "topic", "", "ntfy topic")
	addCmd.Flags().StringVar(&token, "token", "", "API token (ntfy/Pushover)")
	addCmd.Flags().StringVar(&userKey, "user-key", "", "Pushover user key")
	addCmd.Flags().StringVar(&severities, "severities", "critical,warning", "Comma-separated severities")
	alertCmd.AddCommand(addCmd)

	var testID string
	testCmd := &cobra.Command{
		Use:   "test",
		Short: "Send a test alert to all enabled receivers (or one by --id)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var resp struct {
				Sent int `json:"sent"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/alerts/test", map[string]string{"receiverId": testID}, &resp); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Dispatched test alert to %d receiver(s)\n", resp.Sent)
			return nil
		},
	}
	testCmd.Flags().StringVar(&testID, "id", "", "Optional receiver ID")
	alertCmd.AddCommand(testCmd)

	return alertCmd
}
