package platform

import (
	"fmt"
	"strings"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/config"
)

// Paths used on OS-agnostic Linux hosts bootstrapped with `bootyctl up` /
// `bootyctl join`. Binary and node-health script paths depend on the host;
// see Layout.
const (
	DefaultDataDir   = "/var/lib/booty"
	DefaultEnvFile   = "/etc/booty/booty.env"
	BootyServiceUnit = "booty.service"
	NodeHealthUnit   = "booty-node-health.service"
	NodeHealthTimer  = "booty-node-health.timer"

	// LocalPathProvisionerVersion is pinned for deterministic day-0 storage.
	LocalPathProvisionerVersion = "v0.0.35"
	LocalPathImage              = "rancher/local-path-provisioner:" + LocalPathProvisionerVersion
	LocalPathHelperImage        = "busybox:1.37"
	// LocalPathStorageDir holds the local-path volumes. It sits next to
	// DefaultDataDir, not in it, so that no serving channel can reach the
	// volumes. Volumes made before the move stay in DefaultDataDir/local-path
	// (config.LocalPathDir), which is denied; the next bootyctl up or
	// bootstrap step 1 points new claims here.
	LocalPathStorageDir = "/var/lib/booty-local-path"
)

// SoloControllerUnit renders the systemd unit for a solo-mode (fleet-ready)
// k0s controller+worker node. It deliberately runs with etcd and
// `--enable-worker --no-taints` (never `--single`) so scaling from solo to
// fleet requires zero cluster rebuild. labels are the node labels kubelet
// registers the node with, such as booty.dev/zfs=true.
func SoloControllerUnit(k0sBin string, labels []string) string {
	if k0sBin == "" {
		k0sBin = UsrLocal.K0sBin()
	}
	return fmt.Sprintf(`[Unit]
Description=k0s Kubernetes Controller (Booty Homelab)
Documentation=https://docs.k0sproject.io
After=network-online.target
Wants=network-online.target

[Service]
Restart=always
RestartSec=10s
Delegate=yes
KillMode=process
LimitCORE=infinity
LimitNOFILE=infinity
LimitNPROC=infinity
TasksMax=infinity
OOMScoreAdjust=-999
ExecStart=%s controller -c %s --enable-worker --no-taints --disable-components=helm,autopilot%s

[Install]
WantedBy=multi-user.target
`, k0sBin, k0s.ConfigPath, k0s.LabelFlag(labels))
}

// WorkerUnit renders the systemd unit for an OS-agnostic Linux k0s worker
// joined via `bootyctl join`. labels are the node labels kubelet registers
// the node with, such as booty.dev/zfs=true.
func WorkerUnit(k0sBin string, labels []string) string {
	if k0sBin == "" {
		k0sBin = UsrLocal.K0sBin()
	}
	return fmt.Sprintf(`[Unit]
Description=k0s Kubernetes Worker (Booty Fleet)
Documentation=https://docs.k0sproject.io
After=network-online.target
Wants=network-online.target

[Service]
Restart=always
RestartSec=10s
Delegate=yes
KillMode=process
LimitCORE=infinity
LimitNOFILE=infinity
LimitNPROC=infinity
TasksMax=infinity
OOMScoreAdjust=-999
ExecStart=%s worker --token-file %s%s

[Install]
WantedBy=multi-user.target
`, k0sBin, k0s.TokenPath, k0s.LabelFlag(labels))
}

// BootyServiceConfig holds the runtime parameters rendered into /etc/booty/booty.env
// for booty.service on a solo/fleet control-plane host.
type BootyServiceConfig struct {
	DataDir              string
	ServerIP             string
	HTTPPort             int
	ControlPlaneEndpoint string
	CNI                  string
	PlatformMode         Mode
	K0sVersion           string
}

// RenderBootyEnv formats /etc/booty/booty.env for systemd's EnvironmentFile=.
// bootyctl up merges it into an existing file with MergeBootyEnv.
func RenderBootyEnv(cfg BootyServiceConfig) string {
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	if cfg.HTTPPort == 0 {
		cfg.HTTPPort = 8080
	}
	if cfg.CNI == "" {
		cfg.CNI = cni.Cilium
	}
	if cfg.PlatformMode == "" {
		cfg.PlatformMode = ModeSolo
	}
	if cfg.K0sVersion == "" {
		cfg.K0sVersion = config.DefaultK0sVersion
	}
	ep := cfg.ControlPlaneEndpoint
	if ep == "" {
		ep = cfg.ServerIP
	}
	lines := []string{
		BootyEnvHeader,
		fmt.Sprintf("BOOTY_DATADIR=%s", cfg.DataDir),
		fmt.Sprintf("BOOTY_SERVERIP=%s", cfg.ServerIP),
		fmt.Sprintf("BOOTY_HTTPPORT=%d", cfg.HTTPPort),
		fmt.Sprintf("BOOTY_PLATFORM=%s", cfg.PlatformMode),
		"BOOTY_CLUSTERDISTRIBUTION=k0s",
		"BOOTY_CONTROLPLANE=managed",
		fmt.Sprintf("BOOTY_CONTROLPLANEENDPOINT=%s", ep),
		fmt.Sprintf("BOOTY_CNI=%s", cfg.CNI),
		fmt.Sprintf("BOOTY_K0SVERSION=%s", cfg.K0sVersion),
		fmt.Sprintf("BOOTY_GITEA_URL=%s", DefaultGiteaHostURL),
		// Disable OS image sync loops until PXE/netboot is explicitly enabled.
		"BOOTY_FLATCARCHANNEL=none",
		"BOOTY_COREOSCHANNEL=none",
	}
	return strings.Join(lines, "\n") + "\n"
}

// RenderBootyService renders /etc/systemd/system/booty.service.
func RenderBootyService(bootyBin, envFile string) string {
	if bootyBin == "" {
		bootyBin = UsrLocal.BootyBin()
	}
	if envFile == "" {
		envFile = DefaultEnvFile
	}
	return fmt.Sprintf(`[Unit]
Description=Booty Homelab Management Server
After=network-online.target %s
Wants=network-online.target %s

[Service]
Type=simple
EnvironmentFile=%s
ExecStart=%s
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
`, k0s.ControllerUnit, k0s.ControllerUnit, envFile, bootyBin)
}

// shellSingleQuote wraps s in POSIX single quotes, escaping embedded single
// quotes so Bash never expands $(...), backticks, or $VAR.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RenderNodeHealthScript renders the lightweight host-health reporter run on
// joined Linux workers every 5 minutes (POSTs to Booty's /health endpoint).
// It needs only bash, uname, systemctl and curl: image-based hosts such as
// Bluefin Server ship no awk.
func RenderNodeHealthScript(bootyURL, mac, hostname string) string {
	bootyURL = strings.TrimRight(bootyURL, "/")
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

BOOTY_URL=%s
MAC=%s
HOSTNAME_VAL=%s

KERNEL="$(uname -r)"

# Failed unit names, first field of each line, with bash builtins only. The
# if form matters: under set -e a [[ ]] && ... body ending on a blank line
# would make the loop return 1 and abort the script.
units=()
while read -r unit _; do
  if [[ -n "$unit" ]]; then
    units+=("$unit")
  fi
done < <(systemctl --failed --no-legend --plain 2>/dev/null || true)

# Build minimal JSON array of failed units without requiring jq.
units_json="[]"
if (( ${#units[@]} > 0 )); then
  parts=()
  for u in "${units[@]}"; do
    esc="${u//\\/\\\\}"
    esc="${esc//\"/\\\"}"
    parts+=("\"$esc\"")
  done
  units_json="[$(IFS=,; echo "${parts[*]}")]"
fi

payload=$(printf '{"hostname":"%%s","kernel":"%%s","failedUnits":%%s}' \
  "${HOSTNAME_VAL//\"/\\\"}" "${KERNEL//\"/\\\"}" "$units_json")

curl -fsS --max-time 10 -X POST \
  -H "Content-Type: application/json" \
  -d "$payload" \
  "${BOOTY_URL}/health?mac=${MAC}" >/dev/null
`, shellSingleQuote(bootyURL), shellSingleQuote(mac), shellSingleQuote(hostname))
}

// RenderNodeHealthUnits renders the systemd service and timer units for
// periodic host health reporting on OS-agnostic Linux workers. The service
// runs the script through /bin/bash, so the script needs neither its exec
// bit nor an executable SELinux label on any layout.
func RenderNodeHealthUnits(scriptPath string) (service, timer string) {
	if scriptPath == "" {
		scriptPath = UsrLocal.HealthScript
	}
	service = fmt.Sprintf(`[Unit]
Description=Report host health to Booty
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/bin/bash %s
`, scriptPath)
	timer = `[Unit]
Description=Periodic Booty host health report

[Timer]
OnBootSec=1m
OnUnitActiveSec=5m
RandomizedDelaySec=20s

[Install]
WantedBy=timers.target
`
	return service, timer
}

// RenderJoinScript renders a convenience shell script served at
// GET /fleet/join.sh (active in fleet mode only) so fresh Linux boxes can join
// with a one-liner. Besides PATH it looks in VarLib's bin directory, where
// hosts with a read-only /usr/local keep bootyctl.
func RenderJoinScript(bootyURL string) string {
	bootyURL = strings.TrimRight(bootyURL, "/")
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

BOOTY_URL=%[1]s
TOKEN=""
HOSTNAME_ARG=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --token) TOKEN="$2"; shift 2 ;;
    --hostname) HOSTNAME_ARG="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 1 ;;
  esac
done

if [[ -z "$TOKEN" ]]; then
  echo "usage: join.sh --token <enrollment-token> [--hostname <name>]" >&2
  exit 1
fi

# Hosts with a read-only /usr/local (Bluefin Server, Flatcar) keep bootyctl here.
PATH="${PATH}:%[2]s"

if ! command -v bootyctl >/dev/null 2>&1; then
  # Re-run join.sh, not "sudo bootyctl join": %[2]s is not on sudo's PATH.
  hint="curl -fsSL ${BOOTY_URL}/fleet/join.sh | sudo bash -s -- --token ${TOKEN}"
  if [[ -n "$HOSTNAME_ARG" ]]; then
    hint+=" --hostname ${HOSTNAME_ARG}"
  fi
  echo "bootyctl not found in PATH or %[2]s; install bootyctl first and re-run:" >&2
  echo "  ${hint}" >&2
  exit 1
fi

args=(join "${BOOTY_URL}" --token "${TOKEN}")
if [[ -n "$HOSTNAME_ARG" ]]; then
  args+=(--hostname "${HOSTNAME_ARG}")
fi
exec bootyctl "${args[@]}"
`, shellSingleQuote(bootyURL), VarLib.BinDir)
}

// LocalPathManifest returns the pinned rancher/local-path-provisioner manifest
// configured as the cluster's default StorageClass so PVCs bind out of the box
// in solo mode.
//
// The class makes "local" PersistentVolumes (its defaultVolumeType
// annotation; v0.0.35 makes hostPath ones without it). The kubelet
// bind-mounts a local volume into the pod's volumes directory, where Velero's
// file-system backup reads it, and Velero skips every hostPath PV (B22). The
// provisioner reads the annotation only when it creates a volume, so volumes
// made before keep their hostPath source. bootyctl up and bootstrap step 1
// re-apply this manifest with server-side apply, which updates an existing
// class's annotations, but a StorageClass's provisioner, parameters,
// reclaimPolicy and volumeBindingMode cannot change: a new value there makes
// the re-apply fail on every existing cluster.
func LocalPathManifest(storageDir string) []byte {
	if storageDir == "" {
		storageDir = LocalPathStorageDir
	}
	return []byte(fmt.Sprintf(`---
apiVersion: v1
kind: Namespace
metadata:
  name: local-path-storage
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: local-path-provisioner-service-account
  namespace: local-path-storage
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: local-path-provisioner-role
rules:
  - apiGroups: [""]
    resources: ["nodes", "persistentvolumeclaims", "configmaps", "pods", "pods/log"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["persistentvolumes"]
    verbs: ["get", "list", "watch", "create", "patch", "update", "delete"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["create", "patch"]
  - apiGroups: ["storage.k8s.io"]
    resources: ["storageclasses"]
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: local-path-provisioner-bind
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: local-path-provisioner-role
subjects:
  - kind: ServiceAccount
    name: local-path-provisioner-service-account
    namespace: local-path-storage
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: local-path-provisioner-role
  namespace: local-path-storage
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch", "create", "patch", "update", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: local-path-provisioner-bind
  namespace: local-path-storage
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: local-path-provisioner-role
subjects:
  - kind: ServiceAccount
    name: local-path-provisioner-service-account
    namespace: local-path-storage
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: local-path-config
  namespace: local-path-storage
data:
  config.json: |-
    {
      "nodePathMap": [
        {
          "node": "DEFAULT_PATH_FOR_NON_LISTED_NODES",
          "paths": ["%s"]
        }
      ]
    }
  setup: |-
    #!/bin/sh
    set -eu
    mkdir -m 0777 -p "$VOL_DIR"
  teardown: |-
    #!/bin/sh
    set -eu
    rm -rf "$VOL_DIR"
  helperPod.yaml: |-
    apiVersion: v1
    kind: Pod
    metadata:
      name: helper-pod
    spec:
      priorityClassName: system-node-critical
      tolerations:
        - key: node.kubernetes.io/disk-pressure
          operator: Exists
          effect: NoSchedule
      containers:
        - name: helper-pod
          image: %s
          imagePullPolicy: IfNotPresent
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: local-path-provisioner
  namespace: local-path-storage
spec:
  replicas: 1
  selector:
    matchLabels:
      app: local-path-provisioner
  template:
    metadata:
      labels:
        app: local-path-provisioner
    spec:
      serviceAccountName: local-path-provisioner-service-account
      containers:
        - name: local-path-provisioner
          image: %s
          imagePullPolicy: IfNotPresent
          command:
            - local-path-provisioner
            - --debug
            - start
            - --config
            - /etc/config/config.json
          volumeMounts:
            - name: config-volume
              mountPath: /etc/config/
          env:
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: CONFIG_MOUNT_PATH
              value: /etc/config/
      volumes:
        - name: config-volume
          configMap:
            name: local-path-config
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: local-path
  annotations:
    storageclass.kubernetes.io/is-default-class: "true"
    defaultVolumeType: local
provisioner: rancher.io/local-path
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
`, storageDir, LocalPathHelperImage, LocalPathImage))
}
