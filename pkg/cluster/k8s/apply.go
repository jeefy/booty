package k8s

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultFieldManager identifies Booty as the Server-Side Apply owner.
	DefaultFieldManager = "booty"

	// Kubernetes Server-Side Apply only accepts application/apply-patch+yaml
	// (valid JSON is accepted as YAML 1.2).
	applyYAMLContentType = "application/apply-patch+yaml"
)

// resourceMeta maps a Kubernetes (apiVersion, kind) pair to its plural
// resource name and whether it is namespaced.
type resourceSpec struct {
	plural     string
	namespaced bool
}

var knownResources = map[string]resourceSpec{
	// Core v1
	"v1/Namespace":             {plural: "namespaces", namespaced: false},
	"v1/Node":                  {plural: "nodes", namespaced: false},
	"v1/PersistentVolume":      {plural: "persistentvolumes", namespaced: false},
	"v1/ConfigMap":             {plural: "configmaps", namespaced: true},
	"v1/Secret":                {plural: "secrets", namespaced: true},
	"v1/Service":               {plural: "services", namespaced: true},
	"v1/ServiceAccount":        {plural: "serviceaccounts", namespaced: true},
	"v1/PersistentVolumeClaim": {plural: "persistentvolumeclaims", namespaced: true},
	"v1/Pod":                   {plural: "pods", namespaced: true},
	"v1/Event":                 {plural: "events", namespaced: true},

	// apps/v1
	"apps/v1/Deployment":  {plural: "deployments", namespaced: true},
	"apps/v1/DaemonSet":   {plural: "daemonsets", namespaced: true},
	"apps/v1/StatefulSet": {plural: "statefulsets", namespaced: true},

	// batch/v1
	"batch/v1/Job":     {plural: "jobs", namespaced: true},
	"batch/v1/CronJob": {plural: "cronjobs", namespaced: true},

	// rbac.authorization.k8s.io/v1
	"rbac.authorization.k8s.io/v1/ClusterRole":        {plural: "clusterroles", namespaced: false},
	"rbac.authorization.k8s.io/v1/ClusterRoleBinding": {plural: "clusterrolebindings", namespaced: false},
	"rbac.authorization.k8s.io/v1/Role":               {plural: "roles", namespaced: true},
	"rbac.authorization.k8s.io/v1/RoleBinding":        {plural: "rolebindings", namespaced: true},

	// storage.k8s.io/v1
	"storage.k8s.io/v1/StorageClass": {plural: "storageclasses", namespaced: false},

	// networking.k8s.io/v1
	"networking.k8s.io/v1/Ingress":       {plural: "ingresses", namespaced: true},
	"networking.k8s.io/v1/NetworkPolicy": {plural: "networkpolicies", namespaced: true},

	// policy/v1 & autoscaling/v2
	"policy/v1/PodDisruptionBudget":                                  {plural: "poddisruptionbudgets", namespaced: true},
	"autoscaling/v2/HorizontalPodAutoscaler":                         {plural: "horizontalpodautoscalers", namespaced: true},
	"admissionregistration.k8s.io/v1/MutatingWebhookConfiguration":   {plural: "mutatingwebhookconfigurations", namespaced: false},
	"admissionregistration.k8s.io/v1/ValidatingWebhookConfiguration": {plural: "validatingwebhookconfigurations", namespaced: false},

	// apiextensions.k8s.io/v1
	"apiextensions.k8s.io/v1/CustomResourceDefinition": {plural: "customresourcedefinitions", namespaced: false},

	// argoproj.io/v1alpha1
	"argoproj.io/v1alpha1/Application":    {plural: "applications", namespaced: true},
	"argoproj.io/v1alpha1/ApplicationSet": {plural: "applicationsets", namespaced: true},
	"argoproj.io/v1alpha1/AppProject":     {plural: "appprojects", namespaced: true},

	// monitoring.coreos.com
	"monitoring.coreos.com/v1/PrometheusRule":           {plural: "prometheusrules", namespaced: true},
	"monitoring.coreos.com/v1/ServiceMonitor":           {plural: "servicemonitors", namespaced: true},
	"monitoring.coreos.com/v1alpha1/AlertmanagerConfig": {plural: "alertmanagerconfigs", namespaced: true},

	// gateway.networking.k8s.io/v1
	"gateway.networking.k8s.io/v1/GatewayClass": {plural: "gatewayclasses", namespaced: false},
	"gateway.networking.k8s.io/v1/Gateway":      {plural: "gateways", namespaced: true},
	"gateway.networking.k8s.io/v1/HTTPRoute":    {plural: "httproutes", namespaced: true},

	// cert-manager.io/v1
	"cert-manager.io/v1/ClusterIssuer": {plural: "clusterissuers", namespaced: false},
	"cert-manager.io/v1/Issuer":        {plural: "issuers", namespaced: true},
	"cert-manager.io/v1/Certificate":   {plural: "certificates", namespaced: true},

	// storage.bluefin.io/v1alpha1 (Booty's ZFS API)
	"storage.bluefin.io/v1alpha1/ZFSBlockDevice":         {plural: "zfsblockdevices", namespaced: false},
	"storage.bluefin.io/v1alpha1/ZFSPool":                {plural: "zfspools", namespaced: false},
	"storage.bluefin.io/v1alpha1/ZFSDataset":             {plural: "zfsdatasets", namespaced: false},
	"storage.bluefin.io/v1alpha1/ZFSSnapshotPolicy":      {plural: "zfssnapshotpolicies", namespaced: true},
	"storage.bluefin.io/v1alpha1/ZFSReplicationPipeline": {plural: "zfsreplicationpipelines", namespaced: true},
	"storage.bluefin.io/v1alpha1/ZFSJob":                 {plural: "zfsjobs", namespaced: true},

	// metallb.io/v1beta1
	"metallb.io/v1beta1/IPAddressPool":   {plural: "ipaddresspools", namespaced: true},
	"metallb.io/v1beta1/L2Advertisement": {plural: "l2advertisements", namespaced: true},
}

// ResourcePath returns the Kubernetes REST API path for a single named object
// (or its collection path when name is empty).
func ResourcePath(apiVersion, kind, namespace, name string) (string, error) {
	spec, ok := knownResources[apiVersion+"/"+kind]
	if !ok {
		return "", fmt.Errorf("unsupported Kubernetes resource %s %s", apiVersion, kind)
	}
	var prefix string
	if apiVersion == "v1" {
		prefix = "/api/v1"
	} else {
		prefix = "/apis/" + apiVersion
	}
	var b strings.Builder
	b.WriteString(prefix)
	if spec.namespaced {
		if namespace == "" {
			namespace = "default"
		}
		b.WriteString("/namespaces/")
		b.WriteString(url.PathEscape(namespace))
	}
	b.WriteByte('/')
	b.WriteString(spec.plural)
	if name != "" {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(name))
	}
	return b.String(), nil
}

// Readyz probes the API server's /readyz endpoint.
func (c *Client) Readyz(ctx context.Context) error {
	resp, err := c.api.Do(ctx, "GET", "/readyz", nil)
	if err != nil {
		return err
	}
	return Drain(resp)
}

// ApplyYAML applies every non-empty YAML document in manifest using
// Server-Side Apply (PATCH ...?fieldManager=<manager>&force=true).
func (c *Client) ApplyYAML(ctx context.Context, manifest []byte, fieldManager string) error {
	return c.ApplyYAMLInNamespace(ctx, manifest, "", fieldManager)
}

// ApplyYAMLInNamespace applies every non-empty YAML document in manifest using
// Server-Side Apply, defaulting metadata.namespace to defaultNamespace for
// namespaced resources that omit it (matching `kubectl apply -n <ns>`).
func (c *Client) ApplyYAMLInNamespace(ctx context.Context, manifest []byte, defaultNamespace, fieldManager string) error {
	if fieldManager == "" {
		fieldManager = DefaultFieldManager
	}
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	docIdx := 0
	for {
		var obj map[string]any
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("decoding YAML document %d: %w", docIdx, err)
		}
		docIdx++
		if len(obj) == 0 {
			continue
		}
		if err := c.applyObjectMap(ctx, obj, defaultNamespace, fieldManager); err != nil {
			return err
		}
	}
}

func (c *Client) applyObjectMap(ctx context.Context, obj map[string]any, defaultNamespace, fieldManager string) error {
	apiVersion, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	namespace, _ := meta["namespace"].(string)
	if apiVersion == "" || kind == "" || name == "" {
		return fmt.Errorf("manifest missing apiVersion, kind or metadata.name (%s/%s %q)", apiVersion, kind, name)
	}
	spec, ok := knownResources[apiVersion+"/"+kind]
	if !ok {
		return fmt.Errorf("unsupported Kubernetes resource %s %s", apiVersion, kind)
	}
	if spec.namespaced && namespace == "" && defaultNamespace != "" {
		namespace = defaultNamespace
		meta["namespace"] = defaultNamespace
	}
	path, err := ResourcePath(apiVersion, kind, namespace, name)
	if err != nil {
		return err
	}
	body, err := yaml.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshalling %s/%s: %w", kind, name, err)
	}
	return c.ApplyRaw(ctx, path, body, applyYAMLContentType, fieldManager)
}

// HasCRD checks whether a CustomResourceDefinition exists in the cluster.
func (c *Client) HasCRD(ctx context.Context, name string) (bool, error) {
	path, err := ResourcePath("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name)
	if err != nil {
		return false, err
	}
	var obj map[string]any
	if err := c.GetResource(ctx, path, &obj); err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ApplyRaw sends a Server-Side Apply PATCH directly to path.
func (c *Client) ApplyRaw(ctx context.Context, path string, body []byte, contentType, fieldManager string) error {
	if fieldManager == "" {
		fieldManager = DefaultFieldManager
	}
	if contentType == "" {
		contentType = applyYAMLContentType
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	target := path + sep + "fieldManager=" + url.QueryEscape(fieldManager) + "&force=true"
	resp, err := c.api.Do(ctx, "PATCH", target, body, contentType)
	if err != nil {
		return fmt.Errorf("applying %s: %w", path, err)
	}
	if err := Drain(resp); err != nil {
		return fmt.Errorf("applying %s: %w", path, err)
	}
	return nil
}

// CreateResource POSTs a JSON object to a collection path.
func (c *Client) CreateResource(ctx context.Context, path string, body []byte) error {
	resp, err := c.api.Do(ctx, "POST", path, body, "application/json")
	if err != nil {
		return fmt.Errorf("creating in %s: %w", path, err)
	}
	if err := Drain(resp); err != nil {
		return fmt.Errorf("creating in %s: %w", path, err)
	}
	return nil
}

// GetResource fetches a single JSON resource from path into dst.
func (c *Client) GetResource(ctx context.Context, path string, dst any) error {
	if err := c.api.Decode(ctx, "GET", path, nil, dst, itemLimit); err != nil {
		return fmt.Errorf("getting %s: %w", path, err)
	}
	return nil
}

// ListResources fetches a JSON list resource from path into dst.
func (c *Client) ListResources(ctx context.Context, path string, dst any) error {
	if err := c.api.Decode(ctx, "GET", path, nil, dst, listLimit); err != nil {
		return fmt.Errorf("listing %s: %w", path, err)
	}
	return nil
}

// DeleteResource deletes the object at path; a missing object (404) is not an error.
func (c *Client) DeleteResource(ctx context.Context, path string) error {
	resp, err := c.api.Do(ctx, "DELETE", path, nil)
	if err != nil {
		return fmt.Errorf("deleting %s: %w", path, err)
	}
	if err := Drain(resp); err != nil && !IsNotFound(err) {
		return fmt.Errorf("deleting %s: %w", path, err)
	}
	return nil
}

// Secret is a Kubernetes v1 Secret payload with decoded data values.
type Secret struct {
	Namespace string
	Name      string
	Type      string
	Labels    map[string]string
	Data      map[string][]byte
}

type rawSecret struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   rawSecretMeta     `json:"metadata"`
	Type       string            `json:"type,omitempty"`
	Data       map[string]string `json:"data,omitempty"`
}

type rawSecretMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// GetSecret fetches namespace/name and base64-decodes its data keys.
func (c *Client) GetSecret(ctx context.Context, namespace, name string) (Secret, error) {
	path, err := ResourcePath("v1", "Secret", namespace, name)
	if err != nil {
		return Secret{}, err
	}
	var raw rawSecret
	if err := c.GetResource(ctx, path, &raw); err != nil {
		return Secret{}, err
	}
	out := Secret{
		Namespace: namespace,
		Name:      name,
		Type:      raw.Type,
		Labels:    raw.Metadata.Labels,
		Data:      make(map[string][]byte, len(raw.Data)),
	}
	for k, v := range raw.Data {
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return Secret{}, fmt.Errorf("decoding secret %s/%s key %q: %w", namespace, name, k, err)
		}
		out.Data[k] = decoded
	}
	return out, nil
}

// UpsertSecret creates or updates a Secret using Server-Side Apply.
func (c *Client) UpsertSecret(ctx context.Context, s Secret) error {
	if s.Namespace == "" || s.Name == "" {
		return errors.New("secret requires namespace and name")
	}
	encoded := make(map[string]string, len(s.Data))
	for k, v := range s.Data {
		encoded[k] = base64.StdEncoding.EncodeToString(v)
	}
	secretType := s.Type
	if secretType == "" {
		secretType = "Opaque"
	}
	raw := rawSecret{
		APIVersion: "v1",
		Kind:       "Secret",
		Metadata: rawSecretMeta{
			Name:      s.Name,
			Namespace: s.Namespace,
			Labels:    s.Labels,
		},
		Type: secretType,
		Data: encoded,
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	path, err := ResourcePath("v1", "Secret", s.Namespace, s.Name)
	if err != nil {
		return err
	}
	return c.ApplyRaw(ctx, path, body, applyYAMLContentType, DefaultFieldManager)
}

// DeleteSecret deletes namespace/name; missing Secrets are ignored.
func (c *Client) DeleteSecret(ctx context.Context, namespace, name string) error {
	path, err := ResourcePath("v1", "Secret", namespace, name)
	if err != nil {
		return err
	}
	return c.DeleteResource(ctx, path)
}

// Taint is a Kubernetes node taint.
type Taint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

const (
	controlPlaneTaintKey = "node-role.kubernetes.io/control-plane"
	legacyMasterTaintKey = "node-role.kubernetes.io/master"
)

// SetControlPlaneTaint adds or removes the standard NoSchedule control-plane
// taint on nodeName while preserving any other taints on the node.
func (c *Client) SetControlPlaneTaint(ctx context.Context, nodeName string, tainted bool) error {
	path := "/api/v1/nodes/" + url.PathEscape(nodeName)
	var current struct {
		Spec struct {
			Taints []Taint `json:"taints"`
		} `json:"spec"`
	}
	if err := c.GetResource(ctx, path, &current); err != nil {
		return err
	}
	filtered := make([]Taint, 0, len(current.Spec.Taints)+1)
	for _, t := range current.Spec.Taints {
		if t.Key == controlPlaneTaintKey && t.Effect == "NoSchedule" {
			continue
		}
		if !tainted && t.Key == legacyMasterTaintKey && (t.Effect == "NoSchedule" || t.Effect == "NoExecute") {
			continue
		}
		filtered = append(filtered, t)
	}
	if tainted {
		filtered = append(filtered, Taint{Key: controlPlaneTaintKey, Effect: "NoSchedule"})
	}
	// JSON merge patch replaces spec.taints cleanly (including setting it to null
	// when removing the last taint, which strategic-merge-patch can retain).
	var patchVal any = filtered
	if len(filtered) == 0 {
		patchVal = nil
	}
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"taints": patchVal}})
	if err != nil {
		return err
	}
	resp, err := c.api.Do(ctx, "PATCH", path, body, "application/merge-patch+json")
	if err != nil {
		return fmt.Errorf("patching taints on node %s: %w", nodeName, err)
	}
	if err := Drain(resp); err != nil {
		return fmt.Errorf("patching taints on node %s: %w", nodeName, err)
	}
	return nil
}

// SetNodeLabel sets label key on nodeName to *value, or removes it when
// value is nil, with a JSON merge patch that leaves every other label
// alone. A missing node is ErrNotFound.
func (c *Client) SetNodeLabel(ctx context.Context, nodeName, key string, value *string) error {
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]*string{key: value}}})
	if err != nil {
		return err
	}
	resp, err := c.api.Do(ctx, "PATCH", "/api/v1/nodes/"+url.PathEscape(nodeName), body, "application/merge-patch+json")
	if err != nil {
		return fmt.Errorf("labelling node %s: %w", nodeName, err)
	}
	if err := Drain(resp); err != nil {
		return fmt.Errorf("labelling node %s: %w", nodeName, err)
	}
	return nil
}
