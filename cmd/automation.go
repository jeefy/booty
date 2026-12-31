package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/renovate"
	"github.com/spf13/cobra"
)

func init() {
	var (
		giteaURL       string
		giteaToken     string
		repo           string
		bootyNotifyURL string
		soakOnly       bool
	)
	prGateCmd := &cobra.Command{
		Use:   "pr-gate",
		Short: "Evaluate open Renovate PRs for soak periods, hold labels, and stalled automerge",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if giteaURL == "" {
				giteaURL = envOr("GITEA_URL", platform.DefaultGiteaInternalURL)
			}
			if giteaToken == "" {
				giteaToken = os.Getenv("GITEA_TOKEN")
			}
			if repo == "" {
				repo = envOr("GITEA_REPO", envOr("REPO", platform.DefaultGiteaRepo))
			}
			if bootyNotifyURL == "" {
				bootyNotifyURL = os.Getenv("BOOTY_NOTIFY_URL")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			res, err := renovate.RunPRGate(ctx, renovate.PRGateConfig{
				GiteaURL:       giteaURL,
				GiteaToken:     giteaToken,
				Repo:           repo,
				BootyNotifyURL: bootyNotifyURL,
				NotifyToken:    os.Getenv("BOOTY_NOTIFY_TOKEN"),
				SoakOnly:       soakOnly,
			})
			if err != nil {
				return err
			}
			fmt.Printf("pr-gate evaluated=%d soak_ready=%d soak_pending=%d flagged=%d stalled=%d alerts=%d\n",
				res.Evaluated, len(res.SoakReady), len(res.SoakPending), len(res.Flagged), len(res.Stalled), res.AlertsSent)
			for _, e := range res.Errors {
				fmt.Fprintln(os.Stderr, "pr-gate error:", e)
			}
			if len(res.Errors) > 0 {
				// Non-zero exit surfaces in the CronJob-failure alert.
				return fmt.Errorf("pr-gate finished with %d error(s)", len(res.Errors))
			}
			return nil
		},
	}
	prGateCmd.Flags().StringVar(&giteaURL, "gitea-url", "", "Gitea base URL (defaults to $GITEA_URL)")
	prGateCmd.Flags().StringVar(&giteaToken, "gitea-token", "", "Gitea API token (defaults to $GITEA_TOKEN)")
	prGateCmd.Flags().StringVar(&repo, "repo", "", "Gitea owner/repo (defaults to $REPO)")
	prGateCmd.Flags().StringVar(&bootyNotifyURL, "notify-url", "", "Booty alert notification URL (defaults to $BOOTY_NOTIFY_URL)")
	prGateCmd.Flags().BoolVar(&soakOnly, "soak-only", false, "Only evaluate and update pr-gate/soak commit statuses")
	Cmd.AddCommand(prGateCmd)

	var (
		wdGiteaURL    string
		wdGiteaToken  string
		wdRepo        string
		wdBootyURL    string
		wdPromURL     string
		wdNoRevertRaw string
	)
	watchdogCmd := &cobra.Command{
		Use:   "deploy-watchdog",
		Short: "Auto-revert recent Renovate commits that leave an Argo CD application degraded",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if wdGiteaURL == "" {
				wdGiteaURL = envOr("GITEA_URL", platform.DefaultGiteaInternalURL)
			}
			if wdGiteaToken == "" {
				wdGiteaToken = os.Getenv("GITEA_TOKEN")
			}
			if wdRepo == "" {
				wdRepo = envOr("GITEA_REPO", envOr("REPO", platform.DefaultGiteaRepo))
			}
			if wdBootyURL == "" {
				wdBootyURL = os.Getenv("BOOTY_URL")
			}
			if wdPromURL == "" {
				wdPromURL = os.Getenv("PROMETHEUS_URL")
			}
			if wdNoRevertRaw == "" {
				wdNoRevertRaw = os.Getenv("NO_AUTO_REVERT")
			}
			noRevert := map[string]bool{}
			for _, part := range strings.Split(wdNoRevertRaw, ",") {
				if s := strings.TrimSpace(part); s != "" {
					noRevert[s] = true
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Minute)
			defer cancel()
			res, err := renovate.RunDeployWatchdog(ctx, renovate.WatchdogConfig{
				GiteaURL:      wdGiteaURL,
				GiteaToken:    wdGiteaToken,
				Repo:          wdRepo,
				BootyURL:      wdBootyURL,
				NotifyToken:   os.Getenv("BOOTY_NOTIFY_TOKEN"),
				PrometheusURL: wdPromURL,
				NoAutoRevert:  noRevert,
			})
			if err != nil {
				return err
			}
			fmt.Printf("deploy-watchdog checked=%d degraded=%d history_failed=%d reverted=%d closed_prs=%d skipped=%q\n",
				res.CheckedApps, len(res.DegradedApps), len(res.HistoryFailed), len(res.RevertedCommits), len(res.ClosedFollowupPRs), res.SkippedReason)
			return nil
		},
	}
	watchdogCmd.Flags().StringVar(&wdGiteaURL, "gitea-url", "", "Gitea base URL (defaults to $GITEA_URL)")
	watchdogCmd.Flags().StringVar(&wdGiteaToken, "gitea-token", "", "Gitea API token (defaults to $GITEA_TOKEN)")
	watchdogCmd.Flags().StringVar(&wdRepo, "repo", "", "Gitea owner/repo (defaults to $REPO)")
	watchdogCmd.Flags().StringVar(&wdBootyURL, "booty-url", "", "Booty base URL (defaults to $BOOTY_URL)")
	watchdogCmd.Flags().StringVar(&wdPromURL, "prometheus-url", "", "Prometheus base URL (defaults to $PROMETHEUS_URL)")
	watchdogCmd.Flags().StringVar(&wdNoRevertRaw, "no-auto-revert", "", "Comma-separated app names excluded from auto-revert")
	Cmd.AddCommand(watchdogCmd)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
