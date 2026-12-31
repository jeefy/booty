package catalog

// SecretField describes a required or optional Kubernetes Secret key that a
// curated app reads via secretKeyRef (never committed to Git).
type SecretField struct {
	SecretName  string `json:"secretName"`
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required"`
}

// CuratedApp is a first-party Booty homelab preset with sensible defaults,
// Envoy Gateway HTTPRoute wiring, and optional Renovate/watchdog annotations.
type CuratedApp struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	Category       string        `json:"category"` // media, productivity, network, security, utilities
	Description    string        `json:"description"`
	RepoURL        string        `json:"repoURL"`
	Chart          string        `json:"chart"`
	Version        string        `json:"version"`
	Namespace      string        `json:"namespace"`
	ServiceName    string        `json:"serviceName"`
	ServicePort    int           `json:"servicePort"`
	DefaultSubhost string        `json:"defaultSubhost"`
	Stateful       bool          `json:"stateful"`
	DefaultValues  string        `json:"defaultValues"`
	Secrets        []SecretField `json:"secrets,omitempty"`
	HomeURL        string        `json:"homeURL,omitempty"`
}

// CuratedCatalog returns the built-in opinionated homelab presets.
func CuratedCatalog() []CuratedApp {
	return []CuratedApp{
		{
			ID:             "homepage",
			Name:           "Homepage",
			Category:       "utilities",
			Description:    "Modern, fast application dashboard for your homelab services.",
			RepoURL:        "https://jameswynn.github.io/helm-charts",
			Chart:          "homepage",
			Version:        "2.0.1",
			Namespace:      "homepage",
			ServiceName:    "homepage",
			ServicePort:    3000,
			DefaultSubhost: "home",
			HomeURL:        "https://gethomepage.dev",
			DefaultValues: `image:
  repository: ghcr.io/gethomepage/homepage
  tag: v0.10.9
service:
  main:
    ports:
      http:
        port: 3000
config:
  settings:
    title: Homelab
`,
		},
		{
			ID:             "uptime-kuma",
			Name:           "Uptime Kuma",
			Category:       "utilities",
			Description:    "Self-hosted uptime monitoring and status pages.",
			RepoURL:        "https://dirsigler.github.io/uptime-kuma-helm",
			Chart:          "uptime-kuma",
			Version:        "2.21.1",
			Namespace:      "uptime-kuma",
			ServiceName:    "uptime-kuma",
			ServicePort:    3001,
			DefaultSubhost: "status",
			Stateful:       true,
			HomeURL:        "https://uptime.kuma.pet",
			DefaultValues: `volume:
  enabled: true
  size: 2Gi
`,
		},
		{
			ID:             "jellyfin",
			Name:           "Jellyfin",
			Category:       "media",
			Description:    "Free software media server for movies, TV, and music.",
			RepoURL:        "https://jellyfin.github.io/jellyfin-helm",
			Chart:          "jellyfin",
			Version:        "2.3.0",
			Namespace:      "jellyfin",
			ServiceName:    "jellyfin",
			ServicePort:    8096,
			DefaultSubhost: "jellyfin",
			Stateful:       true,
			HomeURL:        "https://jellyfin.org",
			DefaultValues: `persistence:
  config:
    enabled: true
    size: 5Gi
  media:
    enabled: true
    size: 50Gi
`,
		},
		{
			ID:             "immich",
			Name:           "Immich",
			Category:       "media",
			Description:    "High-performance self-hosted photo and video backup solution.",
			RepoURL:        "oci://ghcr.io/immich-app/immich-charts",
			Chart:          "immich",
			Version:        "0.9.3",
			Namespace:      "immich",
			ServiceName:    "immich-server",
			ServicePort:    2283,
			DefaultSubhost: "photos",
			Stateful:       true,
			HomeURL:        "https://immich.app",
			DefaultValues: `immich:
  persistence:
    library:
      size: 50Gi
`,
		},
		{
			ID:             "vaultwarden",
			Name:           "Vaultwarden",
			Category:       "security",
			Description:    "Lightweight Bitwarden-compatible password manager.",
			RepoURL:        "https://guerzon.github.io/vaultwarden",
			Chart:          "vaultwarden",
			Version:        "0.32.2",
			Namespace:      "vaultwarden",
			ServiceName:    "vaultwarden",
			ServicePort:    80,
			DefaultSubhost: "vault",
			Stateful:       true,
			HomeURL:        "https://github.com/dani-garcia/vaultwarden",
			DefaultValues: `storage:
  data:
    size: 2Gi
signupsAllowed: false
`,
			Secrets: []SecretField{
				{
					SecretName:  "vaultwarden-admin",
					Key:         "ADMIN_TOKEN",
					Label:       "Admin Token",
					Description: "Argon2id hash or token for Vaultwarden /admin portal",
					Required:    false,
				},
			},
		},
		{
			ID:             "adguard-home",
			Name:           "AdGuard Home",
			Category:       "network",
			Description:    "Network-wide ads & trackers blocking DNS server.",
			RepoURL:        "https://gabe565.github.io/charts",
			Chart:          "adguard-home",
			Version:        "0.11.0",
			Namespace:      "adguard-home",
			ServiceName:    "adguard-home",
			ServicePort:    3000,
			DefaultSubhost: "dns",
			Stateful:       true,
			HomeURL:        "https://adguard.com/en/adguard-home/overview.html",
			DefaultValues: `persistence:
  config:
    enabled: true
    size: 1Gi
  data:
    enabled: true
    size: 2Gi
`,
		},
		{
			ID:             "paperless-ngx",
			Name:           "Paperless-ngx",
			Category:       "productivity",
			Description:    "Document management system with OCR and full-text search.",
			RepoURL:        "https://gabe565.github.io/charts",
			Chart:          "paperless-ngx",
			Version:        "0.22.0",
			Namespace:      "paperless",
			ServiceName:    "paperless-ngx",
			ServicePort:    8000,
			DefaultSubhost: "docs",
			Stateful:       true,
			HomeURL:        "https://docs.paperless-ngx.com",
			DefaultValues: `persistence:
  data:
    enabled: true
    size: 10Gi
  media:
    enabled: true
    size: 20Gi
`,
		},
		{
			ID:             "home-assistant",
			Name:           "Home Assistant",
			Category:       "utilities",
			Description:    "Open-source home automation platform.",
			RepoURL:        "https://pajikos.github.io/home-assistant-helm-chart/",
			Chart:          "home-assistant",
			Version:        "0.2.104",
			Namespace:      "home-assistant",
			ServiceName:    "home-assistant",
			ServicePort:    8123,
			DefaultSubhost: "hass",
			Stateful:       true,
			HomeURL:        "https://www.home-assistant.io",
			DefaultValues: `persistence:
  enabled: true
  size: 5Gi
`,
		},
	}
}

// FindCurated returns a curated preset by ID, if present.
func FindCurated(id string) (CuratedApp, bool) {
	for _, a := range CuratedCatalog() {
		if a.ID == id {
			return a, true
		}
	}
	return CuratedApp{}, false
}
