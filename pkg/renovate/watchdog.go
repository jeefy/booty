package renovate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/gitea"
)

const (
	WatchdogMinCommitAge  = 5 * time.Minute
	WatchdogMaxCommitAge  = 6 * time.Hour
	WatchdogSustained     = 14 * time.Minute
	WatchdogCooldown      = 24 * time.Hour
	WatchdogMaxDegraded   = 3
	WatchdogMaxFiles      = 10
	AutoRevertedLabel     = "auto-reverted"
	DefaultRenovateAuthor = "Renovate Bot"
)

var defaultNoAutoRevert = map[string]bool{
	"argocd":         true,
	"gitea":          true,
	"envoy-gateway":  true,
	"cert-manager":   true,
	"metallb":        true,
	"monitoring":     true,
	"cloudnative-pg": true,
	"renovate":       true,
	"velero":         true,
	"adguard":        true,
	"coredns":        true,
}

// AppHealthSample represents one historical health observation of an Argo CD
// Application (returned by either Prometheus or Booty's lite monitor).
type AppHealthSample struct {
	Timestamp time.Time `json:"timestamp"`
	Status    string    `json:"status"` // Healthy, Degraded, Progressing, Missing, Suspended, Unknown
}

// AppHealthSnapshot is the current status of an Argo CD Application.
type AppHealthSnapshot struct {
	Name   string `json:"name"`
	Health string `json:"health"`
	Sync   string `json:"sync"`
}

// HealthBackend abstracts Prometheus vs Booty's lite monitor ring buffer so
// deploy-watchdog works identically in both monitoring profiles.
type HealthBackend interface {
	ListApps(ctx context.Context) ([]AppHealthSnapshot, error)
	AppHistory(ctx context.Context, app string, window time.Duration) ([]AppHealthSample, error)
}

// WatchdogConfig configures one execution of `booty deploy-watchdog`.
type WatchdogConfig struct {
	GiteaURL       string
	GiteaToken     string
	Repo           string
	BootyURL       string // used for /alerts/notify and lite /monitor/apps/{name}/history
	NotifyToken    string // bearer token for /alerts/notify
	PrometheusURL  string // when non-empty, Prometheus is queried instead of Booty lite monitor
	Backend        HealthBackend
	RenovateAuthor string
	NoAutoRevert   map[string]bool
	Now            func() time.Time
	HTTPClient     *http.Client
}

// WatchdogResult summarizes one watchdog pass.
type WatchdogResult struct {
	CheckedApps       int
	DegradedApps      []string
	RevertedCommits   []string
	SkippedReason     string
	ClosedFollowupPRs []int64
	// HistoryFailed lists the apps whose health history could not be read;
	// they were not reverted.
	HistoryFailed []string
}

var prNumberRe = regexp.MustCompile(`\(#(\d+)\)`)

// RunDeployWatchdog inspects Argo CD Application health via either Prometheus
// or Booty's lite monitor history. If an app has been continuously Degraded
// for >= 14 minutes following a recent Renovate commit (5m–6h old, <= 10 files,
// not in NoAutoRevert, not in 24h cooldown, and <= 3 total cluster degraded
// apps), it reverts the commit in Gitea, comments/labels the PR, notifies
// Booty's alert bus, and closes any open Renovate PR re-proposing that version.
func RunDeployWatchdog(ctx context.Context, cfg WatchdogConfig) (WatchdogResult, error) {
	var res WatchdogResult
	if cfg.GiteaURL == "" || cfg.Repo == "" {
		return res, fmt.Errorf("deploy-watchdog: GiteaURL and Repo are required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	author := cfg.RenovateAuthor
	if author == "" {
		author = DefaultRenovateAuthor
	}
	noRevert := make(map[string]bool, len(defaultNoAutoRevert)+len(cfg.NoAutoRevert))
	for k, v := range defaultNoAutoRevert {
		noRevert[k] = v
	}
	for k, v := range cfg.NoAutoRevert {
		noRevert[k] = v
	}

	backend := cfg.Backend
	if backend == nil {
		if strings.TrimSpace(cfg.PrometheusURL) != "" {
			backend = &PrometheusBackend{BaseURL: cfg.PrometheusURL, HTTPClient: cfg.HTTPClient}
		} else if strings.TrimSpace(cfg.BootyURL) != "" {
			backend = &BootyLiteBackend{BaseURL: cfg.BootyURL, Token: cfg.NotifyToken, HTTPClient: cfg.HTTPClient}
		} else {
			return res, fmt.Errorf("deploy-watchdog: either PrometheusURL or BootyURL must be set")
		}
	}

	apps, err := backend.ListApps(ctx)
	if err != nil {
		return res, fmt.Errorf("listing app health: %w", err)
	}
	res.CheckedApps = len(apps)

	for _, a := range apps {
		if strings.EqualFold(a.Health, "Degraded") {
			res.DegradedApps = append(res.DegradedApps, a.Name)
		}
	}
	if len(res.DegradedApps) == 0 {
		return res, nil
	}
	if len(res.DegradedApps) > WatchdogMaxDegraded {
		res.SkippedReason = fmt.Sprintf("cluster-wide degradation (%d > %d apps)", len(res.DegradedApps), WatchdogMaxDegraded)
		return res, nil
	}

	gc := gitea.New(cfg.GiteaURL, cfg.GiteaToken)
	if cfg.HTTPClient != nil {
		gc.HTTPClient = cfg.HTTPClient
	}

	commits, err := gc.ListCommits(ctx, cfg.Repo, "main", 50)
	if err != nil {
		return res, fmt.Errorf("listing commits: %w", err)
	}
	openPRs, _ := gc.ListPullRequests(ctx, cfg.Repo, "open", 0)

	for _, appName := range res.DegradedApps {
		if noRevert[appName] {
			continue
		}
		samples, err := backend.AppHistory(ctx, appName, WatchdogSustained+2*time.Minute)
		if err != nil {
			slog.Warn("deploy-watchdog: reading app health history failed; not reverting", "app", appName, "error", err)
			res.HistoryFailed = append(res.HistoryFailed, appName)
			continue
		}
		if !isSustainedDegraded(samples, now, WatchdogSustained) {
			continue
		}
		if hasRecentRevert(commits, appName, now, WatchdogCooldown) {
			continue
		}

		// Find the newest Renovate commit within [5m, 6h] touching this app.
		target, detail := findCandidateCommit(ctx, gc, cfg.Repo, commits, appName, author, now)
		if target == nil || detail == nil {
			continue
		}
		if len(detail.Files) == 0 || len(detail.Files) > WatchdogMaxFiles {
			continue
		}
		if len(detail.Parents) == 0 {
			continue
		}
		parentSHA := detail.Parents[0].SHA

		// Reconstruct reverse FileChanges against parentSHA.
		var ops []gitea.FileChange
		lookupFailed := false
		for _, f := range detail.Files {
			curFile, curErr := gc.GetFile(ctx, cfg.Repo, f.Filename, "main")
			if curErr != nil && !errors.Is(curErr, gitea.ErrNotFound) {
				lookupFailed = true
				break
			}
			// Only revert when main still holds exactly what the target
			// commit wrote: a later commit to the same file would otherwise be
			// silently undone, since the parent's content is written on top.
			targetFile, targetErr := gc.GetFile(ctx, cfg.Repo, f.Filename, target.SHA)
			if targetErr != nil && !errors.Is(targetErr, gitea.ErrNotFound) {
				lookupFailed = true
				break
			}
			if (curErr == nil) != (targetErr == nil) || (curErr == nil && curFile.Content != targetFile.Content) {
				lookupFailed = true
				break
			}
			parentFile, parentErr := gc.GetFile(ctx, cfg.Repo, f.Filename, parentSHA)
			if parentErr != nil && !errors.Is(parentErr, gitea.ErrNotFound) {
				lookupFailed = true
				break
			}
			switch {
			case parentErr == nil:
				if curErr == nil {
					ops = append(ops, gitea.FileChange{
						Operation: "update",
						Path:      f.Filename,
						SHA:       curFile.SHA,
						Content:   parentFile.Content,
					})
				} else {
					ops = append(ops, gitea.FileChange{
						Operation: "create",
						Path:      f.Filename,
						Content:   parentFile.Content,
					})
				}
			case curErr == nil:
				ops = append(ops, gitea.FileChange{
					Operation: "delete",
					Path:      f.Filename,
					SHA:       curFile.SHA,
				})
			}
		}
		if lookupFailed || len(ops) == 0 {
			continue
		}

		shortSHA := target.SHA
		if len(shortSHA) > 8 {
			shortSHA = shortSHA[:8]
		}
		msg := fmt.Sprintf("revert(%s): auto-revert %s after sustained degradation\n\nReverts commit %s (%s).",
			appName, shortSHA, target.SHA, firstLine(target.Commit.Message))
		if _, err := gc.ChangeFiles(ctx, cfg.Repo, "main", msg, gitea.Author{
			Name:  "booty-watchdog",
			Email: "watchdog@homelab.local",
		}, ops); err != nil {
			return res, fmt.Errorf("reverting %s for app %s: %w", shortSHA, appName, err)
		}
		res.RevertedCommits = append(res.RevertedCommits, target.SHA)

		// Comment & label the originating merged PR if referenced in commit message.
		if m := prNumberRe.FindStringSubmatch(target.Commit.Message); len(m) == 2 {
			var prNum int64
			_, _ = fmt.Sscanf(m[1], "%d", &prNum)
			if prNum > 0 {
				_ = gc.Comment(ctx, cfg.Repo, prNum, fmt.Sprintf(
					"Auto-reverted commit `%s` because Argo CD application `%s` remained `Degraded` for over %s.",
					shortSHA, appName, WatchdogSustained,
				))
				if l, err := gc.EnsureLabel(ctx, cfg.Repo, AutoRevertedLabel, "#ef4444", "Auto-reverted by Booty deploy watchdog"); err == nil {
					_ = gc.AddLabels(ctx, cfg.Repo, prNum, []int64{l})
				}
			}
		}

		// Close any open Renovate PR re-proposing the exact reverted title.
		revertedSubject := stripPRNumber(firstLine(target.Commit.Message))
		for _, pr := range openPRs {
			if revertedSubject != "" && strings.EqualFold(strings.TrimSpace(pr.Title), revertedSubject) {
				_ = gc.Comment(ctx, cfg.Repo, pr.Number, fmt.Sprintf(
					"Closing automatically: this update matches `%s` which was auto-reverted due to sustained `%s` degradation.",
					shortSHA, appName,
				))
				if err := gc.ClosePR(ctx, cfg.Repo, pr.Number); err == nil {
					res.ClosedFollowupPRs = append(res.ClosedFollowupPRs, pr.Number)
				}
			}
		}

		// Send Booty notification.
		notifyURL := ""
		if cfg.BootyURL != "" {
			notifyURL = strings.TrimRight(cfg.BootyURL, "/") + "/alerts/notify"
		}
		_ = sendNotification(ctx, cfg.HTTPClient, notifyURL, cfg.NotifyToken, NotifyAlert{
			Name:        "DeployWatchdogAutoRevert",
			Severity:    "critical",
			State:       "firing",
			Summary:     fmt.Sprintf("Auto-reverted %s (%s) after sustained degradation", appName, shortSHA),
			Description: firstLine(target.Commit.Message),
			Labels:      map[string]string{"app": appName, "commit": shortSHA, "repo": cfg.Repo},
		})
	}

	return res, nil
}

func isSustainedDegraded(samples []AppHealthSample, now time.Time, minDuration time.Duration) bool {
	if len(samples) < 2 {
		return false
	}
	sorted := make([]AppHealthSample, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Timestamp.Before(sorted[j].Timestamp)
	})
	latest := sorted[len(sorted)-1]
	if !strings.EqualFold(latest.Status, "Degraded") {
		return false
	}
	if !now.IsZero() && now.Sub(latest.Timestamp) > 5*time.Minute {
		return false
	}
	streakStart := latest.Timestamp
	for i := len(sorted) - 2; i >= 0; i-- {
		if !strings.EqualFold(sorted[i].Status, "Degraded") {
			break
		}
		streakStart = sorted[i].Timestamp
	}
	return latest.Timestamp.Sub(streakStart) >= minDuration
}

func hasRecentRevert(commits []gitea.CommitInfo, appName string, now time.Time, cooldown time.Duration) bool {
	prefix := fmt.Sprintf("revert(%s):", strings.ToLower(appName))
	for _, c := range commits {
		ts := parseGiteaTime(c.Commit.Committer.Date)
		if ts.IsZero() {
			ts = parseGiteaTime(c.Commit.Author.Date)
		}
		if !ts.IsZero() && now.Sub(ts) > cooldown {
			continue
		}
		msg := strings.ToLower(firstLine(c.Commit.Message))
		if strings.HasPrefix(msg, prefix) || (strings.HasPrefix(msg, "revert") && strings.Contains(msg, strings.ToLower(appName))) {
			return true
		}
	}
	return false
}

func findCandidateCommit(
	ctx context.Context,
	gc *gitea.Client,
	repo string,
	commits []gitea.CommitInfo,
	appName, author string,
	now time.Time,
) (*gitea.CommitInfo, *gitea.CommitInfo) {
	for i := range commits {
		c := commits[i]
		ts := parseGiteaTime(c.Commit.Committer.Date)
		if ts.IsZero() {
			ts = parseGiteaTime(c.Commit.Author.Date)
		}
		if ts.IsZero() {
			continue
		}
		age := now.Sub(ts)
		if age < WatchdogMinCommitAge || age > WatchdogMaxCommitAge {
			continue
		}
		if name := c.Commit.Author.Name; !strings.EqualFold(name, author) && !strings.EqualFold(name, "renovate") && !strings.EqualFold(name, "renovate[bot]") {
			continue
		}
		detail, err := gc.GetCommit(ctx, repo, c.SHA)
		if err != nil {
			continue
		}
		if commitTouchesApp(detail, appName) {
			return &commits[i], detail
		}
	}
	return nil, nil
}

func commitTouchesApp(detail *gitea.CommitInfo, appName string) bool {
	for _, f := range detail.Files {
		p := path.Clean(f.Filename)
		if strings.HasPrefix(p, appName+"/") ||
			strings.HasPrefix(p, "apps/"+appName+"/") ||
			p == "argocd-apps/"+appName+".yaml" {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func stripPRNumber(s string) string {
	return strings.TrimSpace(prNumberRe.ReplaceAllString(s, ""))
}

// BootyLiteBackend queries Booty's built-in lightweight monitor endpoints.
type BootyLiteBackend struct {
	BaseURL    string
	Token      string // notify token (history needs it)
	HTTPClient *http.Client
}

func (b *BootyLiteBackend) client() *http.Client {
	if b.HTTPClient != nil {
		return b.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (b *BootyLiteBackend) ListApps(ctx context.Context) ([]AppHealthSnapshot, error) {
	u := strings.TrimRight(b.BaseURL, "/") + "/monitor/apps"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("monitor /monitor/apps returned %d", resp.StatusCode)
	}
	var out struct {
		Apps []AppHealthSnapshot `json:"apps"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Apps, nil
}

func (b *BootyLiteBackend) AppHistory(ctx context.Context, app string, window time.Duration) ([]AppHealthSample, error) {
	u := fmt.Sprintf("%s/monitor/apps/%s/history?window=%s",
		strings.TrimRight(b.BaseURL, "/"), url.PathEscape(app), url.QueryEscape(window.String()))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if b.Token != "" {
		req.Header.Set("Authorization", "Bearer "+b.Token)
	}
	resp, err := b.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("monitor history returned %d", resp.StatusCode)
	}
	var out struct {
		Samples []AppHealthSample `json:"samples"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Samples, nil
}

// PrometheusBackend queries argocd_app_info from Prometheus HTTP API v1.
type PrometheusBackend struct {
	BaseURL    string
	HTTPClient *http.Client
}

func (p *PrometheusBackend) client() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (p *PrometheusBackend) ListApps(ctx context.Context) ([]AppHealthSnapshot, error) {
	u := strings.TrimRight(p.BaseURL, "/") + "/api/v1/query?query=" + url.QueryEscape("argocd_app_info")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("prometheus query returned %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]AppHealthSnapshot, 0, len(body.Data.Result))
	for _, r := range body.Data.Result {
		out = append(out, AppHealthSnapshot{
			Name:   r.Metric["name"],
			Health: r.Metric["health_status"],
			Sync:   r.Metric["sync_status"],
		})
	}
	return out, nil
}

func (p *PrometheusBackend) AppHistory(ctx context.Context, app string, window time.Duration) ([]AppHealthSample, error) {
	now := time.Now().UTC()
	start := now.Add(-window)
	q := fmt.Sprintf(`argocd_app_info{name=%q}`, app)
	u := fmt.Sprintf("%s/api/v1/query_range?query=%s&start=%d&end=%d&step=60",
		strings.TrimRight(p.BaseURL, "/"), url.QueryEscape(q), start.Unix(), now.Unix())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("prometheus query_range returned %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	var samples []AppHealthSample
	for _, series := range body.Data.Result {
		status := series.Metric["health_status"]
		for _, pair := range series.Values {
			if len(pair) < 1 {
				continue
			}
			tsFloat, ok := pair[0].(float64)
			if !ok {
				continue
			}
			samples = append(samples, AppHealthSample{
				Timestamp: time.Unix(int64(tsFloat), 0).UTC(),
				Status:    status,
			})
		}
	}
	return samples, nil
}
