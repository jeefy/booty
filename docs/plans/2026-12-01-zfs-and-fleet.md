# ZFS storage and workstation fleet management

Source: `projectbluefin/homeserver` (`docs/zfs-dashboard-spec.md`,
`docs/client-fleet-spec.md`). Decisions (2026-12-01):

- ZFS: implement the **full spec** (CRDs, jobs, guardrails, CLI preview).
- Storage driver: **democratic-csi** (`zfs-local-dataset` + `zfs-local-zvol`).
- Fleet: **Flight Control**, proxied through Booty, which first gains **login**.

Order: Z1 → Z6, then A1 (login), then F1 → F5. Every phase is one or more
signed commits with tests; nothing destructive runs without dry-run, a
rendered CLI preview and typed confirmation.

## ZFS

### Z1. API types and agent skeleton
- New module `pkg/zfs/api/v1alpha1` (`storage.bluefin.io/v1alpha1`):
  `ZFSBlockDevice`, `ZFSPool`, `ZFSDataset`, `ZFSSnapshotPolicy`,
  `ZFSReplicationPipeline`, `ZFSJob`, with the spec/status fields from the
  homeserver spec. CRD YAML generated with controller-gen, committed under
  `pkg/platform/manifests/zfs/crds/`.
- New binary `cmd/booty-zfs-agent`: privileged DaemonSet on nodes whose host
  requests the `zfs` extension (node label `booty.dev/zfs=true`, set at
  enroll). Runs `zpool`/`zfs`/`smartctl` via `nsenter -t 1 -m`.
- `pkg/zfs/exec`: a `Runner` interface (real + fake) and parsers for
  `zpool status -jp`/`zpool list -jp`/`zfs list -jp` (OpenZFS 2.3 JSON) and
  `smartctl -j`. Parsers are tested against captured fixtures.

### Z2. Discovery and status (read-only)
- Agent reconciles `ZFSBlockDevice` (one per `/dev/disk/by-id` disk: bus,
  SMR, temperature, NVMe wear, SMART health, pool membership) and the status
  of `ZFSPool`/`ZFSDataset` for existing pools (adopt, don't create).
- Prometheus `/metrics` from the agent (pool health/capacity/frag, vdev
  errors, ARC, scan progress, disk temp/SMART) + ServiceMonitor; alert
  rules (pool degraded, >80% full, SMART failing, scrub overdue).
- `zed` events → Kubernetes Events on the CR.

### Z3. Jobs and guardrails
- `ZFSJob` controller in the agent for the spec's action list. Each action:
  validate → render CLI (`status.renderedCli`) → if `dryRun` stop →
  run with progress/ETA → phase. `auditActor` from the creating user.
- Guardrails (shared package used by the agent and `/api/zfs/preview`):
  SMR/USB devices, ashift, non-redundant special/dedup vdevs, >80% capacity,
  dedup RAM, device already in a pool, destructive action needs typed
  confirmation (`spec.confirm` == target name).
- Desired-state reconcile for `ZFSPool` create/expand and `ZFSDataset`
  create/properties/encryption (tpm2, tang-clevis, kubernetes-secret,
  passphrase, raw-keyfile).

### Z4. Protection
- `ZFSSnapshotPolicy` (retention buckets, bookmarks, optional CSI quiesce
  hooks) and `ZFSReplicationPipeline` (`zfs send -w -c`, resumable,
  bandwidth limit, ssh transport).
- Snapshot browse (`.zfs/snapshot` listing + single-file download) and
  `zfs diff`, served by the agent and proxied by Booty.

### Z5. democratic-csi addon
- `AddonsConfig.Storage` (`enabled`, `parentDataset`, `defaultClass`,
  `zvol`), validated; rendered as an Argo CD Helm App (upstream
  democratic-csi chart, Renovate-tracked) with StorageClasses and a
  VolumeSnapshotClass (+ snapshot-controller CRDs if absent).
- `ZFSDataset.status.csiVolumeRef` filled from PV volume handles.

### Z6. Booty API, UI and CLI
- `/api/zfs/...`: list/get resources, `POST /api/zfs/preview`, create jobs,
  SSE streams for telemetry and events, snapshot browse/diff.
- GitOps-aware writes: objects carrying `argocd.argoproj.io/instance` get a
  Git patch export instead of a direct apply.
- Web: Storage views (pools/topology, disks, datasets, protection,
  analytics), CLI preview and typed confirmation on every mutation.
- `bootyctl zfs ...` mirrors the API.

## A1. Login (prerequisite for fleet)
- OIDC login for the web UI and API (Dex bundled as a platform addon, or an
  external issuer), session cookie for the UI, bearer tokens for `bootyctl`
  (`bootyctl login`, device flow).
- Roles: `viewer`, `operator`, `admin`. Mutating ZFS jobs, enrollment
  approval and remote console need `operator`+; audit log records the user.
- Unauthenticated mode stays available behind an explicit flag for existing
  installs, with a startup warning; PXE/ignition/enroll endpoints keep their
  current token-based access.

## Fleet (Flight Control)
- F1: `flightctl` addon (api, worker, PostgreSQL, Redis) via its upstream
  Helm chart as an Argo CD Helm App, TLS via cert-manager, OIDC wired to A1's issuer.
- F2: Booty proxy for enrollment tokens (CLI/QR/Ignition snippet),
  approve/reject with labels, device list/detail, events.
- F3: fleets, `TemplateVersion` history, rollouts (BatchSequence,
  disruptionBudget), pause/rollback, GitOps-aware like Z6.
- F4: resume/decommission (typed confirmation), rendered-spec drift view,
  audited remote console over WebSocket.
- F5: workstation OpenTelemetry collector config and health views; Trivy and
  Cosign checks on rollout target images.

## Open items
- Out of scope (decided): Vault key provider, KubeStellar tunnel transport,
  Harbor/Argo Workflows image factory. MCP tools deferred.
- Helm: consume upstream charts directly as Argo CD Helm Applications
  (`spec.source.chart` + `targetRevision`), as the existing Helm addons do,
  with Booty-rendered values and Renovate bumping the chart version. The
  spec's no-Helm rule is not adopted.
- Testing: parsers use captured fixtures; CI runs agent integration tests
  against file-backed pools (`truncate` + `zpool create` on a runner with
  `zfsutils-linux`). SMART, SES enclosures, TPM2/Tang and real disks have no
  e2e environment and are covered by fixture tests only.

## Status (F5)

Done: telemetry collector addon + alert rules, otelcol config provider,
device health API/CLI/UI, Trivy/Cosign image checks with rollout gate,
typed audited override, CLI and web support. Unit tests and helm render pass.

Not verified on hardware: OTLP end-to-end through the flightctl gateway,
on-device node_exporter metrics, Trivy/Cosign pods against a real registry,
alert firing. Settings page has no telemetry/image-check form yet (CLI/API only).
Real-environment checklist: [verification-checklist.md](../verification-checklist.md).
