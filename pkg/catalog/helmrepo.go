package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// HelmRepo is a user-registered third-party Helm repository (HTTP index.yaml or oci://).
type HelmRepo struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	OCI     bool   `json:"oci"`
	AddedAt string `json:"addedAt,omitempty"`
}

// RepoChartSummary summarizes one chart discovered in an HTTP Helm repository's index.yaml.
type RepoChartSummary struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Latest      string   `json:"latest"`
	AppVersion  string   `json:"appVersion,omitempty"`
	Versions    []string `json:"versions"`
	Home        string   `json:"home,omitempty"`
	Icon        string   `json:"icon,omitempty"`
}

// ValidateHelmRepoURL validates an http(s):// or oci:// Helm repository URL.
func ValidateHelmRepoURL(raw string) (oci bool, cleaned string, err error) {
	cleaned = strings.TrimSpace(raw)
	if cleaned == "" {
		return false, "", errors.New("repository URL is required")
	}
	lower := strings.ToLower(cleaned)
	switch {
	case strings.HasPrefix(lower, "oci://"):
		cleaned = strings.TrimRight(cleaned, "/")
		if len(cleaned) <= len("oci://") {
			return false, "", errors.New("invalid oci:// repository URL")
		}
		return true, cleaned, nil
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		cleaned = strings.TrimRight(cleaned, "/")
		return false, cleaned, nil
	default:
		return false, "", fmt.Errorf("unsupported Helm repository scheme in %q (use https://, http://, or oci://)", raw)
	}
}

// FetchHelmIndex fetches and parses <repoURL>/index.yaml from a standard HTTP
// Helm chart repository. OCI repositories do not expose index.yaml.
func FetchHelmIndex(ctx context.Context, client *http.Client, repoURL string) ([]RepoChartSummary, error) {
	oci, cleaned, err := ValidateHelmRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	if oci {
		return nil, errors.New("OCI Helm registries do not expose index.yaml; specify chart name and version directly")
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	indexURL := cleaned + "/index.yaml"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, indexURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "booty-catalog/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", indexURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("fetching %s: HTTP %d", indexURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return ParseHelmIndex(body)
}

// ParseHelmIndex parses Helm repository index.yaml bytes into sorted chart summaries.
func ParseHelmIndex(data []byte) ([]RepoChartSummary, error) {
	var idx struct {
		Entries map[string][]struct {
			Name        string `yaml:"name"`
			Version     string `yaml:"version"`
			AppVersion  string `yaml:"appVersion"`
			Description string `yaml:"description"`
			Home        string `yaml:"home"`
			Icon        string `yaml:"icon"`
		} `yaml:"entries"`
	}
	if err := yaml.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("parsing index.yaml: %w", err)
	}
	out := make([]RepoChartSummary, 0, len(idx.Entries))
	for name, entries := range idx.Entries {
		if len(entries) == 0 {
			continue
		}
		vers := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Version != "" {
				vers = append(vers, e.Version)
			}
		}
		first := entries[0]
		out = append(out, RepoChartSummary{
			Name:        name,
			Description: first.Description,
			Latest:      first.Version,
			AppVersion:  first.AppVersion,
			Versions:    vers,
			Home:        first.Home,
			Icon:        first.Icon,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
