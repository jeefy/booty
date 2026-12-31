// Package catalog manages Booty's curated homelab presets, Artifact Hub search,
// custom HTTP/OCI Helm repository indexing, and GitOps-backed app lifecycle
// (install, update, uninstall, and live Argo CD + pod + PR status aggregation).
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultArtifactHubURL = "https://artifacthub.io"
	defaultCacheTTL       = 15 * time.Minute
)

// ArtifactHubResult is a single Helm chart hit returned from Artifact Hub search.
type ArtifactHubResult struct {
	PackageID   string   `json:"packageId"`
	Name        string   `json:"name"`
	Normalized  string   `json:"normalizedName"`
	DisplayName string   `json:"displayName,omitempty"`
	Description string   `json:"description,omitempty"`
	Version     string   `json:"version"`
	AppVersion  string   `json:"appVersion,omitempty"`
	LogoURL     string   `json:"logoURL,omitempty"`
	Stars       int      `json:"stars"`
	Official    bool     `json:"official"`
	Verified    bool     `json:"verified"`
	RepoName    string   `json:"repoName"`
	RepoURL     string   `json:"repoURL"`
	OCI         bool     `json:"oci,omitempty"`
	HomeURL     string   `json:"homeURL,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
}

// ArtifactHubDetail contains full chart metadata, README, and default values.yaml.
type ArtifactHubDetail struct {
	ArtifactHubResult
	Readme        string   `json:"readme,omitempty"`
	DefaultValues string   `json:"defaultValues,omitempty"`
	Versions      []string `json:"versions,omitempty"`
	ContentURL    string   `json:"contentURL,omitempty"`
}

type cacheEntry[T any] struct {
	value     T
	expiresAt time.Time
}

// ArtifactHubClient is a lightweight caching HTTP client for Artifact Hub's
// public REST API v1.
type ArtifactHubClient struct {
	BaseURL    string
	HTTPClient *http.Client
	TTL        time.Duration

	mu          sync.RWMutex
	searchCache map[string]cacheEntry[[]ArtifactHubResult]
	detailCache map[string]cacheEntry[ArtifactHubDetail]
}

// NewArtifactHubClient creates an Artifact Hub client with a 15-minute TTL cache.
func NewArtifactHubClient(baseURL string) *ArtifactHubClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultArtifactHubURL
	}
	return &ArtifactHubClient{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		HTTPClient:  &http.Client{Timeout: 15 * time.Second},
		TTL:         defaultCacheTTL,
		searchCache: map[string]cacheEntry[[]ArtifactHubResult]{},
		detailCache: map[string]cacheEntry[ArtifactHubDetail]{},
	}
}

func (c *ArtifactHubClient) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return defaultCacheTTL
}

func (c *ArtifactHubClient) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Search queries Artifact Hub for Helm charts (kind=0) matching query.
func (c *ArtifactHubClient) Search(ctx context.Context, query string, limit, offset int) ([]ArtifactHubResult, error) {
	if limit <= 0 || limit > 60 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	key := fmt.Sprintf("q=%s&l=%d&o=%d", strings.ToLower(strings.TrimSpace(query)), limit, offset)

	c.mu.RLock()
	if ent, ok := c.searchCache[key]; ok && time.Now().Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent.value, nil
	}
	c.mu.RUnlock()

	u := fmt.Sprintf("%s/api/v1/packages/search?kind=0&facets=false&limit=%d&offset=%d&ts_query_web=%s",
		c.BaseURL, limit, offset, url.QueryEscape(strings.TrimSpace(query)))
	var raw struct {
		Packages []struct {
			PackageID      string `json:"package_id"`
			Name           string `json:"name"`
			NormalizedName string `json:"normalized_name"`
			DisplayName    string `json:"display_name"`
			Description    string `json:"description"`
			Version        string `json:"version"`
			AppVersion     string `json:"app_version"`
			LogoImageID    string `json:"logo_image_id"`
			Stars          int    `json:"stars"`
			Official       bool   `json:"official"`
			Repository     struct {
				Name              string `json:"name"`
				URL               string `json:"url"`
				Official          bool   `json:"official"`
				VerifiedPublisher bool   `json:"verified_publisher"`
			} `json:"repository"`
		} `json:"packages"`
	}
	if err := c.getJSON(ctx, u, &raw); err != nil {
		return nil, err
	}

	out := make([]ArtifactHubResult, 0, len(raw.Packages))
	for _, p := range raw.Packages {
		logo := ""
		if p.LogoImageID != "" {
			logo = c.BaseURL + "/image/" + p.LogoImageID
		}
		out = append(out, ArtifactHubResult{
			PackageID:   p.PackageID,
			Name:        p.Name,
			Normalized:  p.NormalizedName,
			DisplayName: p.DisplayName,
			Description: p.Description,
			Version:     p.Version,
			AppVersion:  p.AppVersion,
			LogoURL:     logo,
			Stars:       p.Stars,
			Official:    p.Official || p.Repository.Official,
			Verified:    p.Repository.VerifiedPublisher,
			RepoName:    p.Repository.Name,
			RepoURL:     p.Repository.URL,
			OCI:         strings.HasPrefix(strings.ToLower(p.Repository.URL), "oci://"),
		})
	}

	c.mu.Lock()
	c.searchCache[key] = cacheEntry[[]ArtifactHubResult]{value: out, expiresAt: time.Now().Add(c.ttl())}
	c.mu.Unlock()
	return out, nil
}

// GetDetail fetches a single Helm package's metadata, versions, README, and
// default values.yaml from Artifact Hub.
func (c *ArtifactHubClient) GetDetail(ctx context.Context, repoName, pkgName string) (ArtifactHubDetail, error) {
	key := repoName + "/" + pkgName
	c.mu.RLock()
	if ent, ok := c.detailCache[key]; ok && time.Now().Before(ent.expiresAt) {
		c.mu.RUnlock()
		return ent.value, nil
	}
	c.mu.RUnlock()

	u := fmt.Sprintf("%s/api/v1/packages/helm/%s/%s",
		c.BaseURL, url.PathEscape(repoName), url.PathEscape(pkgName))
	var raw struct {
		PackageID      string   `json:"package_id"`
		Name           string   `json:"name"`
		NormalizedName string   `json:"normalized_name"`
		DisplayName    string   `json:"display_name"`
		Description    string   `json:"description"`
		Version        string   `json:"version"`
		AppVersion     string   `json:"app_version"`
		LogoImageID    string   `json:"logo_image_id"`
		Stars          int      `json:"stars"`
		Official       bool     `json:"official"`
		HomeURL        string   `json:"home_url"`
		ContentURL     string   `json:"content_url"`
		Readme         string   `json:"readme"`
		Keywords       []string `json:"keywords"`
		AvailableVers  []struct {
			Version string `json:"version"`
		} `json:"available_versions"`
		Repository struct {
			Name              string `json:"name"`
			URL               string `json:"url"`
			Official          bool   `json:"official"`
			VerifiedPublisher bool   `json:"verified_publisher"`
		} `json:"repository"`
	}
	if err := c.getJSON(ctx, u, &raw); err != nil {
		return ArtifactHubDetail{}, err
	}

	logo := ""
	if raw.LogoImageID != "" {
		logo = c.BaseURL + "/image/" + raw.LogoImageID
	}
	versions := make([]string, 0, len(raw.AvailableVers))
	for _, v := range raw.AvailableVers {
		if v.Version != "" {
			versions = append(versions, v.Version)
		}
	}

	detail := ArtifactHubDetail{
		ArtifactHubResult: ArtifactHubResult{
			PackageID:   raw.PackageID,
			Name:        raw.Name,
			Normalized:  raw.NormalizedName,
			DisplayName: raw.DisplayName,
			Description: raw.Description,
			Version:     raw.Version,
			AppVersion:  raw.AppVersion,
			LogoURL:     logo,
			Stars:       raw.Stars,
			Official:    raw.Official || raw.Repository.Official,
			Verified:    raw.Repository.VerifiedPublisher,
			RepoName:    raw.Repository.Name,
			RepoURL:     raw.Repository.URL,
			OCI:         strings.HasPrefix(strings.ToLower(raw.Repository.URL), "oci://"),
			HomeURL:     raw.HomeURL,
			Keywords:    raw.Keywords,
		},
		Readme:     raw.Readme,
		Versions:   versions,
		ContentURL: raw.ContentURL,
	}

	// Best-effort fetch of default values.yaml via Artifact Hub's templates/values endpoint.
	if raw.PackageID != "" && raw.Version != "" {
		valURL := fmt.Sprintf("%s/api/v1/packages/%s/%s/values",
			c.BaseURL, url.PathEscape(raw.PackageID), url.PathEscape(raw.Version))
		if valBytes, err := c.getRaw(ctx, valURL, 512<<10); err == nil {
			detail.DefaultValues = string(valBytes)
		}
	}

	c.mu.Lock()
	c.detailCache[key] = cacheEntry[ArtifactHubDetail]{value: detail, expiresAt: time.Now().Add(c.ttl())}
	c.mu.Unlock()
	return detail, nil
}

func (c *ArtifactHubClient) getJSON(ctx context.Context, u string, dst any) error {
	raw, err := c.getRaw(ctx, u, 4<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func (c *ArtifactHubClient) getRaw(ctx context.Context, u string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", "booty-catalog/1.0")
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("artifact hub %s returned HTTP %d", u, resp.StatusCode)
	}
	return body, nil
}
