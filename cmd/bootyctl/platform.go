package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/platform"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func newPlatformCmd(opts *cliOptions) *cobra.Command {
	platCmd := &cobra.Command{
		Use:   "platform",
		Short: "Bootstrap and configure homelab platform settings (monitoring, ingress, Gitea DB)",
	}
	platCmd.AddCommand(
		newPlatformStatusCmd(opts),
		newPlatformBootstrapCmd(opts),
		newPlatformConfigCmd(opts),
		newPlatformAddonsCmd(opts),
		newPlatformBackupsCmd(opts),
		newPlatformKuredCmd(opts),
		newPlatformDeschedulerCmd(opts),
		newPlatformDexCmd(opts),
		newPlatformSpegelCmd(opts),
		newPlatformStorageCmd(opts),
		newPlatformDNSCmd(opts),
		newPlatformFleetCmd(opts),
	)
	return platCmd
}

func newPlatformStatusCmd(opts *cliOptions) *cobra.Command {
	var (
		watch    bool
		interval time.Duration
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show platform mode and Day-0 bootstrap progress",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := opts.client()
			out := cmd.OutOrStdout()
			for {
				st, raw, err := c.platformStatus(cmd.Context())
				if err != nil {
					return err
				}
				b := st.State.Bootstrap
				if asJSON {
					_, _ = out.Write(raw)
					_, _ = fmt.Fprintln(out)
				} else {
					printPlatformStatus(out, st)
				}
				if watch && platform.BootstrapNotStarted(b.Phase) {
					// Nothing to wait for (B3).
					return errors.New("bootstrap has not started; run `bootyctl platform bootstrap`")
				}
				done := b.Phase != "running"
				if !watch || done {
					if b.Phase == "failed" {
						return fmt.Errorf("platform bootstrap failed: %s", b.LastError)
					}
					return nil
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(interval):
				}
				_, _ = fmt.Fprintln(out)
			}
		},
	}
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "Poll until the bootstrap is no longer running; exits non-zero if it failed or has not started")
	cmd.Flags().DurationVar(&interval, "interval", 3*time.Second, "Poll interval for --watch")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the raw /platform/status JSON")
	return cmd
}

func printPlatformStatus(out io.Writer, st *platformStatusAPI) {
	s := st.State
	b := s.Bootstrap
	_, _ = fmt.Fprintf(out, "Mode:        %s\n", s.Mode)
	_, _ = fmt.Fprintf(out, "Monitoring:  %s\n", s.Monitoring)
	_, _ = fmt.Fprintf(out, "Gitea DB:    %s\n", s.GiteaDB)
	_, _ = fmt.Fprintf(out, "Bootstrap:   %s\n", nonEmpty(b.Phase, "pending"))
	if b.StartedAt != "" {
		_, _ = fmt.Fprintf(out, "Started:     %s\n", b.StartedAt)
	}
	if b.CompletedAt != "" {
		_, _ = fmt.Fprintf(out, "Completed:   %s\n", b.CompletedAt)
	}
	if b.LastError != "" {
		_, _ = fmt.Fprintf(out, "Last error:  %s\n", b.LastError)
	}
	if b.BootyImage != "" {
		_, _ = fmt.Fprintf(out, "Booty image: %s (%s)\n", b.BootyImage, nonEmpty(b.BootyImageSource, platform.BootyImageGiven))
	}
	if len(b.Steps) > 0 {
		_, _ = fmt.Fprintf(out, "\n%-28s %-9s %s\n", "STEP", "STATUS", "MESSAGE")
		for _, step := range b.Steps {
			_, _ = fmt.Fprintf(out, "%-28s %-9s %s\n", step.Name, step.Status, step.Message)
		}
	}
}

func newPlatformBootstrapCmd(opts *cliOptions) *cobra.Command {
	var (
		repo, image string
		watch       bool
	)
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Trigger idempotent Day-0 platform bootstrap (storage, Gitea, GitOps repo, Argo CD)",
		Long: "Starts the Day-0 bootstrap in the background on the Booty server. The Gitea URL Booty\n" +
			"uses is a server setting (BOOTY_GITEA_URL), not a client flag.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]string{}
			if repo != "" {
				body["repo"] = repo
			}
			if image != "" {
				body["bootyImage"] = image
			}
			c := opts.client()
			// The 202 body is the state with this run already marked
			// running (B3).
			var accepted struct {
				Bootstrap struct {
					StartedAt string `json:"startedAt"`
				} `json:"bootstrap"`
			}
			if _, err := c.doJSON(cmd.Context(), http.MethodPost, "/platform/bootstrap", body, &accepted); err != nil {
				return err
			}
			if !watch {
				at := ""
				if accepted.Bootstrap.StartedAt != "" {
					at = " at " + accepted.Bootstrap.StartedAt
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Platform bootstrap started%s; follow progress with `bootyctl platform status --watch` or the web UI.\n", at)
				return nil
			}
			status := newPlatformStatusCmd(opts)
			status.SetOut(cmd.OutOrStdout())
			status.SetContext(cmd.Context())
			_ = status.Flags().Set("watch", "true")
			return status.RunE(status, nil)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "GitOps repository in Gitea as owner/name (default homelab/homelab)")
	cmd.Flags().StringVar(&image, "booty-image", "", "Booty image for the in-cluster jobs (pr-gate, deploy-watchdog, the Renovate CronJob's soak gate) and the ZFS agent (default: the last one given, else $BOOTY_IMAGE on the server, else the server's release image, else :latest)")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "Wait and show progress until this bootstrap run finishes; exits non-zero if it failed")
	return cmd
}

// patchBuilder turns explicitly-set flags into a JSON patch. Only flags the
// user passed are sent, so unset flags never overwrite server state, and an
// explicit empty value clears a string or list.
type patchBuilder struct {
	flags *pflag.FlagSet
	m     map[string]any
}

func newPatch(cmd *cobra.Command) *patchBuilder {
	return &patchBuilder{flags: cmd.Flags(), m: map[string]any{}}
}

func (p *patchBuilder) str(flag, key string) {
	if p.flags.Changed(flag) {
		v, _ := p.flags.GetString(flag)
		p.m[key] = strings.TrimSpace(v)
	}
}

func (p *patchBuilder) list(flag, key string) {
	if p.flags.Changed(flag) {
		v, _ := p.flags.GetString(flag)
		p.m[key] = splitList(v)
	}
}

func (p *patchBuilder) integer(flag, key string) {
	if p.flags.Changed(flag) {
		v, _ := p.flags.GetInt(flag)
		p.m[key] = v
	}
}

func (p *patchBuilder) boolean(flag, key string) {
	if p.flags.Changed(flag) {
		v, _ := p.flags.GetBool(flag)
		p.m[key] = v
	}
}

func (p *patchBuilder) enableDisable() {
	if p.flags.Changed("enable") {
		p.m["enabled"] = true
	}
	if p.flags.Changed("disable") {
		p.m["enabled"] = false
	}
}

func splitList(v string) []string {
	out := []string{}
	for _, item := range strings.Split(v, ",") {
		if t := strings.TrimSpace(item); t != "" {
			out = append(out, t)
		}
	}
	return out
}

var errNoChanges = errors.New("no settings given; pass at least one flag (see --help)")

func addEnableDisable(cmd *cobra.Command, what string) {
	cmd.Flags().Bool("enable", false, "Enable "+what)
	cmd.Flags().Bool("disable", false, "Disable "+what)
	cmd.MarkFlagsMutuallyExclusive("enable", "disable")
}

// sendPlatformConfig posts a config change and surfaces any server-side
// warning (e.g. the GitOps commit failed) as an error: the setting was
// saved, but has not reached the cluster.
func sendPlatformConfig(ctx context.Context, opts *cliOptions, out io.Writer, body map[string]any, done string) error {
	var resp struct {
		Warnings []string `json:"warnings"`
	}
	c := opts.client()
	if _, err := c.doJSON(ctx, http.MethodPost, "/platform/config", body, &resp); err != nil {
		return err
	}
	if len(resp.Warnings) > 0 {
		return fmt.Errorf("settings saved, but not applied to the cluster: %s", strings.Join(resp.Warnings, "; "))
	}
	_, _ = fmt.Fprintln(out, done)
	return nil
}

func addonCommand(opts *cliOptions, use, short, addon, done string, build func(*cobra.Command, *patchBuilder) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := newPatch(cmd)
			if err := build(cmd, p); err != nil {
				return err
			}
			if len(p.m) == 0 {
				return errNoChanges
			}
			return sendPlatformConfig(cmd.Context(), opts, cmd.OutOrStdout(), map[string]any{
				"addons": map[string]any{addon: p.m},
			}, done)
		},
	}
}

func newPlatformConfigCmd(opts *cliOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Update monitoring profile, exposure, TLS and Gitea database settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := newPatch(cmd)
			p.str("monitoring", "monitoring")
			p.str("exposure", "exposure")
			p.str("domain", "domain")
			p.str("metallb-pool", "metallbPool")
			p.str("tls", "tls")
			p.str("gitea-db", "giteaDB")
			if len(p.m) == 0 {
				return errNoChanges
			}
			return sendPlatformConfig(cmd.Context(), opts, cmd.OutOrStdout(), p.m, "Platform configuration updated.")
		},
	}
	cmd.Flags().String("monitoring", "", "Monitoring profile: lite or prometheus")
	cmd.Flags().String("exposure", "", "Ingress exposure: simple or custom")
	cmd.Flags().String("domain", "", "Custom base domain (when exposure=custom); empty clears it")
	cmd.Flags().String("metallb-pool", "", "MetalLB IP pool CIDR or range; its first address is the ingress VIP, kept for Envoy Gateway; empty clears it")
	cmd.Flags().String("tls", "", "TLS mode: local-ca or acme")
	cmd.Flags().String("gitea-db", "", "Gitea database: sqlite (postgres is refused: Booty has no SQLite-to-Postgres migration for Gitea yet)")
	return cmd
}

// spegelFleetOnly marks an enabled Spegel that Booty does not deploy yet:
// it renders only in fleet mode (#184).
const spegelFleetOnly = "(fleet only: deploys at fleet promote)"

// spegelWaitsForFleet reports an enabled Spegel that Booty does not deploy yet.
func spegelWaitsForFleet(st platform.State) bool {
	return st.Addons.Spegel.Enabled && !platform.SpegelDeployed(st)
}

// spegelState is Spegel's on/off state for `bootyctl status`, marked
// "(fleet only)" while an enabled Spegel waits for fleet mode.
func spegelState(st platform.State) string {
	if spegelWaitsForFleet(st) {
		return "on (fleet only)"
	}
	return onOff(st.Addons.Spegel.Enabled)
}

func newPlatformAddonsCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "addons",
		Short: "Show status and configuration of built-in platform addons",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := opts.client()
			st, _, err := c.platformStatus(cmd.Context())
			if err != nil {
				return err
			}
			a := st.State.Addons
			out := cmd.OutOrStdout()
			row := func(name string, on bool, summary string) {
				_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", name, onOff(on), summary)
			}
			_, _ = fmt.Fprintf(out, "%-14s %-8s %s\n", "ADDON", "STATE", "SUMMARY")
			row("backups", a.Backups.Enabled, fmt.Sprintf("provider=%s bucket=%s creds=%v daily=%q weekly=%q",
				nonEmpty(string(a.Backups.Provider), "s3"), nonEmpty(a.Backups.Bucket, "<unset>"), a.Backups.HasCredentials, a.Backups.DailySchedule, a.Backups.WeeklySchedule))
			row("kured", a.Kured.Enabled, fmt.Sprintf("window=%s-%s (%s) period=%s",
				a.Kured.StartTime, a.Kured.EndTime, a.Kured.TimeZone, a.Kured.Period))
			row("descheduler", a.Descheduler.Enabled, fmt.Sprintf("schedule=%q pods=%d%%/%d%%",
				a.Descheduler.Schedule, a.Descheduler.LowNodePodThreshold, a.Descheduler.TargetPodThreshold))
			spegel := fmt.Sprintf("ports=%d/%d registries=%d",
				a.Spegel.HostPort, a.Spegel.NodePort, len(a.Spegel.MirroredRegistries))
			if spegelWaitsForFleet(st.State) {
				spegel += " " + spegelFleetOnly
			}
			row("spegel", a.Spegel.Enabled, spegel)
			row("storage", a.Storage.Enabled, fmt.Sprintf("parent=%s snapshots=%s zvol=%s default=%s reclaim=%s",
				nonEmpty(a.Storage.ParentDataset, "<unset>"), nonEmpty(a.Storage.EffectiveSnapshotParent(), "<unset>"),
				onOff(a.Storage.Zvol), nonEmpty(string(a.Storage.DefaultClass), "none"), nonEmpty(string(a.Storage.ReclaimPolicy), "Delete")))
			row("coredns", a.DNS.CoreDNSEnabled, "upstreams="+strings.Join(a.DNS.Upstreams, ","))
			row("adguard", a.DNS.AdGuardEnabled, fmt.Sprintf("replicas=%d ip=%s rewrites=%d",
				a.DNS.AdGuardReplicas, nonEmpty(a.DNS.AdGuardIP, "auto"), len(a.DNS.Rewrites)))
			return nil
		},
	}
}

func newPlatformBackupsCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "backups", "Configure Velero backups (S3/MinIO/R2/GCP/Azure) and cloud credentials",
		"backups", "Velero backup configuration updated.", func(cmd *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("provider", "provider")
			p.str("bucket", "bucket")
			p.str("region", "region")
			p.str("endpoint", "endpoint")
			p.str("prefix", "prefix")
			p.str("daily-schedule", "dailySchedule")
			p.str("weekly-schedule", "weeklySchedule")
			p.str("daily-ttl", "dailyTTL")
			p.str("weekly-ttl", "weeklyTTL")
			p.list("namespaces", "includedNamespaces")
			if f, _ := cmd.Flags().GetString("credentials-file"); f != "" {
				raw, err := os.ReadFile(f)
				if err != nil {
					return err
				}
				p.m["credentials"] = string(raw)
			}
			p.str("access-key", "accessKey")
			if cmd.Flags().Changed("secret-key") {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: --secret-key is visible in shell history and the process list; prefer BOOTY_BACKUP_SECRET_KEY or --credentials-file")
				p.str("secret-key", "secretKey")
			} else if v := os.Getenv("BOOTY_BACKUP_SECRET_KEY"); v != "" {
				p.m["secretKey"] = v
			}
			if _, ok := p.m["accessKey"]; !ok {
				if v := os.Getenv("BOOTY_BACKUP_ACCESS_KEY"); v != "" {
					p.m["accessKey"] = v
				}
			}
			return nil
		})
	addEnableDisable(cmd, "Velero backups")
	f := cmd.Flags()
	f.String("provider", "", "Backup provider: s3, gcp, azure")
	f.String("bucket", "", "Object storage bucket/container name")
	f.String("region", "", "S3 region (server default us-east-1)")
	f.String("endpoint", "", "S3-compatible endpoint URL (MinIO, R2, B2); empty clears it")
	f.String("prefix", "", "Object prefix inside the bucket; empty clears it")
	f.String("daily-schedule", "", "Cron for the daily-critical backup")
	f.String("weekly-schedule", "", "Cron for the weekly full backup")
	f.String("daily-ttl", "", "Retention of daily backups (e.g. 168h)")
	f.String("weekly-ttl", "", "Retention of weekly backups (e.g. 720h)")
	f.String("namespaces", "", "Comma-separated namespaces for the daily-critical backup; empty clears the list")
	f.String("access-key", "", "S3 access key (or BOOTY_BACKUP_ACCESS_KEY); stored only in Secret velero/cloud-credentials")
	f.String("secret-key", "", "S3 secret key (prefer BOOTY_BACKUP_SECRET_KEY); stored only in Secret velero/cloud-credentials")
	f.String("credentials-file", "", "Path to a raw Velero cloud credentials file (stored in the K8s Secret only)")
	cmd.MarkFlagsMutuallyExclusive("credentials-file", "access-key")
	cmd.MarkFlagsMutuallyExclusive("credentials-file", "secret-key")
	return cmd
}

func newPlatformKuredCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "kured", "Configure Kured automated node reboots",
		"kured", "Kured configuration updated.", func(_ *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("start-time", "startTime")
			p.str("end-time", "endTime")
			p.str("timezone", "timeZone")
			p.str("period", "period")
			p.list("reboot-days", "rebootDays")
			return nil
		})
	addEnableDisable(cmd, "Kured")
	f := cmd.Flags()
	f.String("start-time", "", "Reboot window start (HH:MM)")
	f.String("end-time", "", "Reboot window end (HH:MM)")
	f.String("timezone", "", "IANA time zone (e.g. America/Detroit, UTC)")
	f.String("period", "", "Sentinel poll period (e.g. 15m)")
	f.String("reboot-days", "", "Comma-separated days (mon,...,sun); empty clears the list (every day)")
	return cmd
}

func newPlatformDeschedulerCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "descheduler", "Configure Kubernetes Descheduler pod rebalancing",
		"descheduler", "Descheduler configuration updated.", func(_ *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("schedule", "schedule")
			p.integer("low-pods", "lowNodePodThreshold")
			p.integer("target-pods", "targetPodThreshold")
			return nil
		})
	addEnableDisable(cmd, "Descheduler")
	f := cmd.Flags()
	f.String("schedule", "", "Cron schedule (server default '*/10 * * * *')")
	f.Int("low-pods", 0, "LowNodeUtilization pod percentage threshold (server default 40)")
	f.Int("target-pods", 0, "LowNodeUtilization target pod percentage (server default 65)")
	return cmd
}

func newPlatformSpegelCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "spegel", "Configure Spegel peer-to-peer OCI image mirror (deploys in fleet mode only)",
		"spegel", "Spegel configuration updated.", func(_ *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.list("registries", "mirroredRegistries")
			p.integer("host-port", "hostPort")
			p.integer("node-port", "nodePort")
			return nil
		})
	addEnableDisable(cmd, "Spegel")
	f := cmd.Flags()
	f.String("registries", "", "Comma-separated mirrored registry URLs; empty clears the list")
	f.Int("host-port", 0, "Host registry mirror port (server default 30020)")
	f.Int("node-port", 0, "NodePort for the registry mirror (server default 30021)")
	return cmd
}

func newPlatformStorageCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "storage", "Configure democratic-csi ZFS local storage (StorageClasses, snapshots)",
		"storage", "Storage (democratic-csi) configuration updated.", func(_ *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("parent-dataset", "parentDataset")
			p.str("snapshot-parent-dataset", "snapshotParentDataset")
			p.str("default-class", "defaultClass")
			p.boolean("zvol", "zvol")
			p.str("reclaim-policy", "reclaimPolicy")
			return nil
		})
	addEnableDisable(cmd, "democratic-csi storage")
	f := cmd.Flags()
	f.String("parent-dataset", "", "Parent dataset for volumes (e.g. tank/k8s); datasets go under <parent>/datasets, zvols under <parent>/zvols")
	f.String("snapshot-parent-dataset", "", "Parent dataset for detached snapshots; empty = <parent-dataset>-snapshots")
	f.String("default-class", "", "Default StorageClass: dataset, zvol, or empty for none; a change recreates each class whose default marking changes")
	f.Bool("zvol", false, "Also deploy the zfs-local-zvol driver and zfs-zvol StorageClass (--zvol=false disables)")
	f.String("reclaim-policy", "", "StorageClass reclaimPolicy: Delete or Retain (server default Delete); a change recreates the StorageClasses and applies to new volumes only")
	return cmd
}

func newPlatformDNSCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "dns", "Configure split-horizon CoreDNS and AdGuard Home",
		"dns", "DNS (CoreDNS/AdGuard) configuration updated.", func(cmd *cobra.Command, p *patchBuilder) error {
			p.boolean("coredns", "corednsEnabled")
			p.boolean("adguard", "adguardEnabled")
			p.integer("adguard-replicas", "adguardReplicas")
			p.str("adguard-ip", "adguardIP")
			p.str("adguard-secondary-ip", "adguardSecondaryIP")
			p.list("upstreams", "upstreams")
			if cmd.Flags().Changed("rewrite") {
				raw, _ := cmd.Flags().GetStringArray("rewrite")
				list := make([]map[string]string, 0, len(raw))
				for _, r := range raw {
					if strings.TrimSpace(r) == "" {
						continue // --rewrite "" clears all rewrites
					}
					d, a, ok := strings.Cut(r, "=")
					if !ok || strings.TrimSpace(d) == "" || strings.TrimSpace(a) == "" {
						return fmt.Errorf("invalid --rewrite %q: expected domain=ip", r)
					}
					list = append(list, map[string]string{"domain": strings.TrimSpace(d), "answer": strings.TrimSpace(a)})
				}
				p.m["rewrites"] = list
			}
			return nil
		})
	f := cmd.Flags()
	f.Bool("coredns", false, "Booty-managed split-horizon CoreDNS Corefile (--coredns=false disables)")
	f.Bool("adguard", false, "AdGuard Home (--adguard=false disables)")
	f.Int("adguard-replicas", 0, "AdGuard Home replica count, 1-5 (2+ enables HA + adguardhome-sync)")
	f.String("adguard-ip", "", "Static MetalLB IP for primary AdGuard DNS, not the pool's first address (the ingress VIP); empty = auto")
	f.String("adguard-secondary-ip", "", "Static MetalLB IP for secondary AdGuard DNS, not the pool's first address (the ingress VIP); empty = auto")
	f.String("upstreams", "", "Comma-separated fallback DNS servers (e.g. 1.1.1.1,9.9.9.9)")
	f.StringArray("rewrite", nil, "DNS rewrite as domain=ip (repeatable). Replaces the whole list; --rewrite \"\" clears it")
	return cmd
}

func newPlatformDexCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "dex", "Configure the bundled Dex OIDC provider for Booty login",
		"dex", "Dex configuration updated.", func(cmd *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("issuer", "issuer")
			p.str("booty-url", "bootyURL")
			p.str("admin-email", "adminEmail")
			p.str("admin-password-hash", "adminPasswordHash")
			if v := strings.TrimSpace(os.Getenv("BOOTY_OIDC_CLIENT_SECRET")); v != "" {
				p.m["clientSecret"] = v
			}
			if v := strings.TrimSpace(os.Getenv("BOOTY_DEX_CONNECTOR_SECRET")); v != "" {
				p.m["connectorSecret"] = v
			}
			return nil
		})
	addEnableDisable(cmd, "Dex")
	f := cmd.Flags()
	f.String("issuer", "", "Dex external URL (default https://dex.<domain>); set --oidcIssuer to it")
	f.String("booty-url", "", "Booty external URL (redirect <url>/auth/callback)")
	f.String("admin-email", "", "Static admin user's email")
	f.String("admin-password-hash", "", "bcrypt hash of the static admin's password (htpasswd -nbBC 10 '' pw | cut -d: -f2)")
	cmd.Long = "Secrets are read from BOOTY_OIDC_CLIENT_SECRET (Booty web client) and BOOTY_DEX_CONNECTOR_SECRET (upstream connector) and stored only in Secrets in the dex namespace. Configure connectors with POST /platform/config. Under OIDC the admin email, the password hash, the connector and the secrets need the admin role. bootyctl sends a secret whenever its variable is set, so an operator must unset both variables or get 403."
	return cmd
}

func newPlatformFleetCmd(opts *cliOptions) *cobra.Command {
	cmd := addonCommand(opts, "fleet", "Configure the Flight Control (flightctl) device management addon",
		"fleet", "Flight Control configuration updated.", func(_ *cobra.Command, p *patchBuilder) error {
			p.enableDisable()
			p.str("domain", "domain")
			p.str("issuer", "issuer")
			p.str("client-id", "clientID")
			p.str("client-secret", "clientSecret")
			p.str("db-size", "dbStorageSize")
			p.str("storage-class", "storageClass")
			p.boolean("telemetry", "telemetry")
			if f := p.flags; f.Changed("image-checks") || f.Changed("image-severity") || f.Changed("image-public-key") || f.Changed("image-keyless-identity") || f.Changed("image-keyless-issuer") || f.Changed("image-ignore-unfixed") {
				ic, err := imageChecksPatch(f)
				if err != nil {
					return err
				}
				p.m["imageChecks"] = ic
			}
			return nil
		})
	addEnableDisable(cmd, "Flight Control")
	f := cmd.Flags()
	f.String("domain", "", "Base domain for api.<domain> and agent-api.<domain> (default fleet.<platform domain>)")
	f.String("issuer", "", "OIDC issuer flightctl trusts (default: the bundled Dex)")
	f.String("client-id", "", "OIDC client ID flightctl accepts (default flightctl)")
	f.String("client-secret", "", "Secret of that client at an external IdP (generated for the bundled Dex)")
	f.String("db-size", "", "PostgreSQL volume size (default 10Gi)")
	f.String("storage-class", "", "StorageClass for the PostgreSQL volume (default: cluster default)")
	f.Bool("telemetry", false, "Workstation telemetry: OTel collector + telemetry.<domain> route (needs monitoring: prometheus)")
	f.Bool("image-checks", false, "Scan OS images (Trivy + Cosign) before fleet rollouts; image-check flags replace the whole policy")
	f.String("image-severity", "", "Block on findings at or above LOW|MEDIUM|HIGH|CRITICAL, or NONE (default CRITICAL)")
	f.Bool("image-ignore-unfixed", false, "Ignore vulnerabilities without a fix")
	f.StringArray("image-public-key", nil, "Cosign public key PEM file allowed to sign images (repeatable)")
	f.String("image-keyless-identity", "", "Keyless signer identity regexp (with --image-keyless-issuer)")
	f.String("image-keyless-issuer", "", "Keyless signer OIDC issuer URL")
	return cmd
}

func imageChecksPatch(f *pflag.FlagSet) (map[string]any, error) {
	on, _ := f.GetBool("image-checks")
	sev, _ := f.GetString("image-severity")
	unfixed, _ := f.GetBool("image-ignore-unfixed")
	files, _ := f.GetStringArray("image-public-key")
	id, _ := f.GetString("image-keyless-identity")
	iss, _ := f.GetString("image-keyless-issuer")
	keys := []string{}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		keys = append(keys, string(b))
	}
	if !f.Changed("image-checks") {
		on = true
	}
	return map[string]any{"enabled": on, "severityThreshold": sev, "ignoreUnfixed": unfixed, "publicKeys": keys,
		"keylessIdentity": id, "keylessIssuer": iss}, nil
}
