// Package renovate implements Booty's built-in GitOps PR gatekeeper
// (`booty pr-gate`) and automated deployment rollback watchdog
// (`booty deploy-watchdog`), faithfully ported from homelab/renovate/*.yaml.
package renovate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/gitea"
)

const (
	FlagLabel   = "pr-gate/flagged"
	SoakContext = "pr-gate/soak"
	// HoldContext is posted on every evaluated PR head: "failure" while the
	// PR is held for manual review, "success" otherwise. Renovate is rendered
	// with ignoreTests=false, so a failing hold status blocks its automerge.
	HoldContext            = "pr-gate/hold"
	SoakDays               = 3
	SoakRestartingAfterDay = 14
	ExemptAfterDays        = 5
	StalledAfterDays       = 2
)

var defaultHoldLabels = map[string]bool{
	"major":                  true,
	"needs-plan":             true,
	"dns":                    true,
	"one-instance-at-a-time": true,
}

// PRGateConfig configures one execution of the Renovate PR gatekeeper.
type PRGateConfig struct {
	GiteaURL       string
	GiteaToken     string
	Repo           string
	BootyNotifyURL string // e.g. http://192.168.50.10:8080/alerts/notify
	// NotifyToken is the bearer token /alerts/notify requires.
	NotifyToken string
	SoakOnly    bool
	Now         func() time.Time
	HTTPClient  *http.Client
}

// PRGateResult summarizes actions taken by RunPRGate.
type PRGateResult struct {
	Evaluated   int
	SoakPending []int64
	SoakReady   []int64
	Flagged     []int64
	Stalled     []int64
	AlertsSent  int
	Errors      []string
}

// NotifyAlert is the JSON payload posted to Booty's /alerts/notify endpoint.
type NotifyAlert struct {
	Name        string            `json:"name"`
	Severity    string            `json:"severity"` // info, warning, critical
	State       string            `json:"state"`    // firing, resolved
	Summary     string            `json:"summary"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	URL         string            `json:"url,omitempty"`
}

var tableSeparatorRe = regexp.MustCompile(`^\|?\s*:?-{3,}`)

func splitTableRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

// ParseUpdateType parses the "Update" column of Renovate's markdown PR
// table(s). The column is located by its header, since Renovate omits the
// "Type" column for some managers (argocd, helm-values). In grouped PRs
// containing multiple rows, "major" takes precedence over "minor", which
// takes precedence over "patch"/"digest".
func ParseUpdateType(body string) string {
	rank := map[string]int{
		"major":  4,
		"minor":  3,
		"patch":  2,
		"digest": 1,
	}
	best := ""
	bestRank := 0
	updateCol := -1
	lines := strings.Split(body, "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "|") {
			updateCol = -1
			continue
		}
		// Header row: followed by a |---| separator.
		if i+1 < len(lines) && tableSeparatorRe.MatchString(strings.TrimSpace(lines[i+1])) {
			updateCol = -1
			for j, c := range splitTableRow(line) {
				if strings.EqualFold(c, "update") {
					updateCol = j
				}
			}
			continue
		}
		if updateCol < 0 || tableSeparatorRe.MatchString(line) {
			continue
		}
		cells := splitTableRow(line)
		if updateCol >= len(cells) {
			continue
		}
		val := strings.ToLower(strings.Trim(cells[updateCol], "`* "))
		if r := rank[val]; r > bestRank {
			bestRank = r
			best = val
		}
	}
	return best
}

// IsSoakPR returns true when a Renovate PR requires the 3-day soak check.
func IsSoakPR(pr gitea.PullRequest) bool {
	if strings.Contains(pr.Body, SoakContext) {
		return true
	}
	for _, l := range pr.Labels {
		if strings.EqualFold(l.Name, "soak") || strings.EqualFold(l.Name, SoakContext) {
			return true
		}
	}
	return false
}

// RunPRGate inspects open PRs in cfg.Repo, posts soak commit statuses,
// flags held PRs once with pr-gate/flagged + comment + Booty alert, and
// alerts when automerge-eligible PRs stall beyond StalledAfterDays.
func RunPRGate(ctx context.Context, cfg PRGateConfig) (PRGateResult, error) {
	var res PRGateResult
	if cfg.GiteaURL == "" || cfg.Repo == "" {
		return res, fmt.Errorf("pr-gate: GiteaURL and Repo are required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	gc := gitea.New(cfg.GiteaURL, cfg.GiteaToken)
	if cfg.HTTPClient != nil {
		gc.HTTPClient = cfg.HTTPClient
	}

	prs, err := gc.ListPullRequests(ctx, cfg.Repo, "open", 0)
	if err != nil {
		return res, fmt.Errorf("listing open PRs: %w", err)
	}
	res.Evaluated = len(prs)

	var flagLabelID int64
	ensureFlagLabelID := func() (int64, error) {
		if flagLabelID > 0 {
			return flagLabelID, nil
		}
		id, err := gc.EnsureLabel(ctx, cfg.Repo, FlagLabel, "#f59e0b", "Flagged by Booty PR gate")
		if err != nil {
			return 0, err
		}
		flagLabelID = id
		return id, nil
	}
	recordErr := func(format string, args ...any) {
		res.Errors = append(res.Errors, fmt.Sprintf(format, args...))
	}
	if !cfg.SoakOnly {
		// Renovate only applies labels that already exist in Gitea, so the
		// hold labels must be created before its packageRules can use them.
		holdNames := make([]string, 0, len(defaultHoldLabels))
		for l := range defaultHoldLabels {
			holdNames = append(holdNames, l)
		}
		sort.Strings(holdNames)
		for _, l := range holdNames {
			if _, err := gc.EnsureLabel(ctx, cfg.Repo, l, "#dc2626", "Booty PR gate: hold for manual review"); err != nil {
				recordErr("ensuring label %s: %v", l, err)
			}
		}
	}

	for _, pr := range prs {
		labelSet := make(map[string]bool, len(pr.Labels))
		for _, l := range pr.Labels {
			labelSet[l.Name] = true
		}

		createdAt := parseGiteaTime(pr.CreatedAt)
		updatedAt := parseGiteaTime(pr.UpdatedAt)

		// 1. Soak status handling (runs in both --soak-only and full mode).
		if IsSoakPR(pr) && pr.Head.SHA != "" {
			var headTime time.Time
			if commit, err := gc.GetCommit(ctx, cfg.Repo, pr.Head.SHA); err == nil && commit != nil {
				headTime = parseGiteaTime(commit.Commit.Committer.Date)
				if headTime.IsZero() {
					headTime = parseGiteaTime(commit.Commit.Author.Date)
				}
			}
			if headTime.IsZero() {
				headTime = updatedAt
			}
			if headTime.IsZero() {
				headTime = createdAt
			}
			ageDays := now.Sub(headTime).Hours() / 24.0
			prAgeDays := now.Sub(createdAt).Hours() / 24.0

			if ageDays >= SoakDays {
				desc := fmt.Sprintf("Soak complete (%.1fd >= %dd)", ageDays, SoakDays)
				if err := gc.PostCommitStatus(ctx, cfg.Repo, pr.Head.SHA, "success", SoakContext, desc); err != nil {
					recordErr("posting soak success on PR #%d: %v", pr.Number, err)
				}
				res.SoakReady = append(res.SoakReady, pr.Number)
			} else {
				desc := fmt.Sprintf("Soaking (%.1fd / %dd)", ageDays, SoakDays)
				if err := gc.PostCommitStatus(ctx, cfg.Repo, pr.Head.SHA, "pending", SoakContext, desc); err != nil {
					recordErr("posting soak pending on PR #%d: %v", pr.Number, err)
				}
				res.SoakPending = append(res.SoakPending, pr.Number)
				if !cfg.SoakOnly && prAgeDays >= SoakRestartingAfterDay {
					if err := sendNotification(ctx, cfg.HTTPClient, cfg.BootyNotifyURL, cfg.NotifyToken, NotifyAlert{
						Name:        "RenovateSoakRestarting",
						Severity:    "warning",
						State:       "firing",
						Summary:     fmt.Sprintf("PR #%d soak has been resetting for %.0f days", pr.Number, prAgeDays),
						Description: pr.Title,
						Labels:      map[string]string{"pr": fmt.Sprintf("%d", pr.Number), "repo": cfg.Repo},
						URL:         pr.HTMLURL,
					}); err == nil {
						res.AlertsSent++
					}
				}
			}
		}

		if cfg.SoakOnly {
			continue
		}

		// 2. Hold reasons: hold labels or major update detected in PR body.
		var reasons []string
		for l := range labelSet {
			if defaultHoldLabels[l] {
				reasons = append(reasons, l)
			}
		}
		if ParseUpdateType(pr.Body) == "major" && !labelSet["major"] {
			reasons = append(reasons, "major")
		}
		sort.Strings(reasons)

		prAgeDays := now.Sub(createdAt).Hours() / 24.0
		if pr.Head.SHA != "" {
			state, desc := "success", "No hold reasons"
			if len(reasons) > 0 {
				state, desc = "failure", "Held for manual review: "+strings.Join(reasons, ", ")
			}
			if err := gc.PostCommitStatus(ctx, cfg.Repo, pr.Head.SHA, state, HoldContext, desc); err != nil {
				recordErr("posting hold status on PR #%d: %v", pr.Number, err)
			}
		}
		if len(reasons) > 0 {
			if !labelSet[FlagLabel] {
				// Label first: it is the dedupe marker, so only comment and
				// alert once it is applied (otherwise every run re-comments).
				id, err := ensureFlagLabelID()
				if err == nil {
					err = gc.AddLabels(ctx, cfg.Repo, pr.Number, []int64{id})
				}
				if err != nil {
					recordErr("labelling held PR #%d: %v", pr.Number, err)
					continue
				}
				comment := fmt.Sprintf(
					"### PR Gate: Manual Review Required\n\nHeld due to: `%s`.\n\nReview changes and merge manually when ready.",
					strings.Join(reasons, "`, `"),
				)
				_ = gc.Comment(ctx, cfg.Repo, pr.Number, comment)
				res.Flagged = append(res.Flagged, pr.Number)
				if err := sendNotification(ctx, cfg.HTTPClient, cfg.BootyNotifyURL, cfg.NotifyToken, NotifyAlert{
					Name:        "RenovatePRHeld",
					Severity:    "info",
					State:       "firing",
					Summary:     fmt.Sprintf("PR #%d requires review (%s): %s", pr.Number, strings.Join(reasons, ", "), pr.Title),
					Description: fmt.Sprintf("Held labels/triggers: %s", strings.Join(reasons, ", ")),
					Labels:      map[string]string{"pr": fmt.Sprintf("%d", pr.Number), "repo": cfg.Repo},
					URL:         pr.HTMLURL,
				}); err == nil {
					res.AlertsSent++
				}
			}
			continue
		}

		// 3. Automerge-eligible PR stalled beyond StalledAfterDays (and not
		// waiting on an active soak window < SoakDays).
		if !createdAt.IsZero() && prAgeDays >= StalledAfterDays && prAgeDays < ExemptAfterDays && !IsSoakPR(pr) {
			res.Stalled = append(res.Stalled, pr.Number)
			if err := sendNotification(ctx, cfg.HTTPClient, cfg.BootyNotifyURL, cfg.NotifyToken, NotifyAlert{
				Name:        "RenovateAutomergeStalled",
				Severity:    "warning",
				State:       "firing",
				Summary:     fmt.Sprintf("Automerge PR #%d stalled for %.1f days: %s", pr.Number, prAgeDays, pr.Title),
				Description: "Eligible for automerge but still open; check CI/soak or merge conflicts.",
				Labels:      map[string]string{"pr": fmt.Sprintf("%d", pr.Number), "repo": cfg.Repo},
				URL:         pr.HTMLURL,
			}); err == nil {
				res.AlertsSent++
			}
		}
	}

	return res, nil
}

func parseGiteaTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func sendNotification(ctx context.Context, client *http.Client, endpoint, token string, alert NotifyAlert) error {
	if strings.TrimSpace(endpoint) == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	raw, err := json.Marshal(alert)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("notify returned HTTP %d", resp.StatusCode)
	}
	return nil
}
