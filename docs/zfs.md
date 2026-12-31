# ZFS on Booty

Booty manages ZFS on cluster nodes through `booty-zfs-agent`, a privileged
DaemonSet (namespace `booty-zfs`) on nodes labelled `booty.dev/zfs=true`.
The agent runs the host's own `zpool` and `zfs` in the host mount
namespace: chrooted into `/proc/1/root` to find them, and through the
host's `nsenter -t 1 -m`, so what `zfs` mounts is mounted on the host. The
host needs `/usr/bin/env` and util-linux `nsenter` besides OpenZFS. The
agent reconciles the `storage.bluefin.io/v1alpha1` resources below. CRDs
live in `pkg/platform/manifests/zfs/crds/`.

SMART data comes from the `smartctl` in the agent's image (smartmontools
7.x), which reads the disks through the host's `/dev`, mounted into the
pod, so the host needs no smartmontools. The DaemonSet runs
`<tag>-zfs-agent`, an image published next to every Booty image tag (for
example `ghcr.io/jeefy/booty:v1.2.0-zfs-agent`), so a registry mirror needs
both tags. With the floating `:latest` image (or an untagged one), or a
Booty image pinned by digest (`--booty-image <name>@sha256:...`), the agent
runs the Booty image, which has no `smartctl`, and uses the host's. Without
one on the host, every disk reports `SMARTAvailable=False` with reason
`NotInstalled`. A `--booty-image` that names a self-built tag needs its
`-zfs-agent` sibling in the same repository (`make image-zfs-agent`), or
the agent pods stay in `ImagePullBackOff`.

The agent's `/metrics`, `/healthz` and `/readyz` are open; the snapshot
browse endpoints require the shared token described under
[Browse and diff](#browse-and-diff-agent-http-same-listener).

The agent's image follows Booty's image, the one the in-cluster `pr-gate`,
`deploy-watchdog` and Renovate jobs run: the last
`bootyctl platform bootstrap --booty-image`, else `$BOOTY_IMAGE` on the
Booty server, else the server's release image (`ghcr.io/jeefy/booty:<tag>`,
prereleases included), else `ghcr.io/jeefy/booty:latest`. The DaemonSet
runs that image's `-zfs-agent` sibling, or the image itself when it is
`:latest`, untagged or pinned by digest (see the SMART paragraph above). A
default image is derived again on every bootstrap and config sync, so it
follows a Booty upgrade. Renovate bumps neither image: the rendered
`renovate.json` turns updates off for the release image's repository and
for that of the image in use, `-zfs-agent` tags included.
`bootyctl platform status` prints the image of the last bootstrap and
where it came from.

## Which nodes run the agent

`bootyctl up` and `bootyctl join` label their node `booty.dev/zfs=true`
when `/sys/module/zfs` or `/dev/zfs` exists, and print the decision on a
`ZFS:` line. `--zfs` labels the node anyway, and `--zfs=false` leaves the
label off. kubelet applies a node's labels only when the node first
registers, so a re-run of `up` patches the Node: it adds the label, or with
`--zfs=false` removes it. A re-run of `join` on a node that has registered
changes no label; use `kubectl label node <name> booty.dev/zfs=true`. A
netbooted host with the `zfs` extension gets the label from the node
configuration Booty serves it (kubelet `--node-labels` or the k0s flags),
when it first registers.

## API and agent

| Kind | Scope | Purpose |
|------|-------|---------|
| `ZFSBlockDevice` | cluster | one per disk (`/dev/disk/by-id`) |
| `ZFSPool` | cluster | pool status; desired-state create/expand |
| `ZFSDataset` | cluster | dataset status; desired-state create/properties/encryption |
| `ZFSJob` | namespaced | one-shot actions (scrub, trim, replace, ...) |
| `ZFSSnapshotPolicy` | namespaced | scheduled snapshots with retention |
| `ZFSReplicationPipeline` | namespaced | scheduled `zfs send` to another host |

Agent flags (the DaemonSet passes `--host-root=/proc/1/root --listen=:9850`):

| Flag | Default | Meaning |
|---|---|---|
| `--node-name` | `$NODE_NAME` | Kubernetes node this agent manages (required). |
| `--interval` | `1m` | Reconcile interval. |
| `--smart-interval` | `30m` | How often SMART data is refreshed per disk; a managed pool that stays not imported is looked for with `zpool import` at most once per this interval. |
| `--listen` | `:9850` | Address of `/metrics`, `/healthz`, `/readyz` and the browse endpoints. |
| `--probe-timeout` | `5s` | Timeout of the host tool probe behind `/readyz`. |
| `--host-root` | `/` | The host's root as the agent sees it (`/proc/1/root` in the pod). When it is not `/`, the host tools are started chrooted there, through the host's `/usr/bin/env`. The agent reads the host's `/dev`, `/sys` and udev database under it. |
| `--nsenter` | `true` | Run the host tools in the host mount namespace through `nsenter -t 1 -m --` (needs hostPID and a privileged pod; with `--host-root` it is the host's `nsenter`), so what `zfs` mounts is mounted on the host. |
| `--dataset-exclude` | empty | Regexp of dataset names not to adopt. |
| `--max-datasets` | `500` | Cap on datasets adopted per node (0: no cap). |
| `--kubeconfig` | in-cluster | Kubeconfig to use outside a pod. |
| `--no-kube` | `false` | Observe and serve `/metrics` only; no Kubernetes writes. |
| `--max-download-bytes` | 64 MiB | Size cap of snapshot file downloads (413 above it). |
| `--ssh-dir` | `/run/booty-zfs-agent/ssh` | Host tmpfs directory where replication ssh keys are staged for one transfer. |
| `--browse-token-file` | `/var/run/booty-zfs-agent/token` | File holding the token Booty must send to browse snapshots; browsing is off while it is missing. |
| `--debug` | `false` | Debug logging. |

## Discovery, metrics, events

- Existing pools and datasets are adopted, never created implicitly. Disks
  report bus, SMR, temperature, NVMe wear, SMART health and pool membership.
- A disk's `spec.serial` and `spec.wwn` and its `status.model` come from
  SMART when `smartctl` reads them, otherwise from the host's udev database
  (`/run/udev/data`), with a sysfs fallback for the serial and model, so a
  disk asleep at adoption, or an agent without `smartctl`, still gets them.
  An empty `spec.serial` or `spec.wwn` is filled in later; a value once set
  is never changed.
- SMART data comes from the `smartctl` in the agent image (see the start
  of this page). A disk without SMART data reports the
  `SMARTAvailable=False` condition with a reason: `NotInstalled` when the
  agent runs a digest-pinned, untagged or `:latest` Booty image on a host
  without `smartctl`, and `NoData` when `smartctl` returns nothing, for
  example behind a USB bridge or controller that hides SMART. Such a disk
  has no SMART health, no SMART self-tests and no SMR detection, and
  `ZFSDiskSMARTFailing` cannot fire for it.
- `GET /metrics` exposes pool health/capacity/fragmentation, vdev errors,
  scan progress, ARC/L2ARC and disk SMART data. A ServiceMonitor scrapes it.
- `zed` events become Kubernetes Events on the matching resource.
- Alerts: see [Alerts](#alerts).

### Alerts

With the `prometheus` monitoring profile (`--monitoring prometheus`), Booty
renders the PrometheusRule `booty-zfs` (namespace `booty-zfs`, file
`zfs/monitoring.yaml`), and Alertmanager routes these alerts like any other.
The web Alerts view cannot turn them off: they are not one of its Alert Rule
Packs.

An alert fires once its condition has held for the `for` time. Detection
adds up to about three minutes on top of that: the agent refreshes its
metrics every `--interval` (1m), Prometheus scrapes them every 60 s, and
then evaluates the rule. So `ZFSPoolDegraded` fires 5 to 8 minutes after a
pool leaves `ONLINE`. SMART data is slower: the agent reads it at most once
per `--smart-interval` (30m) for each disk, so `ZFSDiskSMARTFailing` can
take up to 30 minutes longer to fire.

| Alert | Condition | For | Severity |
|---|---|---|---|
| `ZFSPoolDegraded` | a pool is not `ONLINE` | 5m | critical |
| `ZFSPoolNearlyFull` | pool capacity above 80% | 30m | warning |
| `ZFSDiskSMARTFailing` | a disk's SMART health check failed | 5m | critical |
| `ZFSScrubOverdue` | the pool's last scrub finished over 35 days ago | 1h | warning |
| `ZFSAgentReconcileFailing` | the node's agent fails to reconcile | 30m | warning |
| `ZFSSnapshotPolicyFailing` | a snapshot policy's last run failed | 30m | warning |
| `ZFSReplicationRPOBreached` | a replication pipeline is behind its `rpoTargetSeconds` | 10m | critical |

`ZFSScrubOverdue` reads the last scan that `zpool status` reports. A pool
that was never scrubbed, or whose last scan was a resilver, has no scrub
time, so the alert cannot fire for it.

## Jobs and guardrails

Each `ZFSJob` is validated, its CLI is rendered into
`status.renderedCli`, and the guardrails run. With `dryRun` it stops there;
otherwise it runs with progress and ETA. Destructive actions need
`spec.confirm` set to the target name, on a dry run too: the agent checks it
before the dry-run stop, so a destructive dry-run ZFSJob created with
`kubectl` and no or a wrong `spec.confirm` ends `Failed` with
`ConfirmationRequired`. Booty's API refuses such a dry run before it creates
the job (see [Booty API, UI and CLI](#booty-api-ui-and-cli)). Guardrails
(`pkg/zfs/guard`) cover SMR/USB devices, ashift, non-redundant
special/dedup vdevs, capacity >80%, dedup RAM and devices already in a
pool. Running jobs (scrub, replace, trim, raidz expansion, SMART tests)
are re-attached after an agent restart.

Desired state: `ZFSPool` create/expand; `ZFSDataset` create, properties
and encryption (tpm2, tang-clevis, kubernetes-secret, passphrase,
raw-keyfile). Key Secrets must live in the agent namespace. tang-clevis
needs `keyRef.tangThumbprint` (the Tang signing key thumbprint from
`tang-show-keys`) to seal a new key (create, rotate); sealing never trusts
an advertisement on first use. Datasets sealed earlier keep unlocking
without it.

Booty never loads keys by itself. After a reboot an encrypted dataset stays
locked (`status.keyStatus: unavailable`, not mounted) until a
`dataset.unlock` job runs. It loads the key from the dataset's key source
and mounts the dataset:

```sh
bootyctl zfs job create dataset.unlock --target ZFSDataset/<object> --confirm <dataset path>
```

A managed `ZFSPool` that is not imported, but that
`zpool import -d /dev/disk/by-id` finds on the disks (after a reboot, or
an export), is never created again: its `Reconciled` condition is False
with reason `Importable`. The agent does not import it on its own; run a
`pool.import` job:
`bootyctl zfs job create pool.import --target ZFSPool/<object> --param dir=/dev/disk/by-id --confirm <pool>`.
The listing reads the labels of every disk, which wakes disks that are
spun down, so while the pool stays not imported the agent repeats it at
most once per `--smart-interval` (30m).

## Pools at boot

A host imports its pools at boot with `zfs-import-cache.service`, which
imports the pools listed in `/etc/zfs/zpool.cache`. `zpool create` and
`zpool import` add a pool to that cachefile and `zpool export` removes it,
so a pool exported on purpose stays exported. Bluefin Server's zfs sysext
enables only `zfs-import-scan.service`, which is skipped once the cachefile
is not empty, so without `zfs-import-cache.service` a pool the agent
created is not imported again after a reboot.

A diskless (netbooted) host starts every boot with an empty `/etc`, so its
cachefile is empty and `zfs-import-scan.service` imports the pools instead.
The links below matter on the installed disk, where the cachefile persists.

For a Bluefin host with the `zfs` extension, Booty's Ignition config writes
the two links `systemctl enable zfs-import-cache.service zfs-import.target`
makes, on the netbooted system and on the installed disk:

- `/etc/systemd/system/zfs-import.target.wants/zfs-import-cache.service`
- `/etc/systemd/system/zfs.target.wants/zfs-import.target`, which orders
  `zfs-mount.service` after the import

A host Booty did not provision, or one installed by an older Booty, needs
them once. Run on the host:

```sh
sudo systemctl enable zfs-import-cache.service zfs-import.target
```

The agent never imports a pool on its own: a managed pool that is on the
disks but not imported is reported `Importable` (see
[Jobs and guardrails](#jobs-and-guardrails)), and a `pool.import`
job imports it.

## Protection

### Snapshot policies

```yaml
apiVersion: storage.bluefin.io/v1alpha1
kind: ZFSSnapshotPolicy
metadata: {name: apps, namespace: default}
spec:
  targetSelector:
    nodeName: node1
    datasetPatterns: ["tank/apps"]   # path.Match globs
    excludePatterns: ["*/*/scratch"]
  recursive: true
  retention: {frequent: 4, hourly: 24, daily: 7, weekly: 4, monthly: 6, yearly: 0}
  frequentPeriodMinutes: 15
  useBookmarks: true
  csiQuiesce:
    enabled: true
    preHook: "sync"
    postHook: ""
    container: ""        # default: the pod's first container
    timeoutSeconds: 30
```

- Snapshot names use sanoid's scheme, in UTC:
  `autosnap_2026-12-01_10:00:00_hourly`. A bucket gets one snapshot per
  period (quarter hour, hour, day, ISO week, month, year), taken atomically
  per pool.
- Each snapshot is tagged `storage.bluefin.io:policy=<namespace>/<name>`.
  Pruning keeps the newest N per bucket and dataset, and only ever destroys
  snapshots that carry this policy's tag and follow its naming scheme.
  Manual snapshots, and snapshots from other policies or tools, are never
  touched.
- With `useBookmarks`, each new snapshot also gets a bookmark
  (`ds#name`). Bookmarks are not pruned.
- Quiesce: pre/post hooks run through `pods/exec` (`sh -c <hook>`) in
  running pods on this node that mount a CSI volume whose handle matches a
  selected dataset **and carry the annotation
  `storage.bluefin.io/quiesce: "true"`** (the workload owner opts in).
  Only admins may create or change a policy with hooks through Booty's
  API. A failed hook does not block the snapshot; it is reported in the
  `Quiesced` condition.
- Status fields: `lastRunTime`, `nextRunTime`, `snapshotsCreated`,
  `snapshotsPruned`, `lastSnapshot`, `datasets`, and conditions `Ready` and
  `Quiesced`. Set `suspend: true` to pause a policy.

### Replication

```yaml
apiVersion: storage.bluefin.io/v1alpha1
kind: ZFSReplicationPipeline
metadata: {name: apps-offsite, namespace: default}
spec:
  source: {nodeName: node1, dataset: tank/apps}
  target:
    dataset: backup/apps
    nodeName: node2          # ssh.host empty -> node2's InternalIP
    ssh: {host: "", port: 22, user: root, secretName: repl-node2}
  schedule: "*/15 * * * *"   # default
  rawEncrypted: true          # zfs send -w
  compressed: true            # zfs send -c
  resumable: true             # zfs receive -s
  bandwidthLimitMbps: 100
  rpoTargetSeconds: 3600
```

The ssh Secret goes in the agent namespace and has two keys:

```sh
kubectl -n booty-zfs create secret generic repl-node2 \
  --from-file=ssh-privatekey=id_ed25519 \
  --from-file=known_hosts=<(ssh-keyscan -t ed25519 <node2 InternalIP>)
```

Scan the address the agent connects to: `ssh.host`, or with an empty
`ssh.host` the target node's InternalIP (`kubectl get node node2 -o
wide`). A `known_hosts` line for another name fails host key checking.

Host keys are pinned: the agent uses `StrictHostKeyChecking=yes` with only
that `known_hosts`, plus `BatchMode`. The key is staged under `--ssh-dir`
for the length of one transfer and then removed. The target can be any ssh
host with `zfs` installed.

Each run does the following:
1. If the target has a `receive_resume_token`, finish that stream with
   `zfs send -t`.
2. Snapshot the source as `booty-repl_<pipeline>_<UTC>`.
3. Send it incrementally from the newest snapshot both sides share
   (matched by guid), or as a full send if the target does not exist. If
   the target exists but shares no snapshot with the source, the run
   refuses to overwrite it.
4. Keep the newest 2 replication snapshots on each side.

Status fields: `state` (Idle/Running/Failed/Paused), `lastSyncTime`,
`lastSnapshot`, `lagSeconds`, `rpoBreached`, `lastTransferBytes`,
`throughputMbps`, `resumeTokenPresent`, `nextRunTime`, and condition
`Ready`.

### Browse and diff (agent HTTP, same listener)

| Endpoint | Result |
|----------|--------|
| `GET /api/v1/snapshots?dataset=D` | snapshot list |
| `GET /api/v1/snapshots/browse?dataset=D&snapshot=S&path=P` | directory listing (max 5000 entries) |
| `GET /api/v1/snapshots/file?dataset=D&snapshot=S&path=P` | file download (413 above `--max-download-bytes`) |
| `GET /api/v1/snapshots/diff?dataset=D&from=S[&to=T]` | `zfs diff -FHt` as JSON (max 10000 entries) |

Files are read through an `os.Root` opened at
`<mountpoint>/.zfs/snapshot/S`, so neither `..` nor symlinks can escape the
snapshot. Dataset and snapshot names are validated, and the snapshot must
exist. Booty proxies these endpoints (see
[Booty API, UI and CLI](#booty-api-ui-and-cli)).

The browse endpoints read any snapshot on the node as root, so they need the
`X-Booty-Agent-Token` header to match `--browse-token-file` (401 otherwise;
503 while the file is missing). The DaemonSet mounts it from the
`booty-zfs/booty-zfs-agent-token` Secret (optional volume). Booty creates
that Secret with a random token the first time it proxies a browse request
and never commits it to Git; the kubelet syncs it into running agents within
about a minute. To rotate, delete the Secret.

### Metrics and alerts

Snapshot policy metrics: `booty_zfs_snapshot_policy_{success,failures_total,created_total,pruned_total,datasets,last_run_timestamp_seconds}`.

Replication metrics: `booty_zfs_replication_{lag_seconds,rpo_breached,resume_token_present,last_transfer_bytes,throughput_mbps,failures_total,successes_total}`.

Their alerts, `ZFSSnapshotPolicyFailing` and `ZFSReplicationRPOBreached`,
are in the [Alerts](#alerts) table.

## democratic-csi storage addon

`addons.storage` (disabled by default) provisions PersistentVolumes as ZFS
datasets (and optionally zvols) on `booty.dev/zfs=true` nodes with the
upstream [democratic-csi](https://github.com/democratic-csi/democratic-csi)
`zfs-local-dataset` / `zfs-local-zvol` drivers.

```sh
bootyctl platform storage --enable --parent-dataset tank/k8s \
  --default-class dataset [--zvol] [--reclaim-policy Retain] \
  [--snapshot-parent-dataset tank/k8s-snapshots]
```

The web UI has the same form under Platform addons.

| Field | Default | Notes |
|---|---|---|
| `enabled` | `false` | |
| `parentDataset` | none | Required when enabled; a child dataset, not a pool root. Filesystems go under `<parent>/datasets`, zvols under `<parent>/zvols`. |
| `snapshotParentDataset` | `<parent>-snapshots` | Detached snapshots/clones; must not equal or nest with `parentDataset`. |
| `defaultClass` | none | `dataset` or `zvol` (needs `zvol`): marks that StorageClass as the cluster default. Every zfs class carries `is-default-class` `"true"` or `"false"`. Booty owns that annotation: Argo CD reverts a `kubectl annotate` of a zfs class by recreating the class, so make a zfs class the default only through `defaultClass`. A change recreates each zfs class whose `is-default-class` value changes. |
| `zvol` | `false` | Adds the `zfs-local-zvol` release and the `zfs-zvol` class (ext4). |
| `reclaimPolicy` | `Delete` | `Delete` or `Retain`, for new volumes. A change recreates the StorageClasses; existing PVs keep their own policy (`kubectl patch pv <pv> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'` changes one). |

Dataset names are checked against ZFS naming rules (components of
`[A-Za-z0-9_.:-]`, pool starts with a letter and is not a reserved vdev
word, no `@`/`#`, at most 255 bytes).

GitOps files rendered into `homelab/homelab` (Argo CD Helm Apps consuming
the upstream charts directly, so Renovate's `argocd` manager tracks the
chart versions and `helm-values` tracks the driver image):

- `argocd-apps/snapshot-controller.yaml` + `snapshot-controller/values.yaml`:
  piraeus `snapshot-controller` chart in `kube-system` with the
  VolumeSnapshot CRDs (neither k0s nor kubeadm ships them). CRDs are kept
  on uninstall. The controller runs with
  `--enable-distributed-snapshotting`: each democratic-csi driver runs its
  csi-snapshotter on every `booty.dev/zfs=true` node, and that sidecar
  acts only on the VolumeSnapshotContents the controller labels
  `snapshot.storage.kubernetes.io/managed-by=<node>`. If the cluster
  already runs a snapshot-controller, do not enable the addon alongside
  it; a snapshot-controller that serves node-deployed csi-snapshotters
  like these needs `--enable-distributed-snapshotting` as well.
- `argocd-apps/democratic-csi-dataset.yaml` + `storage/values-dataset.yaml`:
  CSIDriver `org.democratic-csi.zfs-local-dataset`, StorageClass and
  VolumeSnapshotClass `zfs-dataset`.
- With `zvol`: `argocd-apps/democratic-csi-zvol.yaml` +
  `storage/values-zvol.yaml` (`org.democratic-csi.zfs-local-zvol`,
  `zfs-zvol`).

A StorageClass's reclaimPolicy cannot be changed in place, so each zfs
class (`zfs-dataset`, and with `zvol` also `zfs-zvol`) carries
`argocd.argoproj.io/sync-options: Force=true,Replace=true`, and its App
syncs with `ApplyOutOfSyncOnly=true`: Argo CD deletes and recreates a
class when it changes (any change, a Renovate chart bump included), and
leaves it alone on every other sync that uses the App's own sync options.
A manual sync that sends its own option list without
`ApplyOutOfSyncOnly=true` recreates the class too. Each App also carries
`argocd.argoproj.io/compare-options: ServerSideDiff=false`. Without it
Argo CD 3.6 diffs the App with a server-side apply dry run, which
the API server rejects for a changed reclaimPolicy: the comparison fails,
the App shows `Unknown`, and Argo CD never syncs the change
([argo-cd#29348](https://github.com/argoproj/argo-cd/issues/29348)). The
Apps still apply server-side.

Because of `Replace=true`, Argo CD creates each class with
`kubectl create`, not an apply, so neither Argo CD diff knows which
annotations it set: either one sees a changed value but not an annotation
that disappears. The chart marks only the default class, so Booty's
values set `storageclass.kubernetes.io/is-default-class` on every class,
`"true"` or `"false"`: a `defaultClass` change is a changed value, and
Argo CD recreates each class whose value changed.

Both drivers run node-local (controller `strategy: node`,
`WaitForFirstConsumer`, storage capacity tracking) in namespace
`democratic-csi` (PSA `privileged`), only on `booty.dev/zfs=true` nodes,
with the kubelet dir of Booty's `--clusterDistribution`
(`/var/lib/k0s/kubelet` for k0s, `/var/lib/kubelet` for kubeadm, e.g.
Bluefin kubeadm workers). Volume expansion is off
(not supported by the distributed zfs-local drivers). Disabling the addon
prunes the files; Argo CD then removes the releases. These files are
excluded from deploy-watchdog auto-revert.

The agent fills `ZFSDataset.status.csiVolumeRef` with the PV name of bound
PVs whose CSI driver is `org.democratic-csi.zfs-local-*` and whose volume
handle equals the dataset's last path component (democratic-csi names each
volume `<parent>/<handle>`). The CSI quiesce hooks of snapshot policies use
the same mapping.

The agent adopts each volume's dataset or zvol as a ZFSDataset. When
democratic-csi destroys the dataset of a deleted volume, the agent keeps
the ZFSDataset, now `Ready=False` with reason `NotFound`: it never deletes
objects. Delete such leftovers by hand. That destroys nothing on the node,
because the agent never destroys datasets:

```sh
kubectl get zfsdatasets -o custom-columns='NAME:.metadata.name,NODE:.spec.nodeName,PATH:.spec.path,READY:.status.conditions[?(@.type=="Ready")].reason'
```

Delete only the objects whose READY column says `NotFound`:

```sh
kubectl delete zfsdataset <name>
```

Upgrading a cluster where an older Booty build enabled the addon:

- That build's snapshot-controller ran without
  `--enable-distributed-snapshotting`, so the VolumeSnapshotContents it
  made lack the `managed-by` label: their VolumeSnapshots stay not ready,
  and deleting one never finishes. Booty renders the flag into
  `snapshot-controller/values.yaml` at the next platform settings change
  (a `bootyctl platform` command or the web UI), like the democratic-csi
  files below; until then the old controller keeps running. Label each
  such content with the node that holds its volume (the node in the PV's
  node affinity), and that node's csi-snapshotter takes it over:

  ```sh
  kubectl label volumesnapshotcontent <content> \
    snapshot.storage.kubernetes.io/managed-by=<node>
  ```
- The next platform settings change (a `bootyctl platform` command or the
  web UI) re-renders the democratic-csi files. Each democratic-csi
  Application gains `argocd.argoproj.io/compare-options: ServerSideDiff=false`,
  and each zfs StorageClass gains
  `argocd.argoproj.io/sync-options: Force=true,Replace=true` and
  `storageclass.kubernetes.io/is-default-class` set to `"true"` or
  `"false"`. The first sync then deletes and recreates each class once.
  PersistentVolumes and bound claims are not affected. While a class is
  briefly missing, a new claim that names it waits for it, and a new claim
  without a class gets `local-path`, which is also a default class, and
  stays on it: a claim's class is set when it is created. Name the class
  in claims created during the upgrade.

  If that first change is a `reclaimPolicy` change, an Application can
  show `Unknown`, with a ComparisonError that ends in `field is immutable`:
  Argo CD compared it server-side before the annotation reached it. It
  recovers at the first periodic refresh after `homelab-apps` has applied
  the annotation to the Application, usually within a few minutes. To see
  whether the democratic-csi Applications carry it (without `zvol`, leave
  `democratic-csi-zvol` out of this command and the next):

  ```sh
  kubectl -n argocd get applications.argoproj.io democratic-csi-dataset democratic-csi-zvol \
    -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.annotations.argocd\.argoproj\.io/compare-options}{"\n"}{end}'
  ```

  Once every line ends in `ServerSideDiff=false`, refresh them at once:

  ```sh
  kubectl -n argocd annotate applications.argoproj.io democratic-csi-dataset democratic-csi-zvol \
    argocd.argoproj.io/refresh=normal --overwrite
  ```

  Booty does not overwrite a GitOps file that changed in Git since it last
  wrote it, such as a Renovate chart bump; its log then says
  `GitOps sync left externally modified files untouched`. If that names
  `snapshot-controller/values.yaml`, set
  `controller.args.enableDistributedSnapshotting: true` in it. If it names
  `argocd-apps/democratic-csi-*.yaml`, add
  `argocd.argoproj.io/compare-options: ServerSideDiff=false` under
  `metadata.annotations` and `ApplyOutOfSyncOnly=true` under
  `spec.syncPolicy.syncOptions`. If it names `storage/values-*.yaml`, add
  `argocd.argoproj.io/sync-options: Force=true,Replace=true` and
  `storageclass.kubernetes.io/is-default-class` under
  `storageClasses[0].annotations`; the latter is a quoted `"true"` or
  `"false"` that matches that class's `defaultClass:`.

## Booty API, UI and CLI

Booty serves the ZFS resources under `/api/zfs` through the Kubernetes API
(`pkg/zfs/service`, routes in `pkg/server/zfs.go`). Reads and previews
need the viewer role, everything else operator ([auth.md](auth.md)); the
logged-in user (or `anonymous` with `--auth=none`) is recorded as
`storage.bluefin.io/requested-by`.

| Method | Path | |
|---|---|---|
| GET | `/api/zfs/{pools,devices,datasets,policies,pipelines,jobs}[?namespace=]` | list |
| GET | `/api/zfs/<resource>/<name>` (namespaced: `/<ns>/<name>`) | get |
| POST | `/api/zfs/preview` `{object, gitops}` | host CLI, guardrail findings, `confirmName`, manifest, GitOps patch |
| POST | `/api/zfs/jobs` `{action, targetRef, parameters, dryRun, confirm}` | create a ZFSJob |
| POST | `/api/zfs/objects` `{object, confirm, gitops}` | create/patch desired state |
| GET | `/api/zfs/events`, `/api/zfs/stream` (SSE) | Events; `object`/`event`/`ready` deltas, polled every 5 s |
| GET | `/api/zfs/metrics?node=` | the agent's `booty_zfs_*` samples |
| GET | `/api/zfs/snapshots/{list,browse,file,diff}?dataset=&snapshot=&path=&from=&to=[&node=]` | proxied to the agent pod on the dataset's node |

Mutations re-run the preview on the server: Block findings refuse with 422
(the body carries the preview), and `confirm` must equal the preview's
`confirmName`: the pool name for a pool, the dataset path for a dataset,
for a job on a device the base name of its `/dev/disk/by-id` path, and the
object name for any other object.
Destructive jobs also get `spec.confirm`, so the agent checks again.
Dry-run jobs are created even when blocked (the agent reports the
findings) and need `confirm` only for destructive actions, whose
`spec.confirm` the agent checks before it stops. Guardrail facts come
from the target node's ZFSBlockDevice/ZFSPool status; the dedup RAM
check runs only on the agent.

GitOps: objects an Argo CD Application manages are never applied
directly. Booty finds the owner by the `argocd.argoproj.io/tracking-id`
annotation Argo CD 3.x writes, if it names the object itself, else by the
legacy `argocd.argoproj.io/instance` label or annotation. If the owner is
`booty-zfs` and the file exists in Booty's repo under
`zfs/resources/<plural>/[<ns>/]<name>.yaml`, Booty commits the change;
new objects are committed there with `gitops: true`. Objects owned by
other Applications get mode `patch`: nothing changes and the merge patch
is returned for the owner's repo. The manifest and the patch leave out
both tracking keys and kubectl's last-applied copy, so the patch never
removes Argo CD's tracking. The `booty-zfs` Application now syncs `zfs/`
recursively, so `zfs/crds` and `zfs/resources` are applied.

UI: `/ui/zfs` (tabs for pools, disks, datasets, protection, snapshots,
jobs with live progress and Events, analytics from agent metrics). The
pool card lists each vdev as `<layout>: <devices>`, with its class in
front for log, cache, special, dedup and spare vdevs (`log mirror: ...`).
Every change shows the preview and needs the typed name.

CLI:

```sh
bootyctl zfs list pools
bootyctl zfs get jobs booty-zfs pool-scrub-x7k2b
bootyctl zfs preview -f pool.yaml
bootyctl zfs apply -f dataset.yaml --confirm tank/data [--gitops] [--dry-run]
bootyctl zfs job create pool.scrub --target ZFSPool/tank --confirm tank
bootyctl zfs job create dataset.rollback --target ZFSDataset/tank-data --param snapshot=daily --confirm tank/data --dry-run
bootyctl zfs snapshots list tank/data
bootyctl zfs snapshots browse tank/data daily /etc
bootyctl zfs snapshots download tank/data daily /etc/hosts -o hosts
bootyctl zfs snapshots diff tank/data daily
```

`--target <Kind>/<object name>` takes the Kubernetes object name, the NAME
column of `bootyctl zfs list pools|datasets|devices`. Declared objects keep
their `metadata.name`. Adopted ones are named `<node>-<name>`, lower-cased,
with every other character than `a-z`, `0-9`, `-` and `.` replaced by `-`,
plus a hash suffix when anything had to change: pool `tank` on node1 is
`node1-tank`, dataset `tank/data` is `node1-tank-data-<hash>`. `--confirm`
takes the pool name, the dataset path, or for a device the base name of its
`/dev/disk/by-id` path. Every real job needs `--confirm`; destructive ones
need it on `--dry-run` too.

## Testing

`make test-zfs-integration` (root, or `ZFS_SUDO=1`) runs the integration
tests against file-backed pools. They cover pool/dataset/job flows, policy
snapshots and pruning, replication between two pools through a fake ssh,
and browse/diff.
