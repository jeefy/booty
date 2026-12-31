# Real-environment verification checklist

Covers branch `feat/homelab-platform`: the homelab platform work
([plan](plans/2026-11-30-homelab-platform.md)) and the ZFS and fleet work
([plan](plans/2026-12-01-zfs-and-fleet.md)). Unit tests, fixtures and
helm renders already pass; this list covers what only real machines can show.
Work through the sections in order. Write down each failure with its section and item.

**DESTRUCTIVE** marks steps that wipe data. Use only throwaway disks or
file-backed pools, and run `lsblk -o NAME,SERIAL,SIZE` before each one.

## 0. Test topology and prerequisites

- [ ] **node1**: Bluefin/bootc server with the zfs sysext, ≥8 GiB RAM, 2+ spare
      **blank** disks (or virtio disks). Runs `bootyctl up`.
- [ ] **node2**: second Linux node with ZFS and one spare disk. Used for join and replication.
- [ ] **ws1**: Bluefin workstation VM with UEFI, from an image with the [device prerequisites](fleet.md#device-prerequisites). Used for enrollment, telemetry and image checks.
- [ ] **ws2**: a second workstation VM like ws1. It is denied, enrolled again and decommissioned in section 6.
- [ ] LAN DNS resolves `*.<domain>` to the gateway IP; with simple exposure, `*.<first pool address>.nip.io` does. The first MetalLB pool address is reserved for ingress, and the pool is free.
- [ ] A scratch S3 bucket (MinIO is fine) for Velero, and a registry with one signed image and one unsigned image.
- [ ] `zfs version` reports ≥ 2.3 on node1/node2 (the agent uses `-j`). *Risk: older ZFS breaks every parser.*

## 1. Cluster and platform bootstrap

- [ ] `sudo bootyctl up --monitoring prometheus` on node1 (Gitea starts on sqlite).
      Expected: preflight passes, k0s and Cilium come up, `kubectl get nodes` shows Ready.
- [ ] `bootyctl platform bootstrap --watch` (the command `bootyctl up` prints) ends at `ready`: Gitea is seeded and the Argo CD root Application is applied.
      Then every Argo CD Application becomes Synced/Healthy (`kubectl -n argocd get applications`). Allow up to 20 minutes after `ready`.
      *Risk: the day-0 state machine stalls and the GitOps core is missing.*
- [ ] **Gitea stays on SQLite**: create a test repo, a user and an admin token, then run `bootyctl platform config --gitea-db postgres`.
      Expected: the command fails with an error that names the missing SQLite→Postgres migration, before bootstrap and after it. `bootyctl platform status` still shows Gitea DB sqlite, Gitea stays Healthy, and the repo, user and token still work.
      *Risk: Gitea data loss.*
- [ ] **Argo CD adoption**: re-run `bootyctl platform bootstrap` against the running platform.
      Expected: Argo adopts the existing objects with no deletes or recreates
      (`kubectl get events -A | grep -i delet` is empty). *Risk: an outage during re-bootstrap.*
- [ ] **Alertmanager proxy**: the web Alerts view and the API (`GET /alerts/active`, `GET|POST /alerts/silences`, `DELETE /alerts/silences/<id>`) list active alerts and create and delete a silence through `alertmanager-operated:9093`.
      `bootyctl alert` manages receivers only (`list`, `add`, `test`). *Risk: no alert UX in prometheus mode.*
- [ ] **AdGuard**: `bootyctl platform dns --adguard --adguard-replicas 2`.
      Expected: pods are Ready, the config loads with `schema_version: 28`
      (no migration error in logs), `dig @<adguard-ip> foo.<domain>` returns the rewrite, and adguardhome-sync runs.
- [ ] **Velero**: `BOOTY_BACKUP_SECRET_KEY=... bootyctl platform backups --enable --bucket <b> --endpoint <minio> --access-key <k>`.
      Expected: the BackupStorageLocation is Available. `velero backup create t1` completes, and restoring a deleted test namespace works.
- [ ] `bootyctl platform addons` shows each addon with the state you expect.
- [ ] `bootyctl join <booty-url>` on node2. Expected: 2 Ready nodes, and node2 appears in hosts.

## 2. Login / Dex

- [ ] `bootyctl platform dex --enable --booty-url http://<booty-host>:8080 ...`, then restart Booty with the settings in [auth.md](auth.md#bundled-dex).
      They are `--oidcIssuer`, `--oidcClientID`, `--oidcClientSecretFile`, `--oidcCLIClientID`, `--oidcCAFile` (the platform CA) and `--authAdmins`.
      `--booty-url` is the URL browsers use for Booty, so it must equal `--authPublicURL` if you set that.
- [ ] Browser login redirects to Dex and back. The user menu shows the expected role.
- [ ] `bootyctl login` (device flow), `bootyctl whoami`, and the cache file is mode 0600. A refresh after expiry works.
- [ ] A viewer account gets 403 on a mutation, and the UI hides those actions. The audit log records the admin user on mutations.
      It also records the viewer's refused mutation, with `result` `denied` (`GET /auth/audit`, [auth.md](auth.md#audit-log)).
- [ ] Machine endpoints still work without login: PXE boot of a host, and `bootyctl join` with a token.
      *Risk: auth breaks booting or joining.*
- [ ] `--auth=none` logs the startup warning.

## 3. ZFS agent, discovery, jobs and protection

- [ ] Agent DaemonSet is Running on node1 and node2. `bootyctl zfs list pools` and `list devices` show the real disks with correct serials.
- [ ] **DESTRUCTIVE**: `bootyctl zfs preview -f pool.yaml` (a ZFSPool named `tank`, a mirror of the two spare disks), then `bootyctl zfs apply -f pool.yaml --confirm tank`.
      Expected: the preview matches, then `zpool status tank` is ONLINE.
- [ ] Create a dataset with `bootyctl zfs apply -f dataset.yaml --confirm tank/data`. `zfs get all tank/data` shows the requested properties.
- [ ] `bootyctl zfs job create pool.scrub --target ZFSPool/tank --confirm tank`. Expected: progress in `bootyctl zfs get jobs ...`, Events, and `zpool status` shows the scrub.
- [ ] Restart the agent pod mid-scrub. Expected: the job re-attaches and does not restart. *Risk: orphaned jobs.*
- [ ] SMART: every disk shows SMART health from `smartctl` (`SMARTAvailable=True`). A disk that hides SMART reports `SMARTAvailable=False` with the reason.
- [ ] Metrics: `booty_zfs_*` appear in Prometheus. `zpool offline` one disk of `tank`, and check that `ZFSPoolDegraded` fires.
      Its `for` is 5m, so allow about 8 minutes ([alert table](zfs.md#alerts)).
- [ ] Snapshot policy: snapshots are created on schedule and pruned per retention.
- [ ] Encryption: after a node reboot `tank` is imported, and a dataset with a keyfile Secret in the agent namespace stays locked (`status.keyStatus: unavailable`).
      `bootyctl zfs job create dataset.unlock --target ZFSDataset/<object> --confirm <dataset path>` loads the key and mounts the dataset.
- [ ] Replication to node2 (ssh Secret per zfs.md): the first full send and an incremental send succeed. A wrong `known_hosts` is refused.
      *Risk: silent data loss or MITM.*
- [ ] TPM2/Tang key providers: test if the hardware exists, otherwise note them as untested.

## 4. democratic-csi

- [ ] `bootyctl platform storage --enable --parent-dataset tank/k8s --default-class dataset --snapshot-parent-dataset tank/k8s-snapshots`.
- [ ] A PVC binds, and `zfs list -r tank/k8s` shows the volume. The `ZFSDataset.status.csiVolumeRef` field is set.
- [ ] VolumeSnapshot create and restore works. Repeat with `--zvol`.
- [ ] **DESTRUCTIVE (test PVC only)**: delete the PVC. With the Delete reclaim policy the dataset goes away, and with Retain it stays.

## 5. ZFS API, UI and CLI

- [ ] `bootyctl zfs snapshots list|browse|download|diff tank/data <snap>` returns correct data. A download above 64 MiB returns 413.
- [ ] `bootyctl zfs job create dataset.rollback --target ZFSDataset/<object> --param snapshot=<snap> --confirm tank/data --dry-run` changes nothing.
      A wrong `--confirm` is refused by the server (422). A ZFSJob created with `kubectl` and a wrong `spec.confirm` is refused by the agent (`Failed`, `ConfirmationRequired`).
      Destructive dry runs need `--confirm` too ([zfs.md](zfs.md#jobs-and-guardrails)).
- [ ] `bootyctl zfs apply ... --gitops` makes a commit in Gitea, and Argo applies it.
- [ ] Web ZFS section: pools, disks, snapshots and job progress render, and destructive actions require the typed name.

## 6. Flight Control

- [ ] `bootyctl platform fleet --enable --domain fleet.<domain>`. All flightctl pods are Ready. The home page shows Flight Control status.
      `bootyctl fleet` status works with OIDC through Dex.
- [ ] `bootyctl fleet fleets apply -f bluefin.yaml` before any device enrolls. `rollout bluefin` shows the batch plan.
      The fleet has a `BatchSequence` whose first batch selects `ring: canary` with `limit: 1`, and a fleet-level `successThreshold` ([fleet.md](fleet.md#batches)).
- [ ] `bootyctl fleet bundle --ttl 7d -l site=home --format qr` (also try `ignition`). On ws1, use an image with the [device prerequisites](fleet.md#device-prerequisites).
      The QR code and the `install` form are single use, valid 15 minutes, and lost when Booty restarts.
- [ ] `bootyctl fleet enrollments` shows ws1. Run `approve <name> --fleet bluefin --ring canary`.
      Expected: the device is listed with its labels. Booty's bundle does not turn on TPM attestation, so `status.integrity` is not verified.
- [ ] Enroll ws2 with `--format shell`, then `bootyctl fleet enrollments deny <name>`. Expected: the request is `Denied`, and no device appears.
      To enroll ws2 again, stop `flightctl-agent` and delete its state under `/var/lib/flightctl` (a denied request is final for the agent's key).
      Then enroll it with a new bundle and run `approve <name> --fleet bluefin`.
- [ ] With ws1 and ws2 enrolled, change the image in `bluefin.yaml` and apply it. `rollout bluefin` shows the canary batch updated while the last batch waits.
      Then apply a bad image. Expected: the canary batch ends below its threshold and the rollout suspends (Flight Control has no pause).
      `resume bluefin --confirm bluefin` lowers the fleet-level `successThreshold`, and the rollout goes on.
- [ ] `bootyctl fleet fleets rollback bluefin --to <v> --confirm bluefin`. Expected: devices return to the old image. *Risk: a bricked fleet.*
- [ ] `bootyctl fleet devices rendered <name>` matches the fleet template. It compares specs on the server, so a local edit on ws1 does not show.
      Flight Control's empty `applications`, `config` and `consoles` show as `added`.
      `bootyctl fleet devices resume <name>` on a device that is not paused prints `<name>: resumed 0 device(s)`.
- [ ] `bootyctl fleet console <device> --reason test`. Expected: an interactive shell, an audit entry with user and reason, and a cross-Origin WebSocket is rejected.
      Without a terminal (`printf 'uptime\nexit\n' | bootyctl fleet console <device> --reason test`), the commands run in `/bin/sh -l`.
- [ ] **DESTRUCTIVE (ws2 only)**: `bootyctl fleet devices decommission <ws2> --confirm <ws2>`. Keep ws1 for sections 7 and 8.

## 7. Telemetry

- [ ] `bootyctl platform fleet --telemetry`, then `bootyctl fleet telemetry bluefin`.
      Expected: ws1 OTLP reaches the collector in `fleet-telemetry` through the flightctl gateway, and node_exporter metrics from ws1 show up in Prometheus.
- [ ] `bootyctl fleet health <device>` and the web device panel show live data.
- [ ] Stop ws1 or break an update. Expected: the workstation alerts (e.g. BootcUpdateFailing) fire and resolve.

## 8. Image checks

- [ ] `bootyctl platform fleet --image-checks --image-severity CRITICAL --image-public-key cosign.pub`. The Trivy server pod is Ready and its DB downloads.
      Each call with an image flag replaces the whole image policy, so pass every image flag you want to keep.
- [ ] `bootyctl fleet image-check <signed-image> -w` passes. The unsigned or vulnerable image fails.
- [ ] Applying a fleet with the failing image is blocked. `--override-image-check <image>` goes through, and the override is audited.
      `fleets rollback` takes the same flag. The override also goes through while a check runs and after a check failed.
      *Risk: the gate either blocks everything or lets everything through.*

## 9. CI

- [ ] The `zfs-integration` job in `.github/workflows` is green on the branch PR (builds OpenZFS 2.4.4 with a cache hit on the rerun).
      Locally: `sudo make test-zfs-integration`.
