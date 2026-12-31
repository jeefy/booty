// Package bootstrap holds the pure helpers behind phase 1 of the homelab
// validation lab: parsing bootyctl output, judging bootstrap progress,
// reading `kubectl get -o json` output and building the scripts phase 1
// runs on the nodes. Nothing here talks to the lab; the phase test does.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/platform"
)

const (
	// AdGuardSecondaryIP is the MetalLB address phase 1 pins for the second
	// AdGuard replica's DNS Service. Booty reserves 10.77.0.200 for Envoy
	// (D-B7); the pin keeps the Service off 10.77.0.201, which the primary
	// pins and which MetalLB would not take back.
	AdGuardSecondaryIP = "10.77.0.202"
	// LatestImage is the floating image Booty falls back to when no
	// --booty-image is given (pkg/platform/templates.go
	// DefaultBootyContainerImage). It is a literal so the Z3 probe keeps
	// working if the fix renames the constant.
	LatestImage = "ghcr.io/jeefy/booty:latest"
	// PlatformCAPath is where phase 1 installs the platform CA on each node.
	PlatformCAPath = "/etc/pki/ca-trust/source/anchors/booty-platform-ca.crt"
)

// Status is the body of GET /platform/status, which `bootyctl platform
// status --json` prints as is (pkg/server/platform.go
// platformStatusResponse).
type Status struct {
	State            platform.State                 `json:"state"`
	CanPromote       bool                           `json:"canPromote"`
	CanDowngrade     bool                           `json:"canDowngrade"`
	PromoteWarnings  []string                       `json:"promoteWarnings,omitempty"`
	EnrollmentTokens []platform.EnrollmentTokenInfo `json:"enrollmentTokens,omitempty"`
	K0sCached        bool                           `json:"k0sCached"`
	K0sVersion       string                         `json:"k0sVersion"`
	BootyURL         string                         `json:"bootyURL"`
}

// ParseStatus decodes `bootyctl platform status --json` output. It ignores
// fields Status does not have, so a newer Booty does not break the lab.
func ParseStatus(out string) (Status, error) {
	var s Status
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &s); err != nil {
		return Status{}, fmt.Errorf("platform status: %w (output: %.200s)", err, out)
	}
	return s, nil
}

// ErrBootstrapFailed marks a bootstrap run that ended in phase "failed".
var ErrBootstrapFailed = errors.New("bootstrap failed")

// BootstrapDone reports whether the bootstrap run that started after
// prevStartedAt has finished. It returns nil once that run is ready, an
// error wrapping ErrBootstrapFailed when it failed, and a progress error
// otherwise. prevStartedAt is the startedAt seen before the run was asked
// for ("" when there was none); the bootstrap API stamps a new one before it
// answers (Manager.MarkBootstrapRunning, B3).
func BootstrapDone(s Status, prevStartedAt string) error {
	b := s.State.Bootstrap
	if b.StartedAt == "" || b.StartedAt == prevStartedAt {
		return fmt.Errorf("no new bootstrap has started (phase %q, startedAt %q)", b.Phase, b.StartedAt)
	}
	switch b.Phase {
	case "ready":
		return nil
	case "failed":
		return fmt.Errorf("%w: %s", ErrBootstrapFailed, b.LastError)
	}
	steps := make([]string, len(b.Steps))
	for i, st := range b.Steps {
		steps[i] = st.Name + "=" + st.Status
	}
	return fmt.Errorf("bootstrap is %s (%s)", b.Phase, strings.Join(steps, " "))
}

// CheckGiteaDBRejected judges `bootyctl platform config --gitea-db postgres`,
// run before bootstrap or after it: Gitea starts on SQLite, and nothing
// migrates its data. cliErr is the command's error and db is the giteaDB
// the status reports afterwards. Booty must refuse the change, say that a
// migration is what is missing, and leave giteaDB on sqlite.
func CheckGiteaDBRejected(cliErr error, db platform.GiteaDB) error {
	if db != platform.GiteaDBSQLite {
		return fmt.Errorf("giteaDB is %q after the request; Gitea's SQLite data would be orphaned", db)
	}
	if cliErr == nil {
		return errors.New("the server accepted --gitea-db postgres although nothing migrates Gitea's SQLite data")
	}
	if !migrateRE.MatchString(cliErr.Error()) {
		return fmt.Errorf("the rejection does not name the missing migration: %v", cliErr)
	}
	return nil
}

// CheckAdGuardVIPRejected judges `bootyctl platform dns --adguard-ip <vip>`.
// cliErr is the command's error and adguardIP the dns.adguardIP the status
// reports afterwards. Booty must refuse the request, say the address is the
// ingress VIP, and leave adguardIP off it (D-B7).
func CheckAdGuardVIPRejected(cliErr error, adguardIP, vip string) error {
	if adguardIP == vip {
		return fmt.Errorf("dns.adguardIP is %s after the request; AdGuard's Service would take the ingress VIP", vip)
	}
	if cliErr == nil {
		return fmt.Errorf("the server accepted --adguard-ip %s, the ingress VIP", vip)
	}
	if !ingressVIPRE.MatchString(cliErr.Error()) {
		return fmt.Errorf("the rejection does not name the ingress VIP: %v", cliErr)
	}
	return nil
}

var ingressVIPRE = regexp.MustCompile(`(?i)ingress VIP`)

// HasFlag reports whether cobra help text lists the long flag --name.
func HasFlag(help, name string) bool {
	re := regexp.MustCompile(`(?m)^\s+(?:-\w, )?--` + regexp.QuoteMeta(name) + `(?:\s|$)`)
	return re.MatchString(help)
}

// Addon is one row of `bootyctl platform addons`.
type Addon struct {
	State   string
	Summary string
}

// ParseAddons parses `bootyctl platform addons` output: a header
// "ADDON STATE SUMMARY" and one row per addon (cmd/bootyctl/platform.go
// newPlatformAddonsCmd).
func ParseAddons(out string) (map[string]Addon, error) {
	rows := map[string]Addon{}
	header := false
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if !header {
			header = slices.Equal(f, []string{"ADDON", "STATE", "SUMMARY"})
			continue
		}
		if len(f) < 2 {
			continue
		}
		rows[f[0]] = Addon{State: f[1], Summary: strings.Join(f[2:], " ")}
	}
	if !header {
		return nil, fmt.Errorf("platform addons: no ADDON STATE SUMMARY header (output: %.200s)", out)
	}
	return rows, nil
}

// AddonWant is the state one addon row must show, and substrings its
// summary must contain.
type AddonWant struct {
	Name     string
	State    string
	Contains []string
}

// AddonProblems lists how rows differ from wants, in the order of wants.
func AddonProblems(rows map[string]Addon, wants []AddonWant) []string {
	var out []string
	for _, w := range wants {
		row, ok := rows[w.Name]
		if !ok {
			out = append(out, w.Name+": missing")
			continue
		}
		if row.State != w.State {
			out = append(out, fmt.Sprintf("%s: state %s, want %s", w.Name, row.State, w.State))
		}
		for _, s := range w.Contains {
			if !strings.Contains(row.Summary, s) {
				out = append(out, fmt.Sprintf("%s: summary %q lacks %q", w.Name, row.Summary, s))
			}
		}
	}
	return out
}

var joinLineRE = regexp.MustCompile(`sudo bootyctl join (\S+) --token (\S+)`)

// ParsePromote returns the Booty URL and enrollment token from `bootyctl
// fleet promote --yes` output (cmd/bootyctl/fleet.go newFleetPromoteCmd).
// The error never echoes the output, which carries the token.
func ParsePromote(out string) (bootyURL, token string, err error) {
	m := joinLineRE.FindStringSubmatch(out)
	if m == nil {
		return "", "", errors.New("fleet promote printed no `sudo bootyctl join <url> --token <token>` line")
	}
	return m[1], m[2], nil
}

// FilesWith returns the sorted paths of files whose content contains needle.
func FilesWith(files map[string][]byte, needle string) []string {
	var out []string
	for path, data := range files {
		if strings.Contains(string(data), needle) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// RecordedBootyImage is the Booty image a `platform bootstrap` with
// --booty-image image (empty: none) records for st, which `platform status`
// shows and the GitOps repo is rendered with (pkg/platform/bootstrap.go,
// RunBootstrap's resolveBootyImage call and its recorded BootstrapState).
// It runs platform.RunBootstrap in-process on a scratch platform manager in
// dir, on st without its bootstrap record, with a Kubernetes client that
// has no API server, so the run records its inputs and then fails its first
// step without any network call.
func RecordedBootyImage(ctx context.Context, dir string, st platform.State, image string) (string, error) {
	st.Bootstrap = platform.BootstrapState{}
	m, err := platform.Open(dir, platform.ModeSolo, "")
	if err != nil {
		return "", err
	}
	if err := m.Save(st); err != nil {
		return "", err
	}
	err = platform.RunBootstrap(ctx, platform.BootstrapConfig{
		Manager:      m,
		K8s:          k8s.FromConfig(kubeadm.KubeConfig{}),
		BootyImage:   image,
		WaitTimeout:  time.Millisecond,
		PollInterval: time.Millisecond,
	})
	if err == nil {
		return "", errors.New("a bootstrap without an API server succeeded")
	}
	rec := m.State().Bootstrap
	if rec.StartedAt == "" {
		return "", fmt.Errorf("bootstrap stopped before it recorded a run: %w", err)
	}
	return rec.BootyImage, nil
}

// ExpectedApps returns the sorted names of the Argo CD Applications a
// rendered GitOps repo defines under argocd-apps/.
func ExpectedApps(files map[string][]byte) ([]string, error) {
	var names []string
	for path, data := range files {
		if !strings.HasPrefix(path, "argocd-apps/") || !strings.HasSuffix(path, ".yaml") {
			continue
		}
		dec := yaml.NewDecoder(strings.NewReader(string(data)))
		for {
			var doc struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
			}
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if doc.Kind == "Application" && doc.Metadata.Name != "" {
				names = append(names, doc.Metadata.Name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

var (
	migrateRE = regexp.MustCompile(`(?i)migrat`)
	failRE    = regexp.MustCompile(`(?i)error|fail|fatal`)
	syncRE    = regexp.MustCompile(`(?i)sync done`)
)

// MigrationErrors returns the log lines that report a failed config or
// schema migration.
func MigrationErrors(logs string) []string {
	var out []string
	for line := range strings.Lines(logs) {
		if migrateRE.MatchString(line) && failRE.MatchString(line) {
			out = append(out, strings.TrimRight(line, "\n"))
		}
	}
	return out
}

// SyncRan reports whether adguardhome-sync logged a finished sync.
func SyncRan(logs string) bool {
	return syncRE.MatchString(logs)
}
