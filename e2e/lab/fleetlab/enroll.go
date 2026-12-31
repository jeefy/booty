package fleetlab

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/fleet"
)

// --- bundles ------------------------------------------------------------

// installRe is the install command of pkg/server/fleet_api.go: a
// single-use link with a 128-bit hex id.
var installRe = regexp.MustCompile(`^curl -fsSL (https?://([^/\s]+)/fleet/bundle/[0-9a-f]{32}) \| sudo sh$`)

// ParseInstall returns the bundle link of `bundle --format install` (or of
// the QR code). The link must point into the lab. Errors never echo the
// link: it is a credential until it is used.
func ParseInstall(s string) (string, error) {
	m := installRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", fmt.Errorf("not a Booty install command (curl -fsSL <booty>/fleet/bundle/<id> | sudo sh); %d bytes", len(s))
	}
	if !labHost(m[2]) {
		return "", fmt.Errorf("the install link points at %s, outside the lab", m[2])
	}
	return m[1], nil
}

// labHost reports whether host[:port] is in the lab subnet or under the lab
// domain.
func labHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		_, subnet, _ := net.ParseCIDR(labenv.SubnetCIDR)
		return subnet.Contains(ip)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == labenv.LabDomain || strings.HasSuffix(host, "."+labenv.LabDomain)
}

// agentConfig is the part of the agent's /etc/flightctl/config.yaml the
// suite checks (pkg/fleet/enroll.go agentConfig).
type agentConfig struct {
	EnrollmentService struct {
		Service struct {
			Server string `yaml:"server"`
			CA     string `yaml:"certificate-authority-data"`
		} `yaml:"service"`
		Authentication struct {
			Cert string `yaml:"client-certificate-data"`
			Key  string `yaml:"client-key-data"`
		} `yaml:"authentication"`
	} `yaml:"enrollment-service"`
	DefaultLabels map[string]string `yaml:"default-labels"`
}

// checkAgentConfig checks an agent config: an https enrollment server in
// the lab, the CA, certificate and key present, and default-labels equal
// to labels. Errors never echo the key.
func checkAgentConfig(data []byte, labels map[string]string) error {
	var c agentConfig
	if err := yaml.Unmarshal(data, &c); err != nil {
		return errors.New("the agent config is not YAML")
	}
	var errs []error
	es := c.EnrollmentService
	if u, err := url.Parse(es.Service.Server); err != nil || u.Scheme != "https" || !labHost(u.Host) {
		errs = append(errs, fmt.Errorf("enrollment server %q is not an https lab URL", es.Service.Server))
	}
	for name, v := range map[string]string{
		"certificate-authority-data": es.Service.CA,
		"client-certificate-data":    es.Authentication.Cert,
		"client-key-data":            es.Authentication.Key,
	} {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is empty", name))
		}
	}
	if !maps.Equal(c.DefaultLabels, labels) {
		errs = append(errs, fmt.Errorf("default-labels %v, want %v", c.DefaultLabels, labels))
	}
	return errors.Join(errs...)
}

// CheckIgnition checks `bundle --format ignition`: an Ignition 3.4.0
// config writing the agent config to /etc/flightctl/config.yaml (0600) and
// enabling flightctl-agent.service (pkg/fleet/enroll.go IgnitionSnippet).
func CheckIgnition(snippet string, labels map[string]string) error {
	var ign struct {
		Ignition struct {
			Version string `json:"version"`
		} `json:"ignition"`
		Storage struct {
			Files []struct {
				Path     string `json:"path"`
				Mode     int    `json:"mode"`
				Contents struct {
					Source string `json:"source"`
				} `json:"contents"`
			} `json:"files"`
		} `json:"storage"`
		Systemd struct {
			Units []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"units"`
		} `json:"systemd"`
	}
	if err := json.Unmarshal([]byte(snippet), &ign); err != nil {
		return fmt.Errorf("ignition snippet: %w", err)
	}
	if ign.Ignition.Version != "3.4.0" {
		return fmt.Errorf("ignition version %q, want 3.4.0", ign.Ignition.Version)
	}
	files := ign.Storage.Files
	if len(files) != 1 || files[0].Path != "/etc/flightctl/config.yaml" || files[0].Mode != 0o600 {
		return errors.New("the snippet must write exactly /etc/flightctl/config.yaml with mode 0600")
	}
	b64, ok := strings.CutPrefix(files[0].Contents.Source, "data:;base64,")
	if !ok {
		return errors.New("the config file is not a base64 data URL")
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return errors.New("the config file's data URL is not base64")
	}
	units := ign.Systemd.Units
	if len(units) != 1 || units[0].Name != "flightctl-agent.service" || !units[0].Enabled {
		return errors.New("the snippet must enable exactly flightctl-agent.service")
	}
	return checkAgentConfig(data, labels)
}

// shellHead is the first line of `bundle --format shell`
// (pkg/fleet/enroll.go ShellCommand).
const shellHead = "base64 -d <<'BOOTY_FLIGHTCTL_EOF' | sudo install -D -m 0600 /dev/stdin /etc/flightctl/config.yaml && sudo systemctl enable --now flightctl-agent"

// CheckShell checks `bundle --format shell`: the install line, the agent
// config as one base64 line, and the heredoc end.
func CheckShell(s string, labels map[string]string) error {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) != 3 || lines[0] != shellHead || lines[2] != "BOOTY_FLIGHTCTL_EOF" {
		return errors.New("not Booty's shell bundle (install line, base64 config, BOOTY_FLIGHTCTL_EOF)")
	}
	data, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil {
		return errors.New("the shell bundle's config is not base64")
	}
	return checkAgentConfig(data, labels)
}

var plainFile = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ZbarArgs is the `podman` argv that decodes the QR code dir/file with
// ZBAR_IMAGE (demisto/qrcode: python3 with cv2 and pyzbar, no zbarimg).
// The container has no network and reads dir read-only.
func ZbarArgs(image, dir, file string) ([]string, error) {
	if !plainFile.MatchString(file) {
		return nil, fmt.Errorf("QR file %q must be a plain file name", file)
	}
	script := `import cv2; from pyzbar.pyzbar import decode; print(decode(cv2.imread("/qr/` + file + `"))[0].data.decode())`
	return []string{"run", "--rm", "--network=none", "--user", "0:0", "-v", dir + ":/qr:ro,Z",
		"--entrypoint", "python3", image, "-I", "-c", script}, nil
}

// --- enrollment requests and devices ------------------------------------

// ER is an item of `bootyctl fleet enrollments list --json`: the request
// plus the state Booty derives (Pending, Approved or Denied).
type ER struct {
	fleet.EnrollmentRequest
	State string `json:"state"`
}

// ParseERs decodes `bootyctl fleet enrollments list --json`.
func ParseERs(raw []byte) ([]ER, error) {
	var res struct {
		Items []ER `json:"items"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("enrollment requests: %w", err)
	}
	return res.Items, nil
}

// FindER returns the newest request whose agent asked for label
// key=value, skipping the names in skip.
func FindER(ers []ER, key, value string, skip ...string) (ER, bool) {
	var best ER
	found := false
	for _, e := range ers {
		if e.Spec.Labels[key] != value || slices.Contains(skip, e.Metadata.Name) {
			continue
		}
		if !found || created(e.Metadata).After(created(best.Metadata)) {
			best, found = e, true
		}
	}
	return best, found
}

func created(m fleet.Meta) time.Time {
	if m.CreationTimestamp == nil {
		return time.Time{}
	}
	return *m.CreationTimestamp
}

// ParseDevices decodes `bootyctl fleet devices list --json`.
func ParseDevices(raw []byte) ([]fleet.Device, error) {
	var res struct {
		Items []fleet.Device `json:"items"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("devices: %w", err)
	}
	return res.Items, nil
}

// FindDevice returns the device named name.
func FindDevice(ds []fleet.Device, name string) (fleet.Device, bool) {
	for _, d := range ds {
		if d.Metadata.Name == name {
			return d, true
		}
	}
	return fleet.Device{}, false
}

// MissingLabels lists the key=value pairs of want that d lacks, sorted.
func MissingLabels(d fleet.Device, want map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if v, ok := d.Metadata.Labels[k]; !ok || v != want[k] {
			out = append(out, k+"="+want[k])
		}
	}
	return out
}

// Integrity is the device's raw status.integrity, or nil (F4: information
// only).
func Integrity(d fleet.Device) json.RawMessage {
	if d.Status == nil || len(d.Status.Raw) == 0 {
		return nil
	}
	var st struct {
		Integrity json.RawMessage `json:"integrity"`
	}
	if json.Unmarshal(d.Status.Raw, &st) != nil {
		return nil
	}
	return st.Integrity
}

// Decommissioned reports whether the device finished decommissioning.
func Decommissioned(d fleet.Device) bool {
	return d.Status != nil && d.Status.Lifecycle.Status == "Decommissioned"
}

// --- bootc --------------------------------------------------------------

// Booted is the booted deployment of `bootc status --format=json`.
type Booted struct {
	Image  string
	Digest string
}

// ParseBootc decodes status.booted of `bootc status --format=json`.
func ParseBootc(raw []byte) (Booted, error) {
	var st struct {
		Status struct {
			Booted *struct {
				Image *struct {
					Image struct {
						Image string `json:"image"`
					} `json:"image"`
					ImageDigest string `json:"imageDigest"`
				} `json:"image"`
			} `json:"booted"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return Booted{}, fmt.Errorf("bootc status: %w", err)
	}
	if st.Status.Booted == nil || st.Status.Booted.Image == nil {
		return Booted{}, errors.New("bootc status has no booted image")
	}
	im := st.Status.Booted.Image
	return Booted{Image: im.Image.Image, Digest: im.ImageDigest}, nil
}

// CheckBooted checks that a ws runs repo:tag: the release file the image
// carries says tag, and bootc booted repo:tag or a digest of repo.
func CheckBooted(b Booted, release, repo, tag string) error {
	var errs []error
	if got := strings.TrimSpace(release); got != tag {
		errs = append(errs, fmt.Errorf("%s says %q, want %s", ReleaseFile, got, tag))
	}
	if b.Image != repo+":"+tag && !strings.HasPrefix(b.Image, repo+"@sha256:") {
		errs = append(errs, fmt.Errorf("bootc booted %s, want %s:%s", b.Image, repo, tag))
	}
	return errors.Join(errs...)
}

// --- rendered -----------------------------------------------------------

// Rendered is `bootyctl fleet devices rendered <device> --json`
// (pkg/server/fleet_devices.go fleetRenderedView, without the specs).
type Rendered struct {
	Device               string             `json:"device"`
	Fleet                string             `json:"fleet"`
	Base                 string             `json:"base"`
	TemplateVersion      string             `json:"templateVersion"`
	FleetTemplateVersion string             `json:"fleetTemplateVersion"`
	Outdated             bool               `json:"outdated"`
	RenderedVersion      string             `json:"renderedVersion"`
	ConflictPaused       bool               `json:"conflictPaused"`
	Diff                 []fleet.SpecChange `json:"diff"`
}

// ParseRendered decodes the rendered view.
func ParseRendered(raw []byte) (Rendered, error) {
	var r Rendered
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("rendered view: %w", err)
	}
	return r, nil
}

// Drift lists how the device differs from fleetName's current template:
// another fleet or base, an outdated template version, a conflict pause,
// or a diff entry that flightctl's rendering does not explain (fields only
// the rendered spec has, and parameterized values, are expected).
func (r Rendered) Drift(fleetName string) []string {
	var out []string
	if r.Fleet != fleetName {
		out = append(out, fmt.Sprintf("owned by fleet %q, want %q", r.Fleet, fleetName))
	}
	if r.Base != "templateVersion" {
		out = append(out, fmt.Sprintf("compared with %q, want templateVersion", r.Base))
	}
	if r.Outdated || r.TemplateVersion == "" || r.TemplateVersion != r.FleetTemplateVersion {
		out = append(out, fmt.Sprintf("rendered from %q, the fleet is at %q", r.TemplateVersion, r.FleetTemplateVersion))
	}
	if r.ConflictPaused {
		out = append(out, "paused after a spec conflict")
	}
	for _, d := range r.Diff {
		if d.Op != "added" && !d.Parameterized {
			out = append(out, d.Op+" "+d.Path)
		}
	}
	return out
}
