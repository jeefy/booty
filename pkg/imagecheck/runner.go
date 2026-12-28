package imagecheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// Default client images; the platform renders the same refs into the
// booty-imagecheck PodTemplate (Renovate bumps them there) and the runner
// prefers the PodTemplate's.
const (
	DefaultTrivyImage  = "docker.io/aquasec/trivy:0.77.0"
	DefaultCosignImage = "ghcr.io/sigstore/cosign/cosign:v3.1.6"
	// Namespace runs the Trivy server and the scan pods.
	Namespace = "trivy"
	// PodTemplateName holds the client images (Renovate-tracked in Git).
	PodTemplateName = "booty-imagecheck"
	// TrivyServerURL is the chart's Service (release "trivy").
	TrivyServerURL = "http://trivy.trivy.svc.cluster.local:4954"
)

// Images are the scanner client images.
type Images struct {
	Trivy  string `json:"trivy"`
	Cosign string `json:"cosign"`
}

// DefaultImages are the built-in client images.
func DefaultImages() Images { return Images{Trivy: DefaultTrivyImage, Cosign: DefaultCosignImage} }

// Doer is the Kubernetes API transport (kubeadm.Client.Do).
type Doer func(ctx context.Context, method, path string, body []byte, contentType ...string) (*http.Response, error)

// Scanner runs one check; Run blocks until it finishes.
type Scanner interface {
	Run(ctx context.Context, image string, p Policy) (VulnSummary, SignatureResult, error)
}

// PodRunner runs a check as a bare pod in Namespace: one Trivy client
// container (server mode) and one Cosign container per signer.
type PodRunner struct {
	Do          Doer
	Namespace   string
	TrivyServer string
	// Poll is the status poll interval (default 3s).
	Poll time.Duration
	// Timeout bounds one check (default 15m).
	Timeout time.Duration
}

func (r *PodRunner) ns() string {
	if r.Namespace != "" {
		return r.Namespace
	}
	return Namespace
}

// images reads the PodTemplate's container images, else the defaults.
func (r *PodRunner) images(ctx context.Context) Images {
	im := DefaultImages()
	var pt struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	}
	if r.get(ctx, "/api/v1/namespaces/"+url.PathEscape(r.ns())+"/podtemplates/"+PodTemplateName, &pt) != nil {
		return im
	}
	for _, c := range pt.Template.Spec.Containers {
		switch {
		case c.Name == "trivy" && c.Image != "":
			im.Trivy = c.Image
		case c.Name == "cosign" && c.Image != "":
			im.Cosign = c.Image
		}
	}
	return im
}

func (r *PodRunner) get(ctx context.Context, path string, out any) error {
	resp, err := r.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, tail(b))
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = b
		return nil
	}
	return json.Unmarshal(b, out)
}

func (r *PodRunner) send(ctx context.Context, method, path string, body []byte) error {
	resp, err := r.Do(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, tail(b))
	}
	return nil
}

// signer is one Cosign verifier container.
type signer struct {
	container, label string
	args             []string
	env              map[string]string
}

func signers(p Policy) []signer {
	var out []signer
	for i, k := range p.PublicKeys {
		out = append(out, signer{
			container: fmt.Sprintf("cosign-key-%d", i), label: fmt.Sprintf("key[%d]", i),
			args: []string{"verify", "--key", "env://COSIGN_PUBLIC_KEY"},
			env:  map[string]string{"COSIGN_PUBLIC_KEY": k},
		})
	}
	if p.Keyless() {
		out = append(out, signer{
			container: "cosign-keyless", label: "keyless " + p.KeylessIdentity,
			args: []string{"verify", "--certificate-identity-regexp", anchor(p.KeylessIdentity), "--certificate-oidc-issuer", p.KeylessIssuer},
		})
	}
	return out
}

// PodManifest is the scan pod with the Trivy and every Cosign container.
// Exported for tests and the docs.
func PodManifest(name, namespace, image, trivyServer string, p Policy, im Images) ([]byte, error) {
	return podManifest(name, namespace, image, trivyServer, p, im, true, true)
}

// podManifest renders the scan pod with the Trivy container (scan) and/or
// the Cosign containers (verify).
func podManifest(name, namespace, image, trivyServer string, p Policy, im Images, scan, verify bool) ([]byte, error) {
	env := func(kv map[string]string) []map[string]any {
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]map[string]any, 0, len(kv))
		for _, k := range keys {
			out = append(out, map[string]any{"name": k, "value": kv[k]})
		}
		return out
	}
	mounts := []map[string]any{{"name": "tmp", "mountPath": "/tmp"}}
	sc := map[string]any{
		"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
		"capabilities": map[string]any{"drop": []string{"ALL"}},
	}
	trivyArgs := []string{"image", "--server", trivyServer, "--format", "json", "--quiet", "--scanners", "vuln", "--timeout", "14m"}
	if p.IgnoreUnfixed {
		trivyArgs = append(trivyArgs, "--ignore-unfixed")
	}
	trivyArgs = append(trivyArgs, image)
	var containers []map[string]any
	if scan {
		containers = append(containers, map[string]any{
			"name": "trivy", "image": im.Trivy, "args": trivyArgs,
			"env":          env(map[string]string{"TRIVY_CACHE_DIR": "/tmp/trivy", "HOME": "/tmp"}),
			"volumeMounts": mounts, "securityContext": sc,
			"resources": map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "256Mi"}, "limits": map[string]any{"memory": "2Gi"}},
		})
	}
	for _, s := range signers(p) {
		if !verify {
			break
		}
		e := map[string]string{"HOME": "/tmp"}
		for k, v := range s.env {
			e[k] = v
		}
		containers = append(containers, map[string]any{
			"name": s.container, "image": im.Cosign, "args": append(append([]string{}, s.args...), image),
			"env": env(e), "volumeMounts": mounts, "securityContext": sc,
			"resources": map[string]any{"requests": map[string]any{"cpu": "50m", "memory": "64Mi"}, "limits": map[string]any{"memory": "512Mi"}},
		})
	}
	pod := map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
			// Velero leaves the pod and its emptyDir out of every backup.
			// Without the label, a backup that lists a running scan pod backs
			// the emptyDir up, which fails once the pod has finished or been
			// deleted (B25).
			"labels": map[string]string{"app.kubernetes.io/managed-by": "booty", "booty.dev/imagecheck": "true", "velero.io/exclude-from-backup": "true"},
		},
		"spec": map[string]any{
			"restartPolicy": "Never", "activeDeadlineSeconds": 900, "automountServiceAccountToken": false,
			"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
				"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": containers,
			"volumes":    []map[string]any{{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "4Gi"}}},
		},
	}
	return json.Marshal(pod)
}

type podStatus struct {
	Status struct {
		Phase             string `json:"phase"`
		Reason            string `json:"reason"`
		Message           string `json:"message"`
		ContainerStatuses []struct {
			Name  string `json:"name"`
			State struct {
				Waiting *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
				Terminated *struct {
					ExitCode int    `json:"exitCode"`
					Reason   string `json:"reason"`
				} `json:"terminated"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// Run checks image. A tag is first resolved by the Trivy scan (its
// RepoDigests), then the signatures are verified on that digest, so the
// scan, the signature check and the rollout (Report.PinnedImage) all name
// the same image even if the tag moves. A digest reference is checked in
// one pod. VulnSummary.Digest is the pinned reference.
func (r *PodRunner) Run(ctx context.Context, image string, p Policy) (VulnSummary, SignatureResult, error) {
	var vs VulnSummary
	sig := SignatureResult{Checked: p.VerifiesSignatures()}
	if r == nil || r.Do == nil {
		return vs, sig, ErrNoScanner
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	im := r.images(ctx)
	sign := len(signers(p)) > 0

	pinned := image
	logs, exit, err := r.runPod(ctx, image, p, im, true, sign && Pinned(image))
	if err != nil {
		return vs, sig, err
	}
	if exit["trivy"] != 0 {
		return vs, sig, fmt.Errorf("trivy exited %d: %s", exit["trivy"], tail(logs["trivy"]))
	}
	if vs, err = ParseTrivy(logs["trivy"]); err != nil {
		return vs, sig, err
	}
	if !Pinned(image) {
		if pinned = Pin(image, vs.Digest); pinned == "" {
			return vs, sig, fmt.Errorf("trivy reported no digest for %s; cannot pin the image", image)
		}
		if sign {
			if logs, exit, err = r.runPod(ctx, pinned, p, im, false, true); err != nil {
				return vs, sig, err
			}
		}
	}
	vs.Digest = pinned
	var details []string
	for _, s := range signers(p) {
		ok, subject, detail := ParseCosign(logs[s.container], exit[s.container])
		if ok {
			sig.Verified, sig.Signer, sig.Detail = true, s.label, ""
			if subject != "" {
				sig.Signer = s.label + " (" + subject + ")"
			}
			break
		}
		details = append(details, s.label+": "+detail)
	}
	if !sig.Verified && len(details) > 0 {
		sig.Detail = strings.Join(details, "; ")
	}
	return vs, sig, nil
}

// runPod runs one scan pod (Trivy and/or Cosign containers) to completion
// and returns every container's log and exit code.
func (r *PodRunner) runPod(ctx context.Context, image string, p Policy, im Images, scan, verify bool) (map[string][]byte, map[string]int, error) {
	poll := r.Poll
	if poll == 0 {
		poll = 3 * time.Second
	}
	server := r.TrivyServer
	if server == "" {
		server = TrivyServerURL
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := "booty-imagecheck-" + hex.EncodeToString(suffix)
	ns := r.ns()
	manifest, err := podManifest(name, ns, image, server, p, im, scan, verify)
	if err != nil {
		return nil, nil, err
	}
	var want []string
	if scan {
		want = append(want, "trivy")
	}
	if verify {
		for _, s := range signers(p) {
			want = append(want, s.container)
		}
	}
	base := "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods"
	if err := r.send(ctx, http.MethodPost, base, manifest); err != nil {
		return nil, nil, fmt.Errorf("creating scan pod: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer dcancel()
		_ = r.send(dctx, http.MethodDelete, base+"/"+name, nil)
	}()

	exit := map[string]int{}
	for {
		var st podStatus
		if err := r.get(ctx, base+"/"+name, &st); err != nil {
			return nil, nil, err
		}
		for _, c := range st.Status.ContainerStatuses {
			if !slices.Contains(want, c.Name) {
				continue
			}
			if t := c.State.Terminated; t != nil {
				exit[c.Name] = t.ExitCode
			}
			if w := c.State.Waiting; w != nil && (strings.Contains(w.Reason, "ImagePull") || w.Reason == "ErrImageNeverPull" || w.Reason == "InvalidImageName") {
				return nil, nil, fmt.Errorf("scan pod: %s %s: %s", c.Name, w.Reason, w.Message)
			}
		}
		if len(exit) >= len(want) {
			break
		}
		if st.Status.Phase == "Failed" && len(st.Status.ContainerStatuses) == 0 {
			return nil, nil, fmt.Errorf("scan pod failed: %s %s", st.Status.Reason, st.Status.Message)
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("scan pod: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
	logs := map[string][]byte{}
	for _, c := range want {
		var b []byte
		_ = r.get(ctx, base+"/"+name+"/log?container="+url.QueryEscape(c), &b)
		logs[c] = b
	}
	return logs, exit, nil
}

// Pinned reports whether image is a digest reference.
func Pinned(image string) bool { return strings.Contains(image, "@sha256:") }

// Repository is image without its tag or digest.
func Repository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if c := strings.LastIndex(image, ":"); c > strings.LastIndex(image, "/") {
		image = image[:c]
	}
	return image
}

// Pin returns image's repository at the digest of digestRef
// ("repo@sha256:..."), or "" without a sha256 digest.
func Pin(image, digestRef string) string {
	_, d, ok := strings.Cut(digestRef, "@")
	if !ok || !strings.HasPrefix(d, "sha256:") || len(d) <= len("sha256:") {
		return ""
	}
	return Repository(image) + "@" + d
}

// anchor makes re match the whole certificate identity: an unanchored
// regexp would accept any identity containing it.
func anchor(re string) string {
	if !strings.HasPrefix(re, "^") {
		re = "^(?:" + re + ")"
	}
	if !strings.HasSuffix(re, "$") {
		re += "$"
	}
	return re
}
