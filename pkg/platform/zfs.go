package platform

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ZFSNodeLabel selects the nodes booty-zfs-agent runs on. A netbooted host
// with the zfs extension gets it from the node configuration Booty serves
// (kubelet --node-labels or the k0s flags), and `bootyctl up` and
// `bootyctl join` set it on a host with ZFS (see --zfs).
const ZFSNodeLabel = "booty.dev/zfs"

// ZFSNodeLabelPair is ZFSNodeLabel set, as a key=value label.
const ZFSNodeLabelPair = ZFSNodeLabel + "=true"

// ZFSNamespace is where the agent runs.
const ZFSNamespace = "booty-zfs"

var zfsComponentRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// zfsReservedPoolRe matches names zpool reserves for vdev types.
var zfsReservedPoolRe = regexp.MustCompile(`^((mirror|raidz|draid|spare|c[0-9]).*|log)$`)

// ValidateZFSDatasetName checks name against ZFS dataset naming rules
// (pool[/component...]; components [A-Za-z0-9_.:-], pool starting with a
// letter and not a reserved vdev word; at most 255 bytes) without
// snapshot (@) or bookmark (#) suffixes.
func ValidateZFSDatasetName(field, name string) error {
	bad := func(why string) error { return fmt.Errorf("invalid %s %q: %s", field, name, why) }
	if name == "" {
		return bad("empty")
	}
	if len(name) > 255 {
		return bad("longer than 255 bytes")
	}
	parts := strings.Split(name, "/")
	for i, c := range parts {
		if c == "" {
			return bad("empty path component")
		}
		if c == "." || c == ".." {
			return bad("'.' and '..' components are not allowed")
		}
		if !zfsComponentRe.MatchString(c) {
			return bad("components may only contain letters, digits, '_', '-', '.', ':'")
		}
		if i == 0 {
			if c[0] < 'A' || (c[0] > 'Z' && c[0] < 'a') || c[0] > 'z' {
				return bad("pool name must start with a letter")
			}
			if zfsReservedPoolRe.MatchString(c) {
				return bad("pool name begins with a reserved word")
			}
		}
	}
	return nil
}

//go:embed manifests/zfs/crds/*.yaml
var zfsCRDs embed.FS

// ZFSAgentSuffix turns a Booty image tag into the tag of the ZFS agent
// image built from the same commit: the Dockerfile's zfs-agent target,
// which ships smartmontools. CI publishes both under every tag.
const ZFSAgentSuffix = "-zfs-agent"

// ZFSAgentImage returns the ZFS agent image for the Booty image ref image:
// the same repository, with ZFSAgentSuffix appended to the tag. It returns
// image unchanged, so that the agent runs the Booty image and uses the
// host's smartctl, for:
//   - a :latest or untagged ref, because only stable releases publish
//     latest-zfs-agent, while main and dev builds default to :latest;
//   - a digest-pinned ref, because the agent image's digest differs and
//     cannot be derived;
//   - a ref whose tag the suffix would make longer than 128 characters;
//   - a ref the suffix would make longer than 512 characters.
func ZFSAgentImage(image string) string {
	if strings.Contains(image, "@") {
		return image
	}
	// No tag: no colon after the last slash. A registry port is not a tag.
	i := strings.LastIndex(image, ":")
	if i <= strings.LastIndex(image, "/") {
		return image
	}
	name, tag := image[:i], image[i+1:]
	if tag == "latest" || len(tag)+len(ZFSAgentSuffix) > 128 || len(image)+len(ZFSAgentSuffix) > 512 {
		return image
	}
	return name + ":" + tag + ZFSAgentSuffix
}

// RenderZFSFiles renders the ZFS GitOps directory: CRDs, RBAC, the agent
// DaemonSet and, with Prometheus monitoring, a ServiceMonitor and rules.
// image is the Booty image; the DaemonSet runs ZFSAgentImage(image).
func RenderZFSFiles(repoURL, image string, st State) map[string][]byte {
	files := map[string][]byte{
		"argocd-apps/zfs.yaml": []byte(renderZFSApp(repoURL)),
		"zfs/agent.yaml":       []byte(renderZFSAgent(ZFSAgentImage(image))),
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

// ZFSAppName is the Argo CD Application syncing zfs/ (recursively: CRDs
// under zfs/crds, desired-state objects Booty commits under
// ZFSResourcesDir).
const ZFSAppName = "booty-zfs"

// ZFSResourcesDir is where Booty commits GitOps-managed ZFS objects.
const ZFSResourcesDir = "zfs/resources"

func renderZFSApp(repoURL string) string {
	return strings.Replace(renderDirectoryApp(ZFSAppName, ZFSNamespace, repoURL, "zfs"),
		"    path: zfs\n", "    path: zfs\n    directory:\n      recurse: true\n", 1)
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
          # Not the default /dev/termination-log: /dev is the host's.
          terminationMessagePath: /tmp/termination-log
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
          volumeMounts:
            - name: browse-token
              mountPath: /var/run/booty-zfs-agent
              readOnly: true
            - name: dev
              mountPath: /dev
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {memory: 128Mi}
      volumes:
        # Created by Booty (never committed to Git); optional so the agent
        # starts before it exists, with snapshot browsing disabled.
        - name: browse-token
          secret:
            secretName: %[4]s
            optional: true
        # The host's /dev, for the image's smartctl: it opens the disks by
        # the host's by-id paths (udev creates those links only on the
        # host) and sees disks plugged in after the pod started.
        - name: dev
          hostPath: {path: /dev, type: Directory}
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
`, ZFSNamespace, ZFSNodeLabel, image, ZFSAgentTokenSecret)
}

// ZFSAgentTokenSecret holds the token Booty sends to the agents' snapshot
// browse endpoints (key "token").
const ZFSAgentTokenSecret = "booty-zfs-agent-token"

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
