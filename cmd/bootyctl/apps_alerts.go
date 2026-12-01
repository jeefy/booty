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

func newPlatformCmd(opts *cliOptions) *cobra.Command {
	platCmd := &cobra.Command{
		Use:   "platform",
		Short: "Bootstrap and configure homelab platform settings (monitoring, ingress, Gitea DB)",
	}

	var giteaURL string
	bootstrapCmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Trigger idempotent Day-0 platform bootstrap (storage, Gitea, GitOps repo, Argo CD)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			var out map[string]any
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/bootstrap", map[string]string{
				"giteaURL": giteaURL,
			}, &out); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Platform bootstrap started; follow progress with `bootyctl platform status` or the web UI.")
			return nil
		},
	}
	bootstrapCmd.Flags().StringVar(&giteaURL, "gitea-url", "", "Optional Gitea URL reachable from Booty")
	platCmd.AddCommand(bootstrapCmd)

	var (
		monitoring  string
		exposure    string
		domain      string
		metallbPool string
	)
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Update platform monitoring profile (lite/prometheus) or exposure settings",
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			if monitoring != "" {
				body["monitoring"] = monitoring
			}
			if exposure != "" {
				body["exposure"] = exposure
			}
			if domain != "" {
				body["domain"] = domain
			}
			if metallbPool != "" {
				body["metallbPool"] = metallbPool
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", body, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Platform configuration updated.")
			return nil
		},
	}
	cfgCmd.Flags().StringVar(&monitoring, "monitoring", "", "Monitoring profile: lite or prometheus")
	cfgCmd.Flags().StringVar(&exposure, "exposure", "", "Ingress exposure: simple or custom")
	cfgCmd.Flags().StringVar(&domain, "domain", "", "Custom base domain (when exposure=custom)")
	cfgCmd.Flags().StringVar(&metallbPool, "metallb-pool", "", "MetalLB IP pool CIDR or range")
	platCmd.AddCommand(cfgCmd)

	platCmd.AddCommand(
		newPlatformAddonsCmd(opts),
		newPlatformBackupsCmd(opts),
		newPlatformKuredCmd(opts),
		newPlatformDeschedulerCmd(opts),
		newPlatformSpegelCmd(opts),
		newPlatformDNSCmd(opts),
	)

	return platCmd
}

func newPlatformAddonsCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "addons",
		Short: "Show status and configuration of built-in platform addons",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newAPIClient(opts.serverURL)
			st, _, err := c.platformStatus(cmd.Context())
			if err != nil {
				return err
			}
			a := st.State.Addons
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "ADDON", "STATE", "SUMMARY")
			backupSummary := fmt.Sprintf("provider=%s bucket=%s creds=%v daily=%q weekly=%q",
				nonEmpty(string(a.Backups.Provider), "s3"), nonEmpty(a.Backups.Bucket, "<unset>"), a.Backups.HasCredentials, a.Backups.DailySchedule, a.Backups.WeeklySchedule)
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "backups", onOff(a.Backups.Enabled), backupSummary)
			kuredSummary := fmt.Sprintf("window=%s-%s (%s) period=%s safety-net=%s",
				a.Kured.StartTime, a.Kured.EndTime, a.Kured.TimeZone, a.Kured.Period, onOff(a.Kured.UncordonSafetyNet))
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "kured", onOff(a.Kured.Enabled), kuredSummary)
			deschedSummary := fmt.Sprintf("schedule=%q pods=%d%%/%d%%",
				a.Descheduler.Schedule, a.Descheduler.LowNodePodThreshold, a.Descheduler.TargetPodThreshold)
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "descheduler", onOff(a.Descheduler.Enabled), deschedSummary)
			spegelSummary := fmt.Sprintf("ports=%d/%d registries=%d",
				a.Spegel.HostPort, a.Spegel.NodePort, len(a.Spegel.MirroredRegistries))
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "spegel", onOff(a.Spegel.Enabled), spegelSummary)
			_, _ = fmt.Fprintf(out, "%-14s %-8s upstreams=%s\n", "coredns", onOff(a.DNS.CoreDNSEnabled), strings.Join(a.DNS.Upstreams, ","))
			adguardSummary := fmt.Sprintf("replicas=%d ip=%s", a.DNS.AdGuardReplicas, nonEmpty(a.DNS.AdGuardIP, "auto"))
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "adguard", onOff(a.DNS.AdGuardEnabled), adguardSummary)
			return nil
		},
	}
}

func newPlatformBackupsCmd(opts *cliOptions) *cobra.Command {
	var (
		enable     bool
		disable    bool
		provider   string
		bucket     string
		region     string
		endpoint   string
		prefix     string
		daily      string
		weekly     string
		namespaces string
		accessKey  string
		secretKey  string
		credsFile  string
	)
	cmd := &cobra.Command{
		Use:   "backups",
		Short: "Configure Velero backups (S3/MinIO/R2/GCP/Azure) and cloud credentials",
		RunE: func(cmd *cobra.Command, _ []string) error {
			patch := map[string]any{}
			if enable {
				patch["enabled"] = true
			} else if disable {
				patch["enabled"] = false
			}
			if provider != "" {
				patch["provider"] = provider
			}
			if bucket != "" {
				patch["bucket"] = bucket
			}
			if region != "" {
				patch["region"] = region
			}
			if cmd.Flags().Changed("endpoint") {
				patch["endpoint"] = endpoint
			}
			if cmd.Flags().Changed("prefix") {
				patch["prefix"] = prefix
			}
			if daily != "" {
				patch["dailySchedule"] = daily
			}
			if weekly != "" {
				patch["weeklySchedule"] = weekly
			}
			if namespaces != "" {
				var list []string
				for _, ns := range strings.Split(namespaces, ",") {
					if t := strings.TrimSpace(ns); t != "" {
						list = append(list, t)
					}
				}
				patch["includedNamespaces"] = list
			}
			if credsFile != "" {
				raw, err := os.ReadFile(credsFile)
				if err != nil {
					return err
				}
				patch["credentials"] = string(raw)
			}
			if accessKey != "" {
				patch["accessKey"] = accessKey
			}
			if secretKey != "" {
				patch["secretKey"] = secretKey
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", map[string]any{
				"addons": map[string]any{"backups": patch},
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Velero backup configuration updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&enable, "enable", false, "Enable Velero backups")
	cmd.Flags().BoolVar(&disable, "disable", false, "Disable Velero backups")
	cmd.Flags().StringVar(&provider, "provider", "", "Backup provider: s3, gcp, azure")
	cmd.Flags().StringVar(&bucket, "bucket", "", "Object storage bucket/container name")
	cmd.Flags().StringVar(&region, "region", "", "S3 region (default us-east-1)")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "S3-compatible endpoint URL (MinIO, R2, B2)")
	cmd.Flags().StringVar(&prefix, "prefix", "", "Optional object prefix inside bucket")
	cmd.Flags().StringVar(&daily, "daily-schedule", "", "Cron for daily-critical backup")
	cmd.Flags().StringVar(&weekly, "weekly-schedule", "", "Cron for weekly full backup")
	cmd.Flags().StringVar(&namespaces, "namespaces", "", "Comma-separated namespaces for daily-critical backup")
	cmd.Flags().StringVar(&accessKey, "access-key", "", "S3 access key (stored in K8s Secret velero/cloud-credentials, never Git)")
	cmd.Flags().StringVar(&secretKey, "secret-key", "", "S3 secret key (stored in K8s Secret velero/cloud-credentials, never Git)")
	cmd.Flags().StringVar(&credsFile, "credentials-file", "", "Path to raw Velero cloud credentials file (stored in K8s Secret only)")
	return cmd
}

func newPlatformKuredCmd(opts *cliOptions) *cobra.Command {
	var (
		enable    bool
		disable   bool
		start     string
		end       string
		tz        string
		period    string
		days      string
		safetyNet bool
	)
	cmd := &cobra.Command{
		Use:   "kured",
		Short: "Configure Kured automated node reboots and uncordon safety net",
		RunE: func(cmd *cobra.Command, _ []string) error {
			patch := map[string]any{}
			if enable {
				patch["enabled"] = true
			} else if disable {
				patch["enabled"] = false
			}
			if start != "" {
				patch["startTime"] = start
			}
			if end != "" {
				patch["endTime"] = end
			}
			if tz != "" {
				patch["timeZone"] = tz
			}
			if period != "" {
				patch["period"] = period
			}
			if days != "" {
				var list []string
				for _, d := range strings.Split(days, ",") {
					if t := strings.TrimSpace(d); t != "" {
						list = append(list, t)
					}
				}
				patch["rebootDays"] = list
			}
			if cmd.Flags().Changed("uncordon-safety-net") {
				patch["uncordonSafetyNet"] = safetyNet
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", map[string]any{
				"addons": map[string]any{"kured": patch},
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Kured configuration updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&enable, "enable", false, "Enable Kured")
	cmd.Flags().BoolVar(&disable, "disable", false, "Disable Kured")
	cmd.Flags().StringVar(&start, "start-time", "", "Reboot window start (HH:MM)")
	cmd.Flags().StringVar(&end, "end-time", "", "Reboot window end (HH:MM)")
	cmd.Flags().StringVar(&tz, "timezone", "", "IANA time zone (e.g. America/Detroit, UTC)")
	cmd.Flags().StringVar(&period, "period", "", "Sentinel poll period (e.g. 15m)")
	cmd.Flags().StringVar(&days, "reboot-days", "", "Comma-separated days (mon,tue,wed,thu,fri,sat,sun)")
	cmd.Flags().BoolVar(&safetyNet, "uncordon-safety-net", true, "Enable 10m uncordon safety-net CronJob")
	return cmd
}

func newPlatformDeschedulerCmd(opts *cliOptions) *cobra.Command {
	var (
		enable     bool
		disable    bool
		schedule   string
		lowPods    int
		targetPods int
	)
	cmd := &cobra.Command{
		Use:   "descheduler",
		Short: "Configure Kubernetes Descheduler pod rebalancing",
		RunE: func(cmd *cobra.Command, _ []string) error {
			patch := map[string]any{}
			if enable {
				patch["enabled"] = true
			} else if disable {
				patch["enabled"] = false
			}
			if schedule != "" {
				patch["schedule"] = schedule
			}
			if cmd.Flags().Changed("low-pods") {
				patch["lowNodePodThreshold"] = lowPods
			}
			if cmd.Flags().Changed("target-pods") {
				patch["targetPodThreshold"] = targetPods
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", map[string]any{
				"addons": map[string]any{"descheduler": patch},
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Descheduler configuration updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&enable, "enable", false, "Enable Descheduler")
	cmd.Flags().BoolVar(&disable, "disable", false, "Disable Descheduler")
	cmd.Flags().StringVar(&schedule, "schedule", "", "Cron schedule (default '*/10 * * * *')")
	cmd.Flags().IntVar(&lowPods, "low-pods", 40, "LowNodeUtilization pod percentage threshold")
	cmd.Flags().IntVar(&targetPods, "target-pods", 65, "LowNodeUtilization target pod percentage threshold")
	return cmd
}

func newPlatformSpegelCmd(opts *cliOptions) *cobra.Command {
	var (
		enable     bool
		disable    bool
		registries string
		hostPort   int
		nodePort   int
	)
	cmd := &cobra.Command{
		Use:   "spegel",
		Short: "Configure Spegel peer-to-peer OCI image mirror",
		RunE: func(cmd *cobra.Command, _ []string) error {
			patch := map[string]any{}
			if enable {
				patch["enabled"] = true
			} else if disable {
				patch["enabled"] = false
			}
			if registries != "" {
				var list []string
				for _, r := range strings.Split(registries, ",") {
					if t := strings.TrimSpace(r); t != "" {
						list = append(list, t)
					}
				}
				patch["mirroredRegistries"] = list
			}
			if cmd.Flags().Changed("host-port") {
				patch["hostPort"] = hostPort
			}
			if cmd.Flags().Changed("node-port") {
				patch["nodePort"] = nodePort
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", map[string]any{
				"addons": map[string]any{"spegel": patch},
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Spegel configuration updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&enable, "enable", false, "Enable Spegel")
	cmd.Flags().BoolVar(&disable, "disable", false, "Disable Spegel")
	cmd.Flags().StringVar(&registries, "registries", "", "Comma-separated mirrored registry URLs")
	cmd.Flags().IntVar(&hostPort, "host-port", 30020, "Host registry mirror port")
	cmd.Flags().IntVar(&nodePort, "node-port", 30021, "NodePort for registry mirror")
	return cmd
}

func newPlatformDNSCmd(opts *cliOptions) *cobra.Command {
	var (
		coredns     bool
		adguard     bool
		replicas    int
		adguardIP   string
		secondaryIP string
		upstreams   string
		rewrites    []string
	)
	cmd := &cobra.Command{
		Use:   "dns",
		Short: "Configure split-horizon CoreDNS and AdGuard Home",
		RunE: func(cmd *cobra.Command, _ []string) error {
			patch := map[string]any{}
			if cmd.Flags().Changed("coredns") {
				patch["corednsEnabled"] = coredns
			}
			if cmd.Flags().Changed("adguard") {
				patch["adguardEnabled"] = adguard
			}
			if cmd.Flags().Changed("adguard-replicas") {
				patch["adguardReplicas"] = replicas
			}
			if cmd.Flags().Changed("adguard-ip") {
				patch["adguardIP"] = adguardIP
			}
			if cmd.Flags().Changed("adguard-secondary-ip") {
				patch["adguardSecondaryIP"] = secondaryIP
			}
			if upstreams != "" {
				var list []string
				for _, u := range strings.Split(upstreams, ",") {
					if t := strings.TrimSpace(u); t != "" {
						list = append(list, t)
					}
				}
				patch["upstreams"] = list
			}
			if cmd.Flags().Changed("rewrite") {
				list := make([]map[string]string, 0, len(rewrites))
				for _, raw := range rewrites {
					d, a, ok := strings.Cut(raw, "=")
					if !ok || strings.TrimSpace(d) == "" || strings.TrimSpace(a) == "" {
						return fmt.Errorf("invalid --rewrite %q: expected domain=ip", raw)
					}
					list = append(list, map[string]string{"domain": strings.TrimSpace(d), "answer": strings.TrimSpace(a)})
				}
				patch["rewrites"] = list
			}
			c := newAPIClient(opts.serverURL)
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/config", map[string]any{
				"addons": map[string]any{"dns": patch},
			}, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "DNS (CoreDNS/AdGuard) configuration updated.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&coredns, "coredns", true, "Enable Booty-managed split-horizon CoreDNS Corefile")
	cmd.Flags().BoolVar(&adguard, "adguard", true, "Enable AdGuard Home")
	cmd.Flags().IntVar(&replicas, "adguard-replicas", 1, "AdGuard Home replica count (2 enables HA + adguardhome-sync)")
	cmd.Flags().StringVar(&adguardIP, "adguard-ip", "", "Optional static MetalLB IP for primary AdGuard DNS")
	cmd.Flags().StringVar(&secondaryIP, "adguard-secondary-ip", "", "Optional static MetalLB IP for secondary AdGuard DNS")
	cmd.Flags().StringVar(&upstreams, "upstreams", "", "Comma-separated fallback DNS servers (e.g. 1.1.1.1,9.9.9.9)")
	cmd.Flags().StringSliceVar(&rewrites, "rewrite", nil, "Custom DNS rewrite as domain=ip (repeatable)")
	return cmd
}
