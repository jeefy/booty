package shadow

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"slices"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// RecorderEnv names the directory TestShadowRecorder works in. The recorder
// is the pkg/cluster/k8s/fake API server, run as its own test process inside
// the shadow namespace so #104 can reach it on loopback (spec §6.3 check 3).
const RecorderEnv = "SHADOW_RECORDER_DIR"

// Files in the recorder directory.
const (
	RecorderKubeconfig = "kubeconfig"
	RecorderRequests   = "requests.json"
)

// WriteKubeconfig writes a kubeconfig for server (an https URL), trusting
// cert and authenticating with token, in the shape kubeadm.ParseKubeconfig
// reads (pkg/kubeadm/token.go). JSON is valid YAML.
func WriteKubeconfig(path, server string, cert *x509.Certificate, token string) error {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	type named struct {
		Name    string         `json:"name"`
		Cluster map[string]any `json:"cluster,omitempty"`
		Context map[string]any `json:"context,omitempty"`
		User    map[string]any `json:"user,omitempty"`
	}
	kc := map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": "shadow",
		"clusters": []named{{Name: "shadow", Cluster: map[string]any{
			"server": server, "certificate-authority-data": base64.StdEncoding.EncodeToString(ca)}}},
		"contexts": []named{{Name: "shadow", Context: map[string]any{"cluster": "shadow", "user": "shadow"}}},
		"users":    []named{{Name: "shadow", User: map[string]any{"token": token}}},
	}
	data, err := json.MarshalIndent(kc, "", "  ")
	if err != nil {
		return err
	}
	return labenv.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

// Requests is what the recorder saw: every request as "METHOD /path", and
// the ones that were not a GET.
type Requests struct {
	Seen   []string `json:"seen"`
	Writes []string `json:"writes"`
}

// NotifyTokenWrite is the notify-token Secret upsert that #104's
// reconcileNotifyToken sends also with --platform=off
// (pkg/server/notify_token.go:22-42). It is S2: shadow/no-cluster-writes
// allows exactly this request, and shadow/no-notify-token-write fails on it.
const NotifyTokenWrite = "PATCH /api/v1/namespaces/renovate/secrets/booty-notify-token"

// SplitWrites returns the distinct writes other than NotifyTokenWrite,
// sorted, and whether NotifyTokenWrite was among the writes.
func (r Requests) SplitWrites() (other []string, notifyToken bool) {
	for _, w := range slices.Compact(slices.Sorted(slices.Values(r.Writes))) {
		if w == NotifyTokenWrite {
			notifyToken = true
			continue
		}
		other = append(other, w)
	}
	return other, notifyToken
}

// SaveRequests writes r to path.
func SaveRequests(path string, r Requests) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return labenv.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

// LoadRequests reads what SaveRequests wrote.
func LoadRequests(path string) (Requests, error) {
	var r Requests
	data, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}
