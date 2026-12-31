package k8s_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

func TestResourcePath(t *testing.T) {
	cases := []struct {
		apiVersion, kind, ns, name string
		want                       string
	}{
		{"v1", "Namespace", "", "local-path-storage", "/api/v1/namespaces/local-path-storage"},
		{"v1", "ConfigMap", "kube-system", "cfg", "/api/v1/namespaces/kube-system/configmaps/cfg"},
		{"v1", "Secret", "", "my-sec", "/api/v1/namespaces/default/secrets/my-sec"},
		{"storage.k8s.io/v1", "StorageClass", "", "local-path", "/apis/storage.k8s.io/v1/storageclasses/local-path"},
		{"apps/v1", "Deployment", "local-path-storage", "local-path-provisioner", "/apis/apps/v1/namespaces/local-path-storage/deployments/local-path-provisioner"},
		{"argoproj.io/v1alpha1", "Application", "argocd", "homelab-apps", "/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/homelab-apps"},
		{"monitoring.coreos.com/v1alpha1", "AlertmanagerConfig", "monitoring", "discord", "/apis/monitoring.coreos.com/v1alpha1/namespaces/monitoring/alertmanagerconfigs/discord"},
	}
	for _, tc := range cases {
		got, err := k8s.ResourcePath(tc.apiVersion, tc.kind, tc.ns, tc.name)
		if err != nil {
			t.Fatalf("%s/%s: %v", tc.apiVersion, tc.kind, err)
		}
		if got != tc.want {
			t.Errorf("%s/%s: got %q, want %q", tc.apiVersion, tc.kind, got, tc.want)
		}
	}
	if _, err := k8s.ResourcePath("unknown.io/v1", "Widget", "ns", "w"); err == nil {
		t.Fatal("expected error for unknown resource")
	}
}

func TestApplyYAMLMultiDoc(t *testing.T) {
	api, client, _ := fake.New(t)
	manifest := `
---
# Comment-only leading document
---
apiVersion: v1
kind: Namespace
metadata:
  name: local-path-storage
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: local-path
  annotations:
    storageclass.kubernetes.io/is-default-class: "true"
provisioner: rancher.io/local-path
`
	if err := client.ApplyYAML(context.Background(), []byte(manifest), ""); err != nil {
		t.Fatalf("ApplyYAML: %v", err)
	}
	if len(api.Applied["/api/v1/namespaces/local-path-storage"]) != 1 {
		t.Fatalf("expected namespace applied, got %v", api.Applied)
	}
	if len(api.Applied["/apis/storage.k8s.io/v1/storageclasses/local-path"]) != 1 {
		t.Fatalf("expected storageclass applied, got %v", api.Applied)
	}
}

func TestSecretCRUD(t *testing.T) {
	_, client, _ := fake.New(t)
	ctx := context.Background()
	err := client.UpsertSecret(ctx, k8s.Secret{
		Namespace: "gitea",
		Name:      "gitea-admin",
		Labels:    map[string]string{"app.kubernetes.io/managed-by": "booty"},
		Data: map[string][]byte{
			"username": []byte("gitea_admin"),
			"password": []byte("s3cr3t"),
		},
	})
	if err != nil {
		t.Fatalf("UpsertSecret: %v", err)
	}
	got, err := client.GetSecret(ctx, "gitea", "gitea-admin")
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if string(got.Data["username"]) != "gitea_admin" || string(got.Data["password"]) != "s3cr3t" {
		t.Fatalf("unexpected secret data: %+v", got.Data)
	}
	if err := client.DeleteSecret(ctx, "gitea", "gitea-admin"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}
	if _, err := client.GetSecret(ctx, "gitea", "gitea-admin"); !k8s.IsNotFound(err) {
		t.Fatalf("expected not found after delete, got %v", err)
	}
}

func TestSetControlPlaneTaint(t *testing.T) {
	api, client, _ := fake.New(t)
	api.Set("/api/v1/nodes/node1", []byte(`{
		"metadata": {"name": "node1"},
		"spec": {
			"taints": [
				{"key": "custom/keep", "value": "1", "effect": "NoSchedule"}
			]
		}
	}`))
	ctx := context.Background()
	if err := client.SetControlPlaneTaint(ctx, "node1", true); err != nil {
		t.Fatalf("add taint: %v", err)
	}
	patches := api.Patches["/api/v1/nodes/node1"]
	if len(patches) != 1 {
		t.Fatalf("expected 1 patch, got %d", len(patches))
	}
	var p1 struct {
		Spec struct {
			Taints []k8s.Taint `json:"taints"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(patches[0]), &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.Spec.Taints) != 2 || p1.Spec.Taints[1].Key != "node-role.kubernetes.io/control-plane" {
		t.Fatalf("unexpected taints after add: %+v", p1.Spec.Taints)
	}

	api.Set("/api/v1/nodes/node1", []byte(`{
		"metadata": {"name": "node1"},
		"spec": {
			"taints": [
				{"key": "node-role.kubernetes.io/control-plane", "effect": "NoSchedule"},
				{"key": "node-role.kubernetes.io/master", "effect": "NoExecute"}
			]
		}
	}`))
	if err := client.SetControlPlaneTaint(ctx, "node1", false); err != nil {
		t.Fatalf("remove taint: %v", err)
	}
	if !strings.Contains(api.Patches["/api/v1/nodes/node1"][1], `"taints":null`) {
		t.Fatalf("expected null taints when all removed, got %s", api.Patches["/api/v1/nodes/node1"][1])
	}
}

func TestReadyz(t *testing.T) {
	_, client, _ := fake.New(t)
	if err := client.Readyz(context.Background()); err != nil {
		t.Fatalf("Readyz: %v", err)
	}
}

func TestSetNodeLabel(t *testing.T) {
	api, client, _ := fake.New(t)
	ctx := context.Background()
	v := "true"
	if err := client.SetNodeLabel(ctx, "node1", "booty.dev/zfs", &v); err != nil {
		t.Fatalf("set label: %v", err)
	}
	if err := client.SetNodeLabel(ctx, "node1", "booty.dev/zfs", nil); err != nil {
		t.Fatalf("remove label: %v", err)
	}
	want := []string{`{"metadata":{"labels":{"booty.dev/zfs":"true"}}}`, `{"metadata":{"labels":{"booty.dev/zfs":null}}}`}
	if got := api.Patches["/api/v1/nodes/node1"]; !slices.Equal(got, want) {
		t.Errorf("patches = %q, want %q", got, want)
	}
	api.Fail = http.StatusNotFound
	if err := client.SetNodeLabel(ctx, "node9", "booty.dev/zfs", &v); !k8s.IsNotFound(err) {
		t.Errorf("label a missing node: %v, want ErrNotFound", err)
	}
}
