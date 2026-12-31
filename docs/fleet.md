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
- `flightctl/extra/ca-bundle-hook.yaml`, the Application's directory source
  `flightctl/extra`: an Argo CD Sync hook Job `booty-ca-bundle` that runs on
  every sync. It builds Flight Control's CA bundle, the Secret
  `flightctl-ca-bundle`, from the `flightctl-ca` and
  `flightctl-client-signer-ca` certificates that cert-manager issues. The
  chart makes that Secret only in a post-install hook, and Argo CD runs such
  a hook only once the sync is healthy. But the API, the console relay and
  the telemetry gateway mount the Secret and cannot start without it. The
  Job runs the chart's `clusterCli` image
  (`quay.io/openshift/origin-cli:4.20.0`) as the ServiceAccount
  `booty-ca-bundle`. Its Role may get the Secrets `flightctl-ca` and
  `flightctl-client-signer-ca`, get and patch `flightctl-ca-bundle`, and
  create Secrets in `flightctl` (Kubernetes cannot limit create to one
  name). `flightctl/values.yaml` also turns off two chart hooks under
  `upgradeHooks`: the database migration dry run and the scale-down.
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

flightctl uses OIDC. The group names `flightctl-org-admin`, `flightctl-admin`,
`flightctl-operator`, `flightctl-viewer` and `flightctl-installer` in the `groups`
claim become roles, and everything goes into the `default` organization.

- **Bundled Dex** (default when `addons.dex` is on). Booty adds a `flightctl` static
  client to Dex. The client has the `client_credentials` grant (Dex ≥ 2.46, chart 0.26.0),
  and its service tokens carry the groups `flightctl-org-admin`, `flightctl-operator`
  and `flightctl-installer`. Resuming and decommissioning a device and denying
  an enrollment request need `flightctl-org-admin`. The secret is generated,
  then stored as `flightctl/booty-fleet-client` and `dex/flightctl-oidc-client`. Booty records the local CA in
  `addons.fleet.issuerCA`, so flightctl can verify Dex.
- **External issuer**. Pass `--issuer https://idp... --client-id ...
  --client-secret ...`. The client must allow `client_credentials`, and its
  tokens must carry `flightctl-org-admin` (or `flightctl-admin`) in `groups`,
  or those three actions get 403.

An install made before Booty added `flightctl-org-admin` gets the group the
next time Booty writes `dex/values.yaml` to Gitea, on the next
`bootyctl platform` config change. If that file was edited in Git, the sync
leaves it alone: add `flightctl-org-admin` to the groups of the `flightctl`
client there by hand. Booty drops a cached Flight Control token that is
refused and retries the call with a new token, which carries the group.

## Status

`GET /api/fleet/status` (viewer) returns the endpoints, the server version and the
device count, as seen by Booty's service identity. The home page shows the result.

## Enrolling devices

Booty's flightctl identity is in the `flightctl-org-admin`, `flightctl-operator`
and `flightctl-installer` groups, so it can approve and deny enrollment requests
and sign enrollment certificates (CSR signer `flightctl.io/enrollment`).

1. Create a bundle: web **Fleet → Enroll a device**, or
   `bootyctl fleet bundle --ttl 7d -l site=home [--format config|ignition|shell|install|qr]`.
   The bundle is `/etc/flightctl/config.yaml` with an enrollment certificate
   valid for the TTL (default 7d, 1h–365d). The `install` form and the QR
   code are a single-use `curl -fsSL <booty>/fleet/bundle/<id> | sudo sh`
   valid 15 minutes (ids are in memory; a Booty restart drops them).
   The `ignition`, `shell` and `install` forms enable and start
   `flightctl-agent`. With the `config` form, install the file as
   `/etc/flightctl/config.yaml` (mode 0600) and run
   `systemctl enable --now flightctl-agent` yourself.
2. The agent starts, sends an enrollment request, and it appears in the
   queue (live over `/api/fleet/stream`).
3. Approve with labels and an optional fleet:
   `bootyctl fleet enrollments approve <name> --fleet bluefin --ring canary --gpu nvidia`.
   `--fleet` adds the fleet's selector labels and `fleet=<name>`; a label
   that conflicts with the selector is refused. Create the fleet first, so
   the device gets its template as soon as it is approved.
4. Or deny with `bootyctl fleet enrollments deny <name>`. Booty sets the
   request's `Denied` condition (reason `DeniedByBooty`), so it never
   becomes a device. A denied request is final for the agent's key. To
   enroll that machine again, stop `flightctl-agent`, delete its state under
   `/var/lib/flightctl` (the agent then makes a new key), and enroll it with
   a new bundle. Flight Control does not check the condition itself, so
   `flightctl approve` can still approve a denied request.

Booty's bundle does not turn on the agent's TPM attestation, so a device's
`status.integrity` is not verified. Attestation is not supported yet.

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
rebase. On image-mode hosts install the agent with `flightctl-selinux` and
`flightctl-greenboot`:

```Dockerfile
FROM ghcr.io/ublue-os/bluefin:stable
RUN curl -fsSLo /etc/yum.repos.d/flightctl.repo \
      https://rpm.flightctl.io/flightctl-fedora.repo && \
    dnf -y install flightctl-agent flightctl-selinux flightctl-greenboot && \
    dnf clean all
```

Leave `flightctl-agent.service` disabled in the image: the `ignition`,
`shell` and `install` bundles write the config and enable the agent. For a
CentOS Stream / EL bootc base use `flightctl-epel.repo` instead. Do
not bake the enrollment config into a shared image (it is a per-host
enrollment credential); apply the bundle at first boot (Ignition, the
`shell` or `install` command, or by hand as in step 1 above). Once the agent manages the
host, `spec.template.spec.os.image` on its fleet moves it to new image
builds (`bootc switch` on the device).

A one-off test machine can use `rpm-ostree install flightctl-agent` after
dropping the repo file into `/etc/yum.repos.d/` (reboot to apply); system
extensions (sysext) are not a supported packaging of the agent.

On package-mode Fedora/EL hosts add the repo file and run
`dnf install --setopt=install_weak_deps=False flightctl-agent` yourself;
Booty's install command only writes the config and enables the service.
Booty does not build images.

## Device prerequisites

A Flight Control device needs the agent: `flightctl-agent`,
`flightctl-selinux` and `flightctl-greenboot`, with the agent service left
disabled in the image until the bundle is applied
([above](#agent-on-bluefin--bootc-hosts)).

[Workstation telemetry](#workstation-telemetry) also needs, in the image:

- An OpenTelemetry Collector with the `hostmetrics` and `prometheus`
  receivers, the `resourcedetection` and `batch` processors and the `otlp`
  exporter. Fedora has no package for it; the static `otelcol-contrib`
  binary of the contrib distribution has all of them.
- An enabled systemd unit that runs it with
  `--config=/etc/otelcol/config.yaml`, with
  `ConditionPathExists=/etc/otelcol/config.yaml` (the fleet writes the config
  after enrollment). Give it `Restart=always` and `RestartSec=30`, and
  `StartLimitIntervalSec=0` in `[Unit]`, so systemd keeps retrying until the
  client certificate arrives after the config. With systemd's default restart
  delay and start limit the unit gives up within a second and stays failed.
- A Flight Control `afterupdating` hook that restarts that unit when the fleet
  changes `/etc/otelcol/`. Without it the collector never starts, because the
  unit's condition failed at boot. For a unit `otelcol.service`, put this in
  `/usr/lib/flightctl/hooks.d/afterupdating/50-otelcol.yaml`:

  ```yaml
  - if:
    - path: /etc/otelcol/
      op: [created, updated, removed]
    run: systemctl restart otelcol.service
  ```

- For temperature, battery and bootc status: a node_exporter on
  `127.0.0.1:9101` with the `hwmon`, `powersupplyclass` and `textfile`
  collectors (`node_hwmon_temp_celsius`, `node_power_supply_capacity`), and a
  timer that writes `booty_bootc_staged_failed` (1 when the booted deployment
  failed its greenboot health check, else 0) into the textfile directory.

The lab's workstation image (`hack/lab/ws`) is built this way. It is a test
fixture, not a supported image.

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
| POST | `/api/fleet/fleets` `{fleet, imageCheckOverride}` | operator |
| GET | `/api/fleet/fleets/<name>` (`{fleet, managedBy, rollout}`) | viewer |
| PUT | `/api/fleet/fleets/<name>` `{fleet, imageCheckOverride}` | operator |
| DELETE | `/api/fleet/fleets/<name>?confirm=<name>` | operator |
| GET | `/api/fleet/fleets/<name>/templateversions[/<version>]` | viewer |
| GET | `/api/fleet/fleets/<name>/rollout` | viewer |
| POST | `/api/fleet/fleets/<name>/resume` `{confirm, successThreshold, imageCheckOverride}` | operator |
| POST | `/api/fleet/fleets/<name>/rollback` `{confirm, templateVersion, imageCheckOverride}` | operator |
| POST | `/api/fleet/fleets/<name>/pause` (always 501, see below) | operator |
| GET | `/api/fleet/gitsources` (ResourceSyncs and Repositories) | viewer |
| GET | `/api/fleet/events?device=&fleet=&reason=&since=&limit=` | viewer |
| GET | `/api/fleet/stream` (SSE: enrollments, devices, error, ready; 5 s) | viewer |
| GET | `/fleet/bundle/<id>` (public, single use) | — |

Deciding a request that is no longer pending returns 409. Mutations are
written to the audit log with the logged-in user.

## Device actions

- **Resume** clears flightctl's conflict pause on one device. On a device
  that is not paused it does nothing and prints `<name>: resumed 0 device(s)`.
- **Decommission** is irreversible: the body must repeat the device name in
  `confirm` (412 otherwise). `target` is `Unenroll` (default) or
  `FactoryReset`, flightctl's two decommission targets.
- **Rendered** compares the device's rendered spec with the template
  version it was rendered from (`base: templateVersion`), else the fleet's
  current template, else the device spec. `outdated` means the fleet has a
  newer template version; `parameterized` diff entries come from `{{ }}`
  placeholders and are expected. Both specs are read from the server, so a
  local change on the device does not show. Flight Control fills in empty
  `applications`, `config` and `consoles` lists, which show as `added`.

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
- without a terminal (`--notty`, or when stdin is not a terminal) there is no
  remote pseudo-terminal: the session runs `/bin/sh -l` and reads commands
  from stdin, for example
  `printf 'uptime\nexit\n' | bootyctl fleet console ws1 --reason check`.
  The audit entry records `tty` and the command.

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
bootyctl fleet fleets rollback bluefin --to v3 --confirm bluefin [--override-image-check <image>]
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
Set the threshold at the fleet level (`spec.rolloutPolicy.successThreshold`),
as above: Booty's resume can only lower that one.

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
  batch with its own threshold can't be resumed this way. Resume never
  changes the OS image, so the image check does not gate it; `fleets resume`
  takes `--override-image-check` only to match apply and rollback.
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

The collector itself, and the node_exporter behind temperature, battery and
bootc status, must be in the OS image: see
[Device prerequisites](#device-prerequisites).

Alerts: WorkstationStale (72h), DiskFull, MemoryPressure, Hot, BatteryLow,
BootcUpdateFailing. `bootyctl fleet health <device>` and the device panel show
the latest values.

## Image checks

`bootyctl platform fleet --image-checks [--image-severity CRITICAL] [--image-ignore-unfixed]
[--image-public-key cosign.pub ...] [--image-keyless-identity RE --image-keyless-issuer URL]`
deploys a Trivy server; each scan runs a pod in the `trivy` namespace
(Trivy client + one Cosign container per signer). Every call that passes an
image flag replaces the whole policy: the flags you leave out go back to their
defaults, so repeat each one you want to keep. `--image-public-key` takes a
Cosign public key PEM file and can be repeated. Configuring any signer makes
a valid signature mandatory. Without one the signature is not checked, and
each report warns `no signer configured: the signature was not checked`.

A finished check is cached for 6h, a failed one for 5 minutes.
`bootyctl fleet image-check <image> -w` runs a check by hand and waits for it;
`--force` runs it again before the cache expires. The web UI has no forced
re-check.

When a fleet's `os.image` changes (apply or rollback), the write is refused
(409) while the check runs, if it blocks or fails, or if it passed without
resolving the image's digest. A check that passes pins the image to the
digest it scanned, so a tag that moves later does not reach the devices. To
roll out anyway, type the image:
`bootyctl fleet fleets apply -f f.yaml --override-image-check <image>`,
or `bootyctl fleet fleets rollback <fleet> --to <v> --confirm <fleet> --override-image-check <image>`.
The override goes through in every check state. Once the write succeeds,
Booty records an `imagecheck.override` audit event whose reason is the
check's state when the override was accepted, as the check said it:
`image check still running`, `image check failed: <error>`, the reasons
it blocked the image, `image check did not resolve a digest` or
`image check passed`. GitOps-managed fleets are never blocked; the report is
shown next to the patch.
