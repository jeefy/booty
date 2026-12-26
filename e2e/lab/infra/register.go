package infra

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/hardware"
)

// NodeInstallDisk is the root disk of every lab VM as Bluefin sees it: the
// first virtio disk.
const NodeInstallDisk = "/dev/vda"

// NodeRegistration is the host record RegisterNode sends for m: Bluefin
// with the zfs sysext, installed to NodeInstallDisk on its first netboot,
// with m.Name as its hostname.
func NodeRegistration(m labenv.Machine) hardware.Host {
	return hardware.Host{
		MAC:         m.MAC,
		Hostname:    m.Name,
		OS:          "bluefin",
		InstallDisk: NodeInstallDisk,
		DoInstall:   true,
		Extensions:  []string{"zfs"},
	}
}

// RegisterNode registers m with the lab Booty as NodeRegistration(m).
func RegisterNode(ctx context.Context, m labenv.Machine) error {
	return Register(ctx, NodeRegistration(m))
}

// Register POSTs h to the lab Booty's /register (pkg/server/api.go
// handleRegistrationRequest). Under --auth=none every caller is admin,
// so an existing record is replaced, which also resets its mode.
func Register(ctx context.Context, h hardware.Host) error {
	body, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = labBooty(ctx, http.MethodPost, "/register", body, http.StatusOK)
	return err
}

// Unregister removes mac's record from the lab Booty. A MAC it does not
// know is not an error.
func Unregister(ctx context.Context, mac string) error {
	body, err := json.Marshal(map[string]string{"mac": mac})
	if err != nil {
		return err
	}
	_, err = labBooty(ctx, http.MethodPost, "/unregister", body, http.StatusOK, http.StatusNotFound)
	return err
}

// GetHost returns mac's record from the lab Booty's GET /hosts?mac=.
func GetHost(ctx context.Context, mac string) (hardware.Host, error) {
	var h hardware.Host
	data, err := labBooty(ctx, http.MethodGet, "/hosts?mac="+url.QueryEscape(mac), nil, http.StatusOK)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, fmt.Errorf("GET /hosts?mac=%s: %w", mac, err)
	}
	return h, nil
}

// labBooty sends one request to the lab Booty and returns the response
// body when the status is one of ok.
func labBooty(ctx context.Context, method, path string, body []byte, ok ...int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, LabBootyURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := labBootyClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	for _, code := range ok {
		if resp.StatusCode == code {
			return data, nil
		}
	}
	return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
}
