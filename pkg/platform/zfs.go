package platform

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
)

// ZFSNodeLabel selects the nodes booty-zfs-agent runs on. Booty sets it at
// enroll for hosts with the zfs extension.
const ZFSNodeLabel = "booty.dev/zfs"

// ZFSNamespace is where the agent runs.
const ZFSNamespace = "booty-zfs"

//go:embed manifests/zfs/crds/*.yaml
var zfsCRDs embed.FS

// RenderZFSFiles renders the ZFS GitOps directory: CRDs, RBAC, the agent
// DaemonSet and, with Prometheus monitoring, a ServiceMonitor and rules.
func RenderZFSFiles(repoURL, image string, st State) map[string][]byte {
	files := map[string][]byte{
		"argocd-apps/zfs.yaml": []byte(renderDirectoryApp("booty-zfs", ZFSNamespace, repoURL, "zfs")),
		"zfs/agent.yaml":       []byte(renderZFSAgent(image)),
	}
	ents, _ := fs.ReadDir(zfsCRDs, "manifests/zfs/crds")
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := zfsCRDs.ReadFile(path.Join("manifests/zfs/crds", n))
		files["zfs/crds/"+n] = b
	}
	if st.Monitoring == MonitoringPrometheus {
		files["zfs/monitoring.yaml"] = []byte(renderZFSMonitoring())
	}
	return files
}

func renderZFSAgent(image string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
  labels:
    pod-security.kubernetes.io/enforce: privileged
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: booty-zfs-agent
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: booty-zfs-agent
rules:
  - apiGroups: ["storage.bluefin.io"]
    resources: ["zfsblockdevices", "zfspools", "zfsdatasets"]
    verbs: ["get", "list", "watch", "create", "patch"]
  - apiGroups: ["storage.bluefin.io"]
    resources: ["zfsblockdevices/status", "zfspools/status", "zfsdatasets/status", "zfsjobs/status", "zfssnapshotpolicies/status", "zfsreplicationpipelines/status"]
    verbs: ["get", "patch"]
  - apiGroups: ["storage.bluefin.io"]
    resources: ["zfsjobs", "zfssnapshotpolicies", "zfsreplicationpipelines"]
    verbs: ["get", "list", "watch"]
  # CSI quiesce hooks and replication target node addresses.
  - apiGroups: [""]
    resources: ["persistentvolumes", "nodes", "pods"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["pods/exec"]
    verbs: ["create", "get"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["create", "patch"]
---
# Dataset key Secrets (kubernetes-secret, passphrase) live in the agent's
# namespace only.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: booty-zfs-agent-keys
  namespace: %[1]s
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: booty-zfs-agent-keys
  namespace: %[1]s
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: booty-zfs-agent-keys
subjects:
  - kind: ServiceAccount
    name: booty-zfs-agent
    namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: booty-zfs-agent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: booty-zfs-agent
subjects:
  - kind: ServiceAccount
    name: booty-zfs-agent
    namespace: %[1]s
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: booty-zfs-agent
  namespace: %[1]s
  labels:
    app.kubernetes.io/name: booty-zfs-agent
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: booty-zfs-agent
  updateStrategy:
    type: RollingUpdate
  template:
    metadata:
      labels:
        app.kubernetes.io/name: booty-zfs-agent
    spec:
      serviceAccountName: booty-zfs-agent
      hostPID: true
      priorityClassName: system-node-critical
      nodeSelector:
        %[2]s: "true"
      tolerations:
        - operator: Exists
      containers:
        - name: agent
          image: %[3]s
          command: ["/booty-zfs-agent"]
          args: ["--host-root=/proc/1/root", "--listen=:9850"]
          env:
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
          securityContext:
            privileged: true
            runAsUser: 0
          ports:
            - name: metrics
              containerPort: 9850
          livenessProbe:
            httpGet: {path: /healthz, port: metrics}
          readinessProbe:
            httpGet: {path: /readyz, port: metrics}
            periodSeconds: 30
            timeoutSeconds: 10
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {memory: 128Mi}
---
apiVersion: v1
kind: Service
metadata:
  name: booty-zfs-agent
  namespace: %[1]s
  labels:
    app.kubernetes.io/name: booty-zfs-agent
spec:
  clusterIP: None
  selector:
    app.kubernetes.io/name: booty-zfs-agent
  ports:
    - name: metrics
      port: 9850
`, ZFSNamespace, ZFSNodeLabel, image)
}

func renderZFSMonitoring() string {
	return fmt.Sprintf(`apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: booty-zfs-agent
  namespace: %[1]s
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: booty-zfs-agent
  endpoints:
    - port: metrics
      interval: 60s
---
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: booty-zfs
  namespace: %[1]s
  labels:
    booty.homelab/rule-pack: zfs
spec:
  groups:
    - name: booty.zfs
      rules:
        - alert: ZFSPoolDegraded
          expr: max by (node, pool) (booty_zfs_pool_health{state!="ONLINE"}) == 1
          for: 5m
          labels:
            severity: critical
          annotations:
            summary: "ZFS pool {{ $labels.pool }} on {{ $labels.node }} is not ONLINE"
        - alert: ZFSPoolNearlyFull
          expr: booty_zfs_pool_capacity_percent > 80
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "ZFS pool {{ $labels.pool }} on {{ $labels.node }} is {{ $value }}%% full"
        - alert: ZFSDiskSMARTFailing
          expr: booty_zfs_disk_smart_passed == 0
          for: 5m
          labels:
            severity: critical
          annotations:
            summary: "SMART health check failed for {{ $labels.device }} on {{ $labels.node }}"
        - alert: ZFSScrubOverdue
          expr: time() - max by (node, pool) (booty_zfs_pool_scan_end_timestamp_seconds{function="scrub"}) > 35 * 86400
          for: 1h
          labels:
            severity: warning
          annotations:
            summary: "ZFS pool {{ $labels.pool }} on {{ $labels.node }} has not been scrubbed for over 35 days"
        - alert: ZFSAgentReconcileFailing
          expr: booty_zfs_reconcile_success == 0
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "booty-zfs-agent on {{ $labels.node }} is failing to reconcile"
        - alert: ZFSSnapshotPolicyFailing
          expr: booty_zfs_snapshot_policy_success == 0
          for: 30m
          labels:
            severity: warning
          annotations:
            summary: "ZFS snapshot policy {{ $labels.namespace }}/{{ $labels.policy }} on {{ $labels.node }} is failing"
        - alert: ZFSReplicationRPOBreached
          expr: booty_zfs_replication_rpo_breached == 1
          for: 10m
          labels:
            severity: critical
          annotations:
            summary: "ZFS replication {{ $labels.namespace }}/{{ $labels.pipeline }} has breached its RPO target"
`, ZFSNamespace)
}
