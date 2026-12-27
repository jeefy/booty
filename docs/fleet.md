# Flight Control (fleet addon)

Booty can deploy [Flight Control](https://github.com/flightctl/flightctl)
(flightctl) for device management. Enable it with:

```sh
bootyctl platform fleet --enable [--domain fleet.home.lan] [--db-size 20Gi]
```

`bootyctl platform fleet --disable` removes it. Booty first deletes
`argocd-apps/flightctl.yaml` and the routes from Gitea, and Argo CD
deletes the Application. That runs the chart's `flightctl-cleanup` Job, a
post-delete hook, which Argo CD renders from `flightctl/values.yaml` and
`flightctl/extra/`. Booty keeps those files until the Application is gone,
then prunes them: it checks every 15 seconds for 20 minutes, and again on
every later `bootyctl platform` config change. Disabling spegel works the
same way.

Earlier builds pruned the values in the same commit as the Application.
Such an Application stays deleting, with a `DeletionError` that names the
missing `flightctl/values.yaml`. Put the file back in Gitea (from the
repository history) and the deletion finishes. Or remove the finalizers
that start with `post-delete-finalizer.argocd.argoproj.io` from the
Application (`kubectl -n argocd edit application flightctl`), which skips
the cleanup Job.

## What gets deployed

- `argocd-apps/flightctl.yaml`: the `oci://quay.io/flightctl/charts/flightctl`
  chart (pinned in `FleetChartVersion`, Renovate bumps it) into namespace
  `flightctl`, with values in `flightctl/values.yaml`. `remoteAccess.enabled`
  (the console relay, chart default on) is pinned to `true`. The UI, CLI artifacts,
  image builder and alerting components are off.
- `envoy-gateway/routes/flightctl.yaml`: TLS passthrough `TLSRoute`s for
  `api.<domain>` (port 3443), `agent-api.<domain>` (port 7443, mTLS from
  devices) and `agent-remote-access.<domain>` (port 7444, the device side
  of the remote console; agents derive it from their `agent-api` URL), and a `fleet-tls` passthrough listener for `*.<domain>` on
  `homelab-gateway`. The default domain is `fleet.<platform domain>`.
- Certificates: the chart builds its own CA (`flightctl-ca`) with
  cert-manager.
- Database and KV passwords live in `booty-fleet-db-*` and `booty-fleet-kv`
  Secrets. Booty creates them once when the addon is enabled, because the chart's
  `lookup()` does not work under Argo CD and would otherwise rotate them on every sync.

## Authentication

flightctl uses OIDC. Group names `flightctl-admin|operator|viewer|installer`
in the `groups` claim become roles, and everything goes into the `default` organization.

- **Bundled Dex** (default when `addons.dex` is on). Booty adds a `flightctl` static
  client to Dex. The client has the `client_credentials` grant (Dex ≥ 2.46, chart 0.26.0),
  and its service tokens carry the group `flightctl-operator`. The secret is generated,
  then stored as `flightctl/booty-fleet-client` and `dex/flightctl-oidc-client`. Booty records the local CA in
  `addons.fleet.issuerCA`, so flightctl can verify Dex.
- **External issuer**. Pass `--issuer https://idp... --client-id ...
  --client-secret ...`. The client must allow `client_credentials`.

## Status

`GET /api/fleet/status` (viewer) returns the endpoints, the server version and the
device count, as seen by Booty's service identity. The home page shows the result.

## Enrolling devices

Booty's flightctl identity is in the `flightctl-operator` and
`flightctl-installer` groups, so it can approve enrollment requests and
sign enrollment certificates (CSR signer `flightctl.io/enrollment`).

1. Create a bundle: web **Fleet → Enroll a device**, or
   `bootyctl fleet bundle --ttl 7d -l site=home [--format config|ignition|shell|install|qr]`.
   The bundle is `/etc/flightctl/config.yaml` with an enrollment certificate
   valid for the TTL (default 7d, 1h–365d). The `install` form and the QR
   code are a single-use `curl -fsSL <booty>/fleet/bundle/<id> | sudo sh`
   valid 15 minutes (ids are in memory; a Booty restart drops them).
2. The agent starts, sends an enrollment request, and it appears in the
   queue (live over `/api/fleet/stream`).
3. Approve with labels and an optional fleet:
   `bootyctl fleet enrollments approve <name> --fleet bluefin --ring canary --gpu nvidia`.
   `--fleet` adds the fleet's selector labels and `fleet=<name>`; a label
   that conflicts with the selector is refused. Deny with
   `bootyctl fleet enrollments deny <name>`.

### Agent on Bluefin / bootc hosts

The agent ships as the `flightctl-agent` RPM from
[rpm.flightctl.io](https://rpm.flightctl.io/), which publishes two repo
files: `flightctl-fedora.repo` (Fedora 41–44, `baseurl` uses
`$releasever`) and `flightctl-epel.repo` (EL9/EL10, CentOS Stream bootc).
Both are signed with the `@redhat-et/flightctl` COPR key; the COPR itself
(`dnf copr enable @redhat-et/flightctl`) carries the same builds, but the
upstream install guide documents the rpm.flightctl.io repo files.

**Bluefin and other bootc workstations: layer it into the image.** Bluefin
is image-based; the supported way to add a system package is a derived
image (Universal Blue's image template / your own Containerfile), not local
`rpm-ostree install` layering, which slows every update and is lost on a
rebase. Install the agent with its weak dependencies on image-mode hosts so
`flightctl-greenboot` comes along:

```Dockerfile
FROM ghcr.io/ublue-os/bluefin:stable
RUN curl -fsSLo /etc/yum.repos.d/flightctl.repo \
      https://rpm.flightctl.io/flightctl-fedora.repo && \
    dnf -y install flightctl-agent && \
    dnf clean all && \
    systemctl enable flightctl-agent.service
```

For a CentOS Stream / EL bootc base use `flightctl-epel.repo` instead. Do
not bake the enrollment config into a shared image (it is a per-host
enrollment credential); drop the bundle's `config.yaml`
into `/etc/flightctl/` at first boot (Ignition, the install command or by
hand, mode 0600) and restart `flightctl-agent`. Once the agent manages the
host, `spec.template.spec.os.image` on its fleet moves it to new image
builds (`bootc switch` on the device).

A one-off test machine can use `rpm-ostree install flightctl-agent` after
dropping the repo file into `/etc/yum.repos.d/` (reboot to apply); system
extensions (sysext) are not a supported packaging of the agent.

On package-mode Fedora/EL hosts add the repo file and run
`dnf install --setopt=install_weak_deps=False flightctl-agent` yourself;
Booty's install command only writes the config and enables the service.
Booty does not build images.

## API

| Method | Path | Role |
| --- | --- | --- |
| GET | `/api/fleet/enrollmentrequests?state=pending\|approved\|denied` | viewer |
| GET | `/api/fleet/enrollmentrequests/<name>` | viewer |
| POST | `/api/fleet/enrollmentrequests/<name>/approve` `{labels, fleet, replaceLabels}` | operator |
| POST | `/api/fleet/enrollmentrequests/<name>/deny` (sets the `Denied` condition; returns the request with `state`) | operator |
| POST | `/api/fleet/enrollment-bundles` `{ttl, labels}` | operator |
| GET | `/api/fleet/devices?labelSelector=&status=&updated=&fleet=` | viewer |
| GET | `/api/fleet/devices/<name>` | viewer |
| PUT | `/api/fleet/devices/<name>/labels` `{labels}` | operator |
| POST | `/api/fleet/devices/<name>/resume` (clear a conflict pause) | operator |
| POST | `/api/fleet/devices/<name>/decommission` `{target: Unenroll\|FactoryReset, confirm: <name>}` | operator |
| GET | `/api/fleet/devices/<name>/rendered` (rendered spec, drift from the fleet template) | viewer |
| GET | `/api/fleet/devices/<name>/console?reason=&tty=&cols=&rows=&term=` (WebSocket) | operator |
| GET | `/api/fleet/fleets` (adds `managedBy`, `osImage`) | viewer |
| POST | `/api/fleet/fleets` `{fleet}` | operator |
| GET | `/api/fleet/fleets/<name>` (`{fleet, managedBy, rollout}`) | viewer |
| PUT | `/api/fleet/fleets/<name>` `{fleet}` | operator |
| DELETE | `/api/fleet/fleets/<name>?confirm=<name>` | operator |
| GET | `/api/fleet/fleets/<name>/templateversions[/<version>]` | viewer |
| GET | `/api/fleet/fleets/<name>/rollout` | viewer |
| POST | `/api/fleet/fleets/<name>/resume` `{confirm, successThreshold}` | operator |
| POST | `/api/fleet/fleets/<name>/rollback` `{confirm, templateVersion}` | operator |
| POST | `/api/fleet/fleets/<name>/pause` (always 501, see below) | operator |
| GET | `/api/fleet/gitsources` (ResourceSyncs and Repositories) | viewer |
| GET | `/api/fleet/events?device=&fleet=&reason=&since=&limit=` | viewer |
| GET | `/api/fleet/stream` (SSE: enrollments, devices, error, ready; 5 s) | viewer |
| GET | `/fleet/bundle/<id>` (public, single use) | — |

Deciding a request that is no longer pending returns 409. Mutations are
written to the audit log with the logged-in user.

## Device actions

- **Resume** clears flightctl's conflict pause on one device.
- **Decommission** is irreversible: the body must repeat the device name in
  `confirm` (412 otherwise). `target` is `Unenroll` (default) or
  `FactoryReset`, flightctl's two decommission targets.
- **Rendered** compares the device's rendered spec with the template
  version it was rendered from (`base: templateVersion`), else the fleet's
  current template, else the device spec. `outdated` means the fleet has a
  newer template version; `parameterized` diff entries come from `{{ }}`
  placeholders and are expected.

CLI: `bootyctl fleet devices resume|rendered <name>`,
`bootyctl fleet devices decommission <name> --confirm <name> [--target FactoryReset]`.

### Remote console

`bootyctl fleet console <device> --reason "why"` (or the Console button on
the device) opens a shell through flightctl's console
(`v5.channel.k8s.io`). Booty relays it with its service identity, so users
never get flightctl credentials. Rules:

- operator role; the reason is mandatory (≤ 200 characters);
- the token travels in the `Authorization` header (CLI) or the session
  cookie plus a `booty.csrf.<token>` subprotocol (web UI), never in the URL;
  cross-origin upgrades are refused;
- closed after `--fleetConsoleIdleTimeout` (15m) without traffic (close code
  4000) or after `--fleetConsoleMaxDuration` (2h, code 4001);
- audited: `console.start` and `console.stop` entries with user, reason,
  session id, duration, stdin/stdout bytes and why it ended. Keystrokes and
  output are not recorded.

`~.` at the start of a line disconnects the CLI; the remote exit code is
bootyctl's exit code.

## Fleets and rollouts

A fleet selects devices by label and holds a device template (OS image,
config, applications). Every template change makes Flight Control freeze
a new **template version** (`v<generation>`) and roll it out.

```sh
bootyctl fleet fleets                      # list
bootyctl fleet fleets apply -f bluefin.yaml
bootyctl fleet fleets versions bluefin
bootyctl fleet fleets rollout bluefin      # per-batch progress
bootyctl fleet fleets rollback bluefin --to v3 --confirm bluefin
bootyctl fleet fleets resume bluefin --confirm bluefin [--success-threshold 50%]
```

The web UI has the same under **Fleet → Fleets & rollouts**, including a
batch-sequence editor.

### Batches

Without `spec.rolloutPolicy.deviceSelection` every device gets a new
version at once. With a `BatchSequence`, each batch (label selector,
optional `limit` count or percentage, optional `successThreshold`) updates
in order; remaining devices form a final implicit batch:

```yaml
spec:
  rolloutPolicy:
    successThreshold: 90%
    deviceSelection:
      strategy: BatchSequence
      sequence:
        - selector: {matchLabels: {ring: canary}}
          limit: 1
        - selector: {matchLabels: {ring: stable}}
          limit: 50%
```

The next batch starts automatically once a batch meets its threshold
(default 90%). Changing the batch sequence restarts an in-progress rollout.

### Pause, resume, rollback

Flight Control (v1.4) has no pause/resume/rollback calls, so Booty maps
them:

- **Pause** is not offered (`/pause` returns 501). Batch approval lives in
  controller-owned annotations the API ignores, and every policy edit that
  could hold a batch restarts the sequence.
- **Resume**: a batch that ends below its threshold suspends the rollout.
  Resume lowers the fleet-level `successThreshold` to at most the last
  batch's success (not part of the batch digest, so the rollout continues
  rather than restarting). It stays lowered until you edit it back. A
  batch with its own threshold can't be resumed this way.
- **Rollback** copies an earlier template version's spec into the fleet;
  that creates a new version that rolls out under the same policy.

All three require typing the fleet name.

### GitOps-managed fleets

A fleet created by a ResourceSync has `metadata.owner:
ResourceSync/<name>`, and Flight Control refuses API edits to it. For such
fleets Booty does not write: edits, resume, rollback and delete answer
`{"mode": "patch", "gitops": {...}}` with the repository, path, a YAML
merge patch and the full manifest to commit.

## Workstation telemetry

Enable with `bootyctl platform fleet --telemetry` (requires `monitoring: prometheus`).
Path: device otelcol → `telemetry.<fleet domain>:443` (TLS passthrough, device mTLS)
→ flightctl telemetry gateway → in-cluster OTel collector (`fleet-telemetry` ns)
→ Prometheus exporter scraped by a ServiceMonitor. Metrics only; journald logs
are not collected because no log store exists. Turning telemetry on or off
restarts the telemetry gateway, which reads its forward only at start.

Add the config provider to a fleet with `bootyctl fleet telemetry <fleet>`
(`--off` removes it) or the "Workstation telemetry" toggle in the fleet editor.
`bootyctl fleet telemetry` with no fleet prints the collector config
(`--domain` sets its fleet domain). The provider writes on each device:

- `/etc/otelcol/config.yaml`: the collector config.
- `/etc/otelcol/certs/ca.crt`: Flight Control's CA bundle, from its enrollment
  config. The collector verifies the telemetry gateway with it.
- `/etc/flightctl/certs.d/otel.yaml`: a certificate request. The flightctl
  agent stores the collector's client certificate (common name
  `otel-<device name>`) in `/etc/otelcol/certs/otel.crt` and `otel.key`.
- `/etc/flightctl/hooks.d/afterupdating/50-booty-otel.yaml`: a hook that
  reloads the agent when an update changes certs.d. Otherwise the agent reads
  the request only at start, on reload and hourly.

Temperature, battery and bootc status need a node_exporter in the OS image on
`127.0.0.1:9101` exposing `node_hwmon_temp_celsius`,
`node_power_supply_capacity` and `booty_bootc_staged_failed`.

Alerts: WorkstationStale (72h), DiskFull, MemoryPressure, Hot, BatteryLow,
BootcUpdateFailing. `bootyctl fleet health <device>` and the device panel show
the latest values.

## Image checks

`bootyctl platform fleet --image-checks [--image-severity CRITICAL]
[--image-public-key key.pub] [--image-keyless-identity RE --image-keyless-issuer URL]`
deploys a Trivy server; each scan runs a pod in the `trivy` namespace
(Trivy client + one Cosign container per signer). Configuring any signer makes
a valid signature mandatory. Results are cached for 6h.

When a fleet's `os.image` changes, the write is refused (409) while the check
runs or if it blocks/fails. To roll out anyway, type the image:
`bootyctl fleet fleets apply -f f.yaml --override-image-check <image>`; the
override is recorded as an `imagecheck.override` event. GitOps-managed fleets
are never blocked; the report is shown next to the patch.
`bootyctl fleet image-check <image> -w` runs a check by hand.
