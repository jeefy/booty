package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/jeefy/booty/pkg/platform"
)

type apiClient struct {
	baseURL string
	http    *http.Client
}

func newAPIClient(baseURL string) *apiClient {
	return &apiClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Timeout: defaultRequestTimeout, Transport: &bearerTransport{server: strings.TrimRight(strings.TrimSpace(baseURL), "/"), base: http.DefaultTransport}},
	}
}

type platformStatusAPI struct {
	State            platform.State                 `json:"state"`
	CanPromote       bool                           `json:"canPromote"`
	CanDowngrade     bool                           `json:"canDowngrade"`
	PromoteWarnings  []string                       `json:"promoteWarnings,omitempty"`
	EnrollmentTokens []platform.EnrollmentTokenInfo `json:"enrollmentTokens,omitempty"`
	K0sCached        bool                           `json:"k0sCached"`
	K0sVersion       string                         `json:"k0sVersion"`
	BootyURL         string                         `json:"bootyURL"`
}

type clusterStatusAPI struct {
	Distribution string `json:"distribution"`
	ControlPlane string `json:"controlPlane"`
	CNI          string `json:"cni"`
	Endpoint     string `json:"endpoint"`
	Connected    bool   `json:"connected"`
	Nodes        int    `json:"nodes"`
}

type fleetTokenAPI struct {
	Token       string `json:"token"`
	ExpiresAt   string `json:"expiresAt"`
	JoinCommand string `json:"joinCommand"`
}

type fleetEnrollReq struct {
	Token    string `json:"token"`
	MAC      string `json:"mac"`
	Hostname string `json:"hostname"`
	Arch     string `json:"arch,omitempty"`
	OSPretty string `json:"osPretty,omitempty"`
}

type fleetEnrollResp struct {
	MAC        string `json:"mac"`
	Hostname   string `json:"hostname"`
	JoinToken  string `json:"joinToken"`
	Endpoint   string `json:"endpoint"`
	K0sVersion string `json:"k0sVersion"`
	K0sURL     string `json:"k0sURL"`
	K0sSHA256  string `json:"k0sSHA256,omitempty"`
	BootyURL   string `json:"bootyURL"`
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, in, out any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, c.baseURL+path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error string `json:"error"`
		}
		if resp.StatusCode == http.StatusUnauthorized {
			apiErr.Error = "not logged in or the login expired; run `bootyctl login`"
		} else if json.Unmarshal(data, &apiErr) != nil {
			apiErr.Error = ""
		}
		if apiErr.Error != "" {
			return data, fmt.Errorf("%s %s (%d): %s", method, path, resp.StatusCode, apiErr.Error)
		}
		return data, fmt.Errorf("%s %s (%d): %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return data, fmt.Errorf("decoding %s response: %w", path, err)
		}
	}
	return data, nil
}

func (c *apiClient) platformStatus(ctx context.Context) (*platformStatusAPI, []byte, error) {
	var st platformStatusAPI
	raw, err := c.doJSON(ctx, http.MethodGet, "/platform/status", nil, &st)
	if err != nil {
		return nil, raw, err
	}
	return &st, raw, nil
}

func (c *apiClient) clusterStatus(ctx context.Context) (*clusterStatusAPI, error) {
	var st clusterStatusAPI
	if _, err := c.doJSON(ctx, http.MethodGet, "/cluster", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *apiClient) promote(ctx context.Context, req platform.PromoteRequest) (*platform.PromoteResult, error) {
	var res platform.PromoteResult
	if _, err := c.doJSON(ctx, http.MethodPost, "/platform/promote", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *apiClient) mintFleetToken(ctx context.Context, ttl, note string) (*fleetTokenAPI, error) {
	var res fleetTokenAPI
	body := map[string]string{}
	if ttl != "" {
		body["ttl"] = ttl
	}
	if note != "" {
		body["note"] = note
	}
	if _, err := c.doJSON(ctx, http.MethodPost, "/fleet/token", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *apiClient) revokeFleetTokens(ctx context.Context) error {
	_, err := c.doJSON(ctx, http.MethodDelete, "/fleet/token", nil, nil)
	return err
}

func (c *apiClient) enroll(ctx context.Context, req fleetEnrollReq) (*fleetEnrollResp, error) {
	var res fleetEnrollResp
	if _, err := c.doJSON(ctx, http.MethodPost, "/fleet/enroll", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *apiClient) taintControlPlane(ctx context.Context, node string, taint bool) error {
	_, err := c.doJSON(ctx, http.MethodPost, "/cluster/taint-control-plane", map[string]any{
		"node":  node,
		"taint": taint,
	}, nil)
	return err
}

func (c *apiClient) kubeconfig(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/cluster/kubeconfig", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /cluster/kubeconfig: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &apiErr) == nil && apiErr.Error != "" {
			return nil, fmt.Errorf("GET /cluster/kubeconfig (%d): %s", resp.StatusCode, apiErr.Error)
		}
		return nil, fmt.Errorf("GET /cluster/kubeconfig (%d): %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}
