# Homelab Platform: Solo-to-Fleet OS-Agnostic Homelab, GitOps Core, Apps & Alerting

Booty expands from a PXE/netboot cluster provisioner into an opinionated, thin
homelab management layer that turns any fresh Linux host into a self-updating,
monitored GitOps homelab (`solo` mode), scales cleanly one-way into a multi-node
cluster (`fleet` mode — via OS-agnostic Linux joins and/or classic PXE/HTTP
netboot), manages services via Artifact Hub and third-party Helm charts, and
routes alerts to user-chosen destinations (Discord, Slack, ntfy, webhooks,
SMTP).

Functionally, this packages the `~/Code/homelab` GitOps architecture (Cilium,
Envoy Gateway, Gitea, Argo CD app-of-apps, Renovate + `pr-gate` +
`deploy-watchdog`, and de-noised monitoring/alerting) into a turnkey experience
where users only worry about what to install.

---

## Decisions (user, 2026-11-30)

| Topic | Decision |
|---|---|
| **OS independence** | Ignore the underlying Linux distro. Booty bootstraps any fresh Linux host via static `k0s` (embeds containerd, kubelet, etcd, kube-proxy) with no distro package manager dependencies. Classic PXE/Flatcar/CoreOS/Bluefin netboot stays intact as an optional fleet expansion path into the same cluster. |
| **Binaries & install UX** | `booty` runs as a systemd service (`booty.service`) on the control-plane host (and as CronJob subcommands); `bootyctl` is the operator/bootstrap CLI (`up`, `join`, `fleet`, `app`, `alert`, `status`, `kubeconfig`) working locally or remotely against `--server`. |
| **Solo → Fleet scaling** | One-way ratchet (`solo` → `fleet`). Downgrading `fleet` → `solo` is **not supported** and refused. Promoting from `solo` to `fleet` requires explicit acknowledgement after displaying a clear warning (irreversibility, reachable LAN endpoint requirement, local-path storage node affinity, and optional fleet upgrades). |
| **GitOps source of truth** | GitOps-native. Booty bootstraps Gitea + Argo CD once, seeds the `homelab/homelab` repo, and from then on commits app installs, value edits, routes, and alert configs to Gitea so Argo CD reconciles everything and Renovate automatically tracks updates. Secrets go into Kubernetes Secrets only — never Git. |
| **CNI** | **Cilium** by default (matches `~/Code/homelab`; strong flexibility for modest overhead). |
| **Networking & exposure** | Configurable; support both **Simple / Day-0** (Envoy Gateway on host ports `80/443`, `<app>.<ip>.nip.io` or LAN hostname, local CA) and **Custom Domain / Fleet** (custom domain + MetalLB L2 IP pool + `cert-manager` ACME/local CA), switchable later via GitOps. |
| **Storage** | `local-path-provisioner` as default `StorageClass` out of the box so PVCs bind immediately on a single node; pluggable for NFS/Longhorn/democratic-csi. |
| **Gitea database** | **SQLite** default for lean solo installs; optional **CloudNativePG (Postgres)** toggle for fleet/HA. |
| **Monitoring profiles** | Two profiles sharing one Alerts UI & receiver config: **`lite`** (solo default — built-in Booty health/alert loop + sustained-failure history, ~0 extra RAM/pods) and **`prometheus`** (full `kube-prometheus-stack` + Grafana + Alertmanager with de-noised homelab defaults, toggleable anytime). |
| **Renovate suite** | Bundle everything from `~/Code/homelab`: `renovate.json` (3-day soak, semver/registry rules), Renovate CronJob, `pr-gate` (non-Docker-Hub soak timer + held-PR flagging), and `deploy-watchdog` (sustained-degraded auto-revert with stateful/infra guardrails). Port `pr-gate` and `deploy-watchdog` into `booty` as Go subcommands (`booty pr-gate`, `booty deploy-watchdog`) — no Python/ConfigMap drift. |
| **Apps & Helm charts** | Curated homelab catalog + live **Artifact Hub** search (API proxy/cache with default `values.yaml` & `values-schema.json`) + arbitrary third-party HTTP/OCI Helm repos. |
| **Alert destinations** | First-class support for Discord, Slack, ntfy, Pushover, SMTP, and generic webhooks. Unified notification bus: cluster alerts, `pr-gate` held PRs, and `deploy-watchdog` reverts all route through the user's configured receiver(s). |
| **Auth / trust model** | LAN-trusted for v1 (consistent with `docs/trust-model.md`). Auth/OIDC (e.g., Pocket ID) deferred. |

---

## Facts the design rests on (verified)

- **Booty already has the cluster core:** `pkg/cluster/pki` generates and persists RSA/ECDSA CAs + `AdminKubeconfig(endpoint)`; `pkg/cluster/token` generates kubeadm/k0s bootstrap tokens and pre-shared Secrets; `pkg/cluster/k0s` pins and verifies the static `k0s` binary (`v1.36.4+k0s.0`); `pkg/kubeadm.Minter` mints 1-hour worker tokens through the K8s API; `pkg/cni` pins Cilium; `pkg/cluster/k8s` is a lightweight, zero-`client-go` `net/http` Kubernetes client.
- **Zero-rebuild solo → fleet scaling with `k0s`:** Running `k0s controller -c /etc/k0s/k0s.yaml --enable-worker --no-taints --disable-components=helm,autopilot` (with etcd, **never** `--single`, which disables etcd and joins) allows a single-node cluster to schedule all workloads on day 0 and accept joining workers later with zero cluster rebuild or downtime.
- **Gitea ↔ Argo CD bootstrap:** Argo CD's multi-source `Application` pattern (upstream Helm chart + `$values/<app>/values.yaml` from local Gitea, `ServerSideApply=true`) is proven in `~/Code/homelab`. Bootstrapping Gitea first (minimal manifest or rendered chart with matching labels), seeding `homelab/homelab` via Gitea's REST API, and then applying Argo CD + `argocd-apps/bootstrap.yaml` lets Argo CD adopt Gitea and itself cleanly without split-brain.
- **Prometheus Operator `AlertmanagerConfig` scope:** By default, `AlertmanagerConfig` CRs only match alerts in their own namespace. Setting `alertmanagerConfigMatcherStrategy: { type: None }` in `kube-prometheus-stack` values enables Booty-managed `AlertmanagerConfig` CRs in `monitoring` to route cluster-wide alerts cleanly while referencing webhook URLs via `secretKeyRef` (never putting secrets in Git).
- **Artifact Hub public API:** `GET https://artifacthub.io/api/v1/packages/search?kind=0&ts_query_web=...` searches Helm charts; `GET https://artifacthub.io/api/v1/packages/helm/{repo}/{pkg}` returns repo URL, available versions, default `values.yaml`, `values_schema`, README, and verified/official flags without authentication.
- **Existing `booty` compatibility:** Default mode (`--platform=off`, or classic flags without `bootyctl up`) keeps Booty 100% backwards-compatible with existing PXE/iPXE/Bluefin/Flatcar deployments and golden tests.

---

## Out of scope (v1)

- **Fleet → Solo downgrade** (explicitly unsupported and refused).
- **HA multi-controller `k0s`** (`controlPlaneEndpoint` remains the VIP/DNS HA hook, as in `docs/cluster.md`).
- **Built-in authentication / RBAC / OIDC** on Booty's UI/API (LAN-trusted for v1; Pocket ID can be installed as a catalog app later).
- **Built-in distributed storage** (Longhorn/Rook/democratic-csi are optional installable apps, not mandatory day-0 infra).
- **Air-gapped registry mirroring** (Booty caches the `k0s` binary for joining workers, not arbitrary container images).
- **Direct destructive host OS management** (Booty never invokes `apt`/`dnf`/`pacman` or modifies host distro packages).

---

## 1. Solo → Fleet Lifecycle & One-Way Ratchet

### Platform Modes

Persisted atomically in `--dataDir/platform/state.json` (0600):

```json
{
  "mode": "solo",
  "clusterName": "homelab",
  "controlPlaneEndpoint": "192.168.1.50",
  "networking": {
    "exposure": "simple",
    "domain": "",
    "metallbPool": "",
    "tls": "local-ca"
  },
  "monitoring": "lite",
  "giteaDB": "sqlite",
  "pxeEnabled": false,
  "bootstrap": {
    "phase": "ready",
    "completedAt": "2026-11-30T18:00:00Z"
  },
  "promotedAt": null
}
```

| Mode | Meaning |
|---|---|
| `off` | Classic Booty (PXE/iPXE/Bluefin server only — 100% existing behaviour). |
| `solo` | Single Linux node running `k0s` (controller+worker, untainted, etcd enabled), `booty.service`, and the homelab platform stack. Worker join/enrollment endpoints return `409 Conflict`. |
| `fleet` | Multi-node cluster. Enrollment endpoints active (`bootyctl join`, cached `k0s` binary download, short-lived join tokens, optional PXE/ProxyDHCP). Cannot transition back to `solo`. |

### Solo Setup (`bootyctl up`)

Run on any fresh x86_64/arm64 Linux host with systemd:

```bash
bootyctl up \
  [--ip 192.168.1.50] \
  [--domain homelab.example.com] \
  [--metallb-pool 192.168.1.240-192.168.1.250] \
  [--monitoring lite|prometheus] \
  [--gitea-db sqlite|postgres] \
  [--data-dir /var/lib/booty]
```

Steps performed idempotently by `bootyctl up`:
1. **Preflight:** Verify Linux, systemd, root/sudo, cgroups, non-loopback LAN IP (auto-detected via default route or `--ip`), ports `6443` / `8080` / `80` / `443` available, disk space & RAM advisory (warns if `--monitoring=prometheus` on <6 GiB RAM).
2. **Install pinned `k0s`:** Download (or reuse cached) `k0s` binary to `/usr/local/bin/k0s`, verify sha256 against `pkg/cluster/k0s` pin, cache a copy in `--dataDir/cluster/bin/k0s` for future fleet joins.
3. **Generate cluster PKI & config:** Initialize `--dataDir/cluster/pki` via `pkg/cluster/pki`, write `/var/lib/k0s/pki/*`, `/etc/k0s/k0s.yaml` (`spec.network.provider: custom` for Cilium, `spec.api.externalAddress: <ip>`), and `/var/lib/k0s/manifests/booty/tokens.yaml`.
4. **Start `k0s`:** Install & enable `k0scontroller.service` running:
   ```
   /usr/local/bin/k0s controller -c /etc/k0s/k0s.yaml --enable-worker --no-taints --disable-components=helm,autopilot
   ```
   Wait for `/readyz`, install Cilium (`pkg/cni`), wait for local node `Ready`.
5. **Install & start `booty.service`:** Write `/etc/booty/booty.env` and `/etc/systemd/system/booty.service` (configured with `--platform=solo --clusterDistribution=k0s --controlPlane=managed --cni=cilium --dataDir=/var/lib/booty --serverIP=<ip>`), enable & start it.
6. **Run Day-0 platform bootstrap:** Stream live progress from `GET /platform/status` in `bootyctl up` until Gitea, Argo CD, Renovate, networking, and monitoring are healthy, then print URLs and initial break-glass credentials pointer (`bootyctl credentials`).

### One-Way Promotion: Solo → Fleet (`bootyctl fleet promote` / UI Modal)

**Refusal of downgrade:** Any attempt to set `mode=solo` when `mode==fleet` (CLI, API `POST /platform/mode`, or flag conflict on restart) fails closed with `409 Conflict: fleet mode cannot be downgraded to solo mode`.

**Warning & confirmation before promotion:** Both `bootyctl fleet promote` and the Web UI **Scale to Fleet** modal MUST display and require explicit confirmation (`--yes` / typed confirmation in UI) covering:
1. **Irreversible transition:** Promoting from Solo to Fleet is one-way and cannot be reversed.
2. **Stable control-plane endpoint:** Joining nodes connect to `<controlPlaneEndpoint>:6443`. Ensure this IP has a DHCP reservation, static IP, or VIP/DNS name. (Promotion is **blocked** if endpoint is loopback or unset.)
3. **Storage node affinity:** Existing volumes on `local-path` are bound to this node's disk. Multi-node workloads needing movable/shared storage should install a shared StorageClass (NFS / democratic-csi / Longhorn).
4. **Optional fleet upgrades (selectable checkboxes/flags, none forced):**
   - Enable MetalLB with an L2 IP pool and switch Envoy Gateway to a LoadBalancer VIP.
   - Upgrade monitoring from `lite` to `prometheus` (`kube-prometheus-stack`).
   - Enable PXE / ProxyDHCP netboot for bare-metal Flatcar/CoreOS/Bluefin nodes.

**What promotion executes (zero downtime, zero cluster rebuild):**
1. Validates pre-flight checks (reachable endpoint, cluster healthy, bootstrap complete).
2. Atomically updates `state.json` → `mode: "fleet"`, records `promotedAt`.
3. Activates fleet enrollment API endpoints (`/fleet/join-token`, `/fleet/k0s`, `/fleet/join.sh`, `/fleet/nodes`).
4. Commits any opted-in fleet upgrades (MetalLB pool, monitoring switch) to Gitea so Argo CD reconciles them.
5. Prints a ready-to-run `bootyctl join` command (and optional `curl | sudo sh` one-liner) with a short-lived enrollment token.

**Optional control-plane tainting:** The control plane stays untainted during promotion so nothing gets stranded. Once ≥1 worker node is `Ready`, the UI/CLI offers an optional toggle to taint the control plane (`bootyctl fleet taint-cp`).

### Joining an Existing Fleet (`bootyctl join`)

Run on any additional fresh Linux host:

```bash
bootyctl join http://192.168.1.50:8080 --token <enrollment-token> [--hostname worker-02]
```

1. Contacts Booty's `POST /fleet/enroll` (fails with `409` if target Booty is still in `solo` mode).
2. Receives:
   - Minted 1-hour `k0s` worker join token (from Booty's existing `kubeadm.Minter` + `cluster.K0sWorkerToken`).
   - SHA-256 + URL to download the pinned `k0s` binary directly from Booty (`GET /fleet/k0s`), avoiding redundant GitHub downloads.
   - Node identity registration in Booty's node/hardware inventory (`os: "linux"`, `role: "worker"`, `mode: "joined"`).
3. Installs `/usr/local/bin/k0s`, writes `/etc/k0s/token` (0600), installs & starts `k0sworker.service`.
4. Installs a lightweight systemd timer (`booty-node-health.timer`, every 5m) that POSTs basic host health (kernel, distro, failed units, disk usage) to Booty's existing `POST /health` endpoint so OS-agnostic Linux workers appear cleanly alongside PXE/Bluefin hosts in Booty's UI and `lite` monitor.

---

## 2. Platform Stack & Day-0 Bootstrap State Machine

Booty drives bootstrap via an idempotent, resumable state machine in `pkg/platform/bootstrap.go` using `pkg/cluster/k8s` extended with Server-Side Apply (`PATCH ...?fieldManager=booty&force=true`, content-type `application/apply-patch+yaml`). Each step records status (`pending | running | ready | failed`, last error, timestamps) exposed at `GET /platform/status`.

### Bootstrap Order (Solving Gitea ↔ Argo CD)

```
1. cluster-ready    Wait for k0s /readyz + control-plane Node Ready + Cilium Ready
2. storage          Apply local-path-provisioner manifest, mark default StorageClass
3. networking       Apply Envoy Gateway (+ MetalLB if configured + cert-manager + ClusterIssuer)
4. gitea-bootstrap  Generate random gitea-admin Secret (if absent), deploy lean Gitea
                    (SQLite default; or CNPG + Postgres if --gitea-db=postgres),
                    wait for Gitea /api/healthz
5. gitops-seed      Via Gitea REST API (idempotent):
                    - Create org `homelab` + repo `homelab/homelab`
                    - Mint scoped tokens -> K8s Secrets:
                        argocd/gitea-repo-secret
                        renovate/renovate-token
                        booty/gitea-token (stored in --dataDir/platform/gitea.token, 0600)
                    - Commit initial GitOps tree to `main` (skipped if already seeded)
6. argocd-bootstrap Apply pinned Argo CD core manifests + argocd/gitea-repo-secret +
                    argocd-apps/bootstrap.yaml (`homelab-apps` app-of-apps)
7. argocd-adopt     Wait for `homelab-apps` to sync: Argo CD adopts argocd, gitea,
                    envoy-gateway, cert-manager, renovate, and (if enabled) monitoring
                    via ServerSideApply=true
8. ready            Platform ready; Booty switches to steady-state GitOps management
```

### Seeded `homelab/homelab` Repo Layout

Directly mirrors `~/Code/homelab`:

```
homelab/homelab (main)
├── renovate.json                     # 3-day soak, non-Docker-Hub soak rules, guardrails
├── argocd-apps/
│   ├── bootstrap.yaml                # app-of-apps root (excludes bootstrap.yaml)
│   ├── argocd.yaml                   # multi-source: argo-helm + $values/argocd/values.yaml
│   ├── gitea.yaml                    # multi-source: gitea chart + $values/gitea/values.yaml
│   ├── envoy-gateway.yaml            # gateway-helm + Gateway/HTTPRoutes
│   ├── cert-manager.yaml             # cert-manager + ClusterIssuers
│   ├── metallb.yaml                  # (included when MetalLB enabled)
│   ├── renovate.yaml                 # Renovate + booty pr-gate + booty deploy-watchdog
│   ├── monitoring.yaml               # (included when monitoring == prometheus)
│   └── <user-installed-app>.yaml     # committed by Booty App Catalog
├── argocd/values.yaml
├── gitea/values.yaml
├── envoy-gateway/
│   ├── values.yaml
│   ├── gateway.yaml
│   └── routes/<app>.yaml
├── cert-manager/
│   ├── values.yaml
│   └── clusterissuers.yaml
├── metallb/                          # (when enabled)
│   ├── values.yaml
│   └── crs/pool.yaml
├── renovate/
│   ├── renovate.yaml                 # CronJob + initContainer `booty pr-gate --soak-only`
│   ├── pr-gate-cronjob.yaml          # CronJob `booty pr-gate`
│   └── deploy-watchdog-cronjob.yaml  # CronJob `booty deploy-watchdog`
├── monitoring/                       # (when prometheus enabled)
│   ├── values.yaml                   # de-noised defaultRules + inhibit_rules + matcherStrategy: None
│   ├── alertmanager-config.yaml      # Booty-managed AlertmanagerConfig referencing K8s Secrets
│   └── rules/<pack>.yaml             # toggleable PrometheusRule packs
└── <user-installed-app>/
    ├── values.yaml
    └── route.yaml                    # (optional HTTPRoute)
```

### Configurable Networking Modes

| Mode | Ingress / Gateway | Hostnames | TLS | When to use |
|---|---|---|---|---|
| `simple` (Solo default) | Envoy Gateway bound via hostPort `80/443` (or NodePort fallback) | `<app>.<node-ip>.nip.io` (zero DNS setup) or custom LAN hostname | Self-signed Booty/cert-manager local CA (root CA downloadable from UI) | Fresh single Linux box with zero router/DNS config |
| `custom` (Domain / Fleet) | Envoy Gateway behind MetalLB LoadBalancer VIP (or hostPort if no MetalLB pool) | `<app>.<domain>` (e.g. `gitea.homelab.example.com`) | `cert-manager` ACME (HTTP-01 / DNS-01) or local CA | Custom domain, multi-node fleet, or existing DNS/AdGuard |

Switching `simple` → `custom` (or adding a MetalLB pool) in Booty updates `state.json` and commits the updated `metallb/`, `envoy-gateway/`, `cert-manager/`, and `routes/` files to Gitea.

---

## 3. Bundled Renovate Automation Suite

All three pieces from `~/Code/homelab/renovate/` are bundled and maintained as first-class Go code in Booty (no embedded Python scripts or ConfigMap duplication):

1. **`renovate.json` (seeded into `homelab/homelab`):**
   - Enabled managers: `kubernetes`, `argocd`, `helm-values`, `dockerfile`, `github-actions`.
   - 3-day `minimumReleaseAge` with `automerge: true` for minor/patch/digest during a configurable weekday window; majors & `needs-plan` charts (Argo CD, Cilium, MetalLB, etc.) PR-only.
   - Non-Docker-Hub registry soak rule (`pr-gate/soak` status check, `ignoreTests: false`, `rebaseWhen: conflicted`).
   - `no-auto-revert` label rule automatically kept in sync with stateful/infra apps (`gitea`, `argocd`, `cilium`, `metallb`, `monitoring`, `renovate`, plus any user app flagged `stateful: true` in Booty).
2. **`booty pr-gate` subcommand:**
   - `--soak-only`: Runs as Renovate CronJob's `initContainer` (using the `booty` image). Finds open Renovate PRs carrying the `pr-gate/soak` marker and posts commit status `pending` (< 3 days) or `success` (≥ 3 days) via Gitea API.
   - Default mode (scheduled CronJob): Classifies open PRs held by `major`, `needs-plan`, `soak-restarting`, or `automerge-exempt`, applies `pr-gate/flagged`, and emits a notification through Booty's unified alert endpoint (`POST http://<booty>/alerts/notify`).
3. **`booty deploy-watchdog` subcommand:**
   - Scheduled CronJob (every 10m). Reads Argo CD `Application` CRs via `pkg/cluster/k8s`.
   - Identifies apps in `Degraded`/`Missing` or failed sync phase.
   - Confirms sustained failure (≥ 14 minutes) using **either**:
     - Prometheus query (`argocd_app_info`) when `monitoring == prometheus`, **or**
     - Booty's built-in `lite` monitor history (`GET http://<booty>/monitor/apps/<name>/history`) when `monitoring == lite`.
   - Applies all safety guards from `~/Code/homelab/renovate/deploy_watchdog.py`: commit age window (5m–6h), max cluster-wide degraded cap (3), max files cap (10), 24h cooldown, and `NO_AUTO_REVERT` list.
   - Pushes a revert commit via Gitea contents API, labels/comments the Renovate PR (`auto-reverted`), closes re-proposed PRs for reverted versions, and sends a notification through Booty's unified alert endpoint.

---

## 4. App Catalog, Artifact Hub & Third-Party Helm Charts

### Catalog Sources (`pkg/catalog`)
1. **Curated Homelab Catalog** (embedded JSON/YAML presets in Booty): Popular homelab services with sane default values, resource requests, exposure port hints, and stateful flags (e.g., Homepage, Vaultwarden, AdGuard, Tailscale Operator, CloudNativePG, Velero, Jellyfin, Loki, Pocket ID, Uptime Kuma).
2. **Artifact Hub Live Search** (`GET /apps/catalog/search?q=...`):
   - Proxies `https://artifacthub.io/api/v1/packages/search?kind=0&...` with short TTL in-memory cache.
   - Detail endpoint (`GET /apps/catalog/artifacthub/{repo}/{pkg}`) fetches chart versions, repo URL, official/verified badges, README, default `values.yaml`, and optional `values-schema.json`.
3. **Third-Party / Custom Helm Repos** (`GET/POST/DELETE /apps/repos`):
   - Users register any HTTP Helm repository (`https://...` — Booty fetches & parses `index.yaml` on demand) or OCI chart reference (`oci://...`, using Booty's existing `oras-go` dependency!).
   - Direct "Install from Chart URL" flow for one-off charts without registering a repo.

### Install / Update / Remove Flow (GitOps-Native)

1. User selects a chart (curated, Artifact Hub, or custom Helm/OCI) and configures:
   - App name, namespace, target chart version
   - Exposure toggle (creates an `HTTPRoute` on Envoy Gateway for `<app>.<base-domain>` + service name/port)
   - `values.yaml` (YAML editor with diff against upstream defaults; schema-driven quick fields when `values-schema.json` exists)
   - Update policy: `automerge` (default) vs `manual-pr`, and `stateful` flag (adds app to `no-auto-revert`)
   - Optional **Secrets** drawer: key/value pairs written directly to a Kubernetes `Secret` in the app's namespace (`POST /apps/{name}/secrets`), never committed to Git.
2. Booty atomically commits via Gitea API (`POST /api/v1/repos/homelab/homelab/contents` / batch `change_files`):
   - `argocd-apps/<name>.yaml` (multi-source Argo `Application` with `targetRevision`, Helm repo/OCI URL, and `$values/<name>/values.yaml`)
   - `<name>/values.yaml`
   - `envoy-gateway/routes/<name>.yaml` (if exposed)
   - Updates `renovate.json` / watchdog config if marked `manual-pr` or `stateful`.
3. Booty annotates the Argo `Application` for immediate refresh (`argocd.argoproj.io/refresh: hard`) so sync starts in seconds instead of waiting 3 minutes.
4. **Uninstall:** Removes the app's files in one Gitea commit (Argo CD prunes resources; optionally preserves PVCs and prompts before deleting Secrets).
5. **Live App Status (`GET /apps`):** Merges:
   - Argo CD `Application` CRs (sync status, health status, deployed revision, message)
   - Pods in the app's namespace (ready counts, restarts)
   - Open Renovate PRs in Gitea referencing `<name>` (so users see pending updates & can click through to Gitea or approve/merge).

---

## 5. Unified Monitoring & Alerting (`lite` vs `prometheus`)

### Shared Receiver & Routing Model (`pkg/alerts`)

Users configure notification destinations **once** in Booty (`--dataDir/platform/alerts.json` for non-secret structure; secrets stored in K8s Secret `monitoring/booty-alert-secrets` and/or local 0600 secret store):

- **Supported receiver types:**
  - **Discord** (webhook URL; native Alertmanager `discord_configs` + native Booty Discord embed formatter in `lite` mode)
  - **Slack** (webhook URL + optional channel)
  - **ntfy / Gotify** (server URL, topic, optional bearer token)
  - **Pushover** (user key + API token)
  - **SMTP / Email** (host, port, credentials, from/to)
  - **Generic Webhook** (URL, optional custom headers/bearer token — works with n8n, Hermes, Home Assistant)
- **Routing controls:** Severity filter (`critical`, `warning`, `info`), repeat interval (default `12h`), group wait (`2m`), quiet/mute rules.
- **Unified notification endpoint (`POST /alerts/notify`):** Internal endpoint used by `booty pr-gate`, `booty deploy-watchdog`, and `booty autopilot` so OS rollbacks, held PRs, and auto-reverts land in the exact same Discord/Slack/ntfy channel(s).
- **Test Alert (`POST /alerts/test`):** Sends a real test notification through the active pipeline (Booty dispatcher in `lite` mode; Alertmanager `/api/v2/alerts` in `prometheus` mode) and returns delivery success/error immediately.

### `lite` Mode (Solo Default — Built Into `booty`)

Runs inside `booty` (`pkg/monitor`) on a 30s ticker — **zero additional pods, ~0 extra RAM**:
- **Evaluators:**
  - **Nodes:** `NodeNotReady` (>5m), `NodeUnreachable`, `NodeDiskPressure`, `NodeMemoryPressure`, host `/health` failed systemd units & root disk >85% / >92%.
  - **Workloads:** `PodCrashLooping` (>10m), `PodOOMKilled`, `DeploymentReplicasMismatch` (>10m), `CronJobFailedNoRecovery`.
  - **GitOps:** `ArgoAppDegraded` (>15m), `ArgoAppOutOfSync` (>30m).
  - **Certificates:** `CertExpiringSoon` (<14d) via cert-manager `Certificate` CR status.
- **Root-cause inhibition:** When any node is `NotReady`/`Unreachable`, suppresses cluster-wide pod/daemonset symptom alerts (mirroring `~/Code/homelab/monitoring/values.yaml`).
- **Health ring buffer:** Persists rolling 60-minute state transitions for nodes and Argo CD apps (`GET /monitor/apps/{name}/history`) so `booty deploy-watchdog` can verify 15-minute sustained degradation without Prometheus.
- **Silences & active alerts:** Full parity (`GET /alerts/active`, `GET/POST/DELETE /alerts/silences`) backed by Booty's state file.

### `prometheus` Mode (Full / Fleet Upgrade)

Toggling monitoring to `prometheus` (`bootyctl platform monitoring prometheus` or UI toggle):
1. Commits `argocd-apps/monitoring.yaml` (`kube-prometheus-stack`), `monitoring/values.yaml` (with `~/Code/homelab`'s de-noised `defaultRules.disabled`, root-cause `inhibit_rules`, and `alertmanagerConfigMatcherStrategy: None`), and enabled `PrometheusRule` packs to Gitea.
2. Creates/updates K8s Secret `monitoring/booty-alert-secrets` with receiver webhook URLs/tokens and commits `monitoring/alertmanager-config.yaml` (`AlertmanagerConfig` CRs referencing those Secrets — **zero secrets in Git**).
3. Once Alertmanager & Prometheus are Ready, pauses Booty's `lite` cluster-alert evaluator (preventing duplicate pages), proxies `/alerts/active` and `/alerts/silences` to Alertmanager's API, and switches `booty deploy-watchdog` to query Prometheus.
4. **Toggleable Rule Packs** (committed as separate `PrometheusRule` files in `monitoring/rules/`):
   - `core-cluster` (enabled by default: node health, disk filling, cert expiry, KubeNodeEviction at warning)
   - `gitops` (enabled by default: ArgoAppDegraded, ArgoAppOutOfSync, CronJobFailedNoRecovery)
   - `workloads` (enabled by default: CrashLoopBackOff, OOMKilled, PVC filling)

---

## 6. Package Layout, APIs, CLI & Web UI

### Go Packages

| Package | Responsibility |
|---|---|
| `cmd/bootyctl/` | New CLI binary (`up`, `join`, `fleet`, `status`, `kubeconfig`, `credentials`, `app`, `alert`, `platform`). Talks to Booty HTTP API for remote ops; performs local systemd/`k0s` setup for `up`/`join`. |
| `cmd/prgate.go`, `cmd/watchdog.go` | New `booty pr-gate` and `booty deploy-watchdog` subcommands. |
| `pkg/cluster/k8s/` | Extend existing lightweight client with Server-Side Apply, generic unstructured CRD GET/LIST/APPLY/DELETE (`Application`, `AlertmanagerConfig`, `PrometheusRule`, `Certificate`, `HTTPRoute`), and Secret CRUD. |
| `pkg/platform/` | Mode state machine (`off`/`solo`/`fleet`), one-way promotion guard & pre-flight checks, Day-0 bootstrap orchestrator, embedded GitOps starter templates (Go `embed`), networking/storage/monitoring config rendering. |
| `pkg/gitea/` | Minimal stdlib `net/http` Gitea REST client (org/repo creation, token minting, atomic file read/write/commit, PR listing, commit status, labels/comments). |
| `pkg/catalog/` | Curated embedded app catalog, Artifact Hub API client + cache, custom HTTP Helm `index.yaml` parser, OCI chart inspector (`oras-go`), GitOps manifest generator for apps. |
| `pkg/alerts/` | Receiver config store, K8s Secret syncer, `AlertmanagerConfig` renderer, native `lite` alert dispatcher (Discord/Slack/ntfy/Pushover/SMTP/Webhook), Alertmanager v2 API client, Test Alert runner. |
| `pkg/monitor/` | `lite` monitoring poll loop, evaluators, root-cause inhibition, silence store, and 60-minute Argo/node health ring buffer for `deploy-watchdog`. |
| `pkg/renovate/` | Go implementation of `pr-gate` soak/flagging and `deploy-watchdog` sustained-degraded auto-revert + `renovate.json` helper. |
| `pkg/server/` | New HTTP handlers wired into `Server` mux (zero collisions with existing 29 routes). |

### HTTP API Surface (additions to `pkg/server`)

- **Platform & Fleet:**
  - `GET /platform/status` — mode (`off|solo|fleet`), bootstrap steps & progress, URLs, monitoring profile, networking config.
  - `POST /platform/promote` — one-way `solo` → `fleet` promotion (requires `{"confirm": true, ...}`; returns `409` if already `fleet` or pre-flight fails).
  - `POST /platform/config` — update networking mode, MetalLB pool, monitoring profile (`lite` ↔ `prometheus`), or Gitea DB option (commits via Gitea).
  - `GET /cluster/kubeconfig` — returns minted admin kubeconfig (existing `pki.AdminKubeconfig`).
  - `POST /fleet/enroll`, `GET /fleet/k0s`, `GET /fleet/join.sh` — active only in `fleet` mode (`409` in `solo`).
- **Apps & Catalog:**
  - `GET /apps` — installed Argo CD apps + pod health + open Renovate PRs.
  - `POST /apps`, `PUT /apps/{name}`, `DELETE /apps/{name}` — install/update/uninstall via Gitea commit.
  - `GET/PUT/DELETE /apps/{name}/secrets` — manage K8s Secrets for an app (keys listed, values write-only).
  - `GET /apps/catalog` — curated apps; `GET /apps/catalog/search?q=` — Artifact Hub search; `GET /apps/catalog/artifacthub/{repo}/{pkg}` — chart detail/defaults/schema.
  - `GET/POST/DELETE /apps/repos` — third-party Helm repos + chart listing.
- **Alerts & Monitoring:**
  - `GET/POST/PUT/DELETE /alerts/receivers` — receiver CRUD (secrets redacted on GET).
  - `POST /alerts/test` — send test alert.
  - `GET /alerts/active`, `GET/POST/DELETE /alerts/silences` — live alerts & silences (dispatched to `lite` or Alertmanager).
  - `GET/PUT /alerts/rules` — toggle homelab rule packs.
  - `POST /alerts/notify` — internal unified notification bus (`pr-gate`, `deploy-watchdog`, `autopilot`).
  - `GET /monitor/apps/{name}/history` — `lite` sustained-health history for `deploy-watchdog`.

### Web UI Views (`web/src/views/`)

- **Platform / Overview (enhanced `HomeView.vue`):** Mode badge (`Solo` / `Fleet`), Day-0 bootstrap progress checklist, core service links (Gitea, Argo CD, Grafana when enabled), and **"Scale to Fleet"** action with explicit one-way warning modal.
- **`AppsView.vue`:** Installed apps grid (sync/health badges, version, Renovate PR indicator, quick edit/uninstall) + **"Install App"** catalog browser (Curated tab, Artifact Hub live search tab, Custom Helm/OCI URL tab) with YAML values editor & Secrets drawer.
- **`AlertsView.vue`:** Receivers list (Discord, Slack, ntfy, Pushover, SMTP, Webhook) with **"Send Test Alert"**, active firing alerts + 1-click silence, and toggleable rule packs.
- **Fleet / Nodes (enhanced `HostsView.vue`):** Shows OS-agnostic joined Linux workers alongside PXE/Bluefin/Flatcar hosts, plus a **"Add Node"** drawer showing the `bootyctl join` command & one-liner (only after promoting to Fleet).

---

## 7. Phased Delivery & Verification Plan

Each phase is self-contained, reviewable, and verified before moving to the next:

### Phase 1 — `bootyctl`, OS-Agnostic Solo Mode, & One-Way Solo → Fleet
- **Scope:** `cmd/bootyctl`, `pkg/platform` state + mode ratchet, `k0s` non-`--single` solo controller installer, Cilium + `local-path-provisioner` bootstrap, `booty.service` installer, `GET /cluster/kubeconfig`, `bootyctl fleet promote` (with warning + confirmation + `fleet` → `solo` refusal), `bootyctl join` + `booty-node-health.timer`, and `pkg/cluster/k8s` Server-Side Apply + CRD helpers.
- **Verification:** Go unit/race tests (`state` ratchet, pre-flight checks, enrollment `409` in solo mode, systemd/k0s config golden tests); end-to-end test in two fresh Linux VMs (VM1 `bootyctl up` → verify single-node Cilium + PVC bind → `bootyctl fleet promote` → VM2 `bootyctl join` → verify 2-node Ready cluster with zero rebuild).

### Phase 2 — Day-0 GitOps Core Bootstrap & Configurable Networking
- **Scope:** `pkg/gitea` client, `pkg/platform/bootstrap.go` state machine, embedded GitOps templates (`envoy-gateway`, `cert-manager`, optional `metallb`, `gitea` SQLite/CNPG, `argocd` app-of-apps), `simple` vs `custom` exposure modes, `GET /platform/status`, and bootstrap progress in `bootyctl up` + Web UI.
- **Verification:** Unit tests with fake K8s + fake Gitea servers covering idempotent re-runs and partial-failure resume; VM test verifying fresh Linux → Gitea seeded → Argo CD synced & green → apps reachable via `*.<ip>.nip.io` and custom domain.

### Phase 3 — Unified Monitoring (`lite` + `prometheus`) & Alerting UX
- **Scope:** `pkg/monitor` (`lite` evaluator, root-cause inhibition, ring buffer, silences), `pkg/alerts` (Discord/Slack/ntfy/Pushover/SMTP/Webhook dispatchers, K8s Secret sync, `AlertmanagerConfig` renderer, Alertmanager v2 proxy, Test Alert), `prometheus` toggle deploying de-noised `kube-prometheus-stack` via Gitea, `AlertsView.vue`, and `bootyctl alert`.
- **Verification:** Unit tests for inhibition logic, secret redaction (zero secrets in rendered Git YAML), Discord/Slack/ntfy payload formatting, and `lite` → `prometheus` handoff without duplicate alerts; live test alert verification to a webhook receiver in both modes.

### Phase 4 — Bundled Renovate Suite (`booty pr-gate`, `booty deploy-watchdog`)
- **Scope:** `pkg/renovate` + `booty pr-gate` + `booty deploy-watchdog` Go subcommands, seeded `renovate.json` + CronJob manifests, wiring to `POST /alerts/notify` and dual-backend sustained-degraded check (`lite` history + Prometheus).
- **Verification:** Comprehensive unit tests ported from `~/Code/homelab/renovate/` edge cases (soak timer, restarting soak, major/hold labels, `NO_AUTO_REVERT`, max-degraded cap, cooldown, revert commit creation, closing re-proposed PRs) against fake Gitea/K8s/Prometheus servers.

### Phase 5 — App Catalog, Artifact Hub & Third-Party Helm Charts
- **Scope:** `pkg/catalog` (curated presets, Artifact Hub search/detail proxy & cache, custom HTTP `index.yaml` + OCI Helm repos, GitOps commit writer), K8s Secret management API, live Argo + Pod + Renovate PR status aggregator, `AppsView.vue`, and `bootyctl app`.
- **Verification:** Unit tests with recorded Artifact Hub + Helm `index.yaml` fixtures and fake Gitea/K8s verifying generated Argo `Application` + `values.yaml` + `HTTPRoute` + `no-auto-revert` sync; end-to-end install, value edit, secret injection, and uninstall of a third-party Artifact Hub chart on a live cluster.
