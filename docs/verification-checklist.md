# Real-environment verification checklist

Covers branch `feat/homelab-platform`: the homelab platform work
([plan](plans/2026-11-30-homelab-platform.md)) and ZFS + fleet Z1–Z6, A1,
F1–F5 ([plan](plans/2026-12-01-zfs-and-fleet.md)). Unit tests, fixtures and
helm renders already pass; this list covers what only real machines can show.
Work through the phases in order. Write down failures with the item number.

**DESTRUCTIVE** marks steps that wipe data. Use only throwaway disks or
file-backed pools, and run `lsblk -o NAME,SERIAL,SIZE` before each one.

## 0. Test topology and prerequisites

- [ ] **node1**: Bluefin/bootc server with the zfs sysext, ≥8 GiB RAM, 2+ spare
      **blank** disks (or virtio disks). Runs `bootyctl up`.
- [ ] **node2**: second Linux node with ZFS and one spare disk. Used for join and replication.
- [ ] **ws1**: Bluefin workstation VM with swtpm (TPM2 emulation) and UEFI. Used for enrollment.
- [ ] LAN DNS or `nip.io` resolves `*.<domain>` to the gateway IP. MetalLB pool is free.
- [ ] A scratch S3 bucket (MinIO is fine) for Velero, and a registry with one signed image and one unsigned image.
- [ ] `zfs version` reports ≥ 2.3 on node1/node2 (the agent uses `-j`). *Risk: older ZFS breaks every parser.*

## 1. Cluster and platform bootstrap

- [ ] `sudo bootyctl up --monitoring prometheus` on node1 (Gitea starts on sqlite).
      Expected: preflight passes, k0s and Cilium come up, `kubectl get nodes` shows Ready.
- [ ] `bootyctl platform status --watch` reaches done. Gitea is seeded and the Argo CD app-of-apps is Synced/Healthy.
      *Risk: the day-0 state machine stalls and the GitOps core is missing.*
- [ ] **Gitea SQLite→Postgres** (unverified): create a test repo and user, then
      `bootyctl platform config --gitea-db postgres`. Expected: the CNPG cluster is ready, Gitea restarts, and repos and users are still there.
      *Risk: Gitea data loss.*
- [ ] **Argo CD adoption**: re-run `bootyctl platform bootstrap` against the running platform.
      Expected: Argo adopts the existing objects with no deletes or recreates
      (`kubectl get events -A | grep -i delet` is empty). *Risk: an outage during re-bootstrap.*
- [ ] **Alertmanager proxy**: `bootyctl alert ...` and the web Alerts view list active alerts and create and delete a silence through `alertmanager-operated:9093`.
      *Risk: no alert UX in prometheus mode.*
- [ ] **AdGuard**: `bootyctl platform dns --adguard --adguard-replicas 2`.
      Expected: pods are Ready, the config loads with `schema_version: 28`
      (no migration error in logs), `dig @<adguard-ip> foo.<domain>` returns the rewrite, and adguardhome-sync runs.
- [ ] **Velero**: `BOOTY_BACKUP_SECRET_KEY=... bootyctl platform backups --enable --bucket <b> --endpoint <minio> --access-key <k>`.
      Expected: the BackupStorageLocation is Available. `velero backup create t1` completes, and restoring a deleted test namespace works.
- [ ] `bootyctl platform addons` shows each addon with the state you expect.
- [ ] `bootyctl join <booty-url>` on node2. Expected: 2 Ready nodes, and node2 appears in hosts.

## 2. Login / Dex (A1)

- [ ] `bootyctl platform dex --enable --booty-url https://booty.<domain> ...`, then restart Booty with `--oidcIssuer` and `--authAdmins` ([auth.md](auth.md)).
- [ ] Browser login redirects to Dex and back. The user menu shows the expected role.
- [ ] `bootyctl login` (device flow), `bootyctl whoami`, and the cache file is mode 0600. A refresh after expiry works.
- [ ] A viewer account gets 403 on a mutation, and the UI hides those actions. The audit log records the admin user on mutations.
- [ ] Machine endpoints still work without login: PXE boot of a host, and `bootyctl join` with a token.
      *Risk: auth breaks booting or joining.*
- [ ] `--auth=none` logs the startup warning.

## 3. ZFS Z1–Z4 (agent, discovery, jobs, protection)

- [ ] Agent DaemonSet is Running on node1 and node2. `bootyctl zfs list pools` and `list disks` show the real disks with correct serials.
- [ ] **DESTRUCTIVE**: `bootyctl zfs preview -f pool.yaml` (mirror of the two spare disks), then `bootyctl zfs apply -f pool.yaml --confirm tank`.
      Expected: the preview matches, then `zpool status tank` is ONLINE.
- [ ] Create a dataset with `bootyctl zfs apply -f dataset.yaml --confirm tank/data`. `zfs get all tank/data` shows the requested properties.
- [ ] `bootyctl zfs job create pool.scrub --target ZFSPool/tank --confirm tank`. Expected: progress in `bootyctl zfs get jobs ...`, Events, and `zpool status` shows the scrub.
- [ ] Restart the agent pod mid-scrub. Expected: the job re-attaches and does not restart. *Risk: orphaned jobs.*
- [ ] SMART: `smartctl` data is shown for real disks (fixtures only so far).
- [ ] Metrics: `booty_zfs_*` appear in Prometheus. Pull a disk, or `zpool offline` one, and check that the DEGRADED alert fires.
- [ ] Snapshot policy: snapshots are created on schedule and pruned per retention.
- [ ] Encryption: a dataset with a keyfile Secret in the agent namespace unlocks after a node reboot.
- [ ] Replication to node2 (ssh Secret per zfs.md): the first full send and an incremental send succeed. A wrong `known_hosts` is refused.
      *Risk: silent data loss or MITM.*
- [ ] TPM2/Tang key providers: test if the hardware exists, otherwise note them as untested.

## 4. democratic-csi (Z5)

- [ ] `bootyctl platform storage --enable --parent-dataset tank/k8s --default-class dataset --snapshot-parent-dataset tank/k8s-snapshots`.
- [ ] A PVC binds, and `zfs list tank/k8s` shows the volume. The `ZFSDataset.status.csiVolumeRef` field is set.
- [ ] VolumeSnapshot create and restore works. Repeat with `--zvol`.
- [ ] **DESTRUCTIVE (test PVC only)**: delete the PVC. With the Delete reclaim policy the dataset goes away, and with Retain it stays.

## 5. ZFS Z6 (API, UI, CLI)

- [ ] `bootyctl zfs snapshots list|browse|download|diff tank/data <snap>` returns correct data. A download above 64 MiB returns 413.
- [ ] `bootyctl zfs job create dataset.rollback ... --dry-run` changes nothing. A typed confirmation mismatch is rejected by both the server and the agent.
- [ ] `bootyctl zfs apply ... --gitops` makes a commit in Gitea, and Argo applies it.
- [ ] Web ZFS section: pools, disks, snapshots and job progress render, and destructive actions require the typed name.

## 6. Flight Control (F1–F4)

- [ ] `bootyctl platform fleet --enable --domain fleet.<domain>`. All flightctl pods are Ready. The home page shows Flight Control status.
      `bootyctl fleet` status works with OIDC through Dex.
- [ ] `bootyctl fleet bundle --ttl 7d -l site=home --format qr` (also try `ignition`). On ws1, use an image with `flightctl-agent` layered in (fleet.md).
- [ ] `bootyctl fleet enrollments` shows ws1. Run `approve <name> --fleet bluefin --ring canary`.
      Expected: the device is listed with its labels and TPM attestation. A second VM gets `deny`.
- [ ] `bootyctl fleet fleets apply -f bluefin.yaml` with 2+ devices. `rollout bluefin` shows per-batch progress.
      Push a bad image and confirm the rollout pauses, then `resume bluefin --confirm bluefin`.
- [ ] `bootyctl fleet fleets rollback bluefin --to <v> --confirm bluefin`. Expected: devices return to the old image. *Risk: a bricked fleet.*
- [ ] `bootyctl fleet devices rendered <name>` shows drift after a local edit on ws1. `devices resume <name>` works.
- [ ] `bootyctl fleet console <device> --reason test`. Expected: an interactive shell, an audit entry with user and reason, and a cross-Origin WebSocket is rejected.
- [ ] **DESTRUCTIVE (ws1 only)**: `bootyctl fleet devices decommission <name> --confirm <name>`.

## 7. Telemetry (F5)

- [ ] `bootyctl platform fleet --telemetry`, then `bootyctl fleet telemetry bluefin`.
      Expected: ws1 OTLP reaches the collector in `fleet-telemetry` through the flightctl gateway, and node_exporter metrics from ws1 show up in Prometheus.
- [ ] `bootyctl fleet health <device>` and the web device panel show live data.
- [ ] Stop ws1 or break an update. Expected: the workstation alerts (e.g. BootcUpdateFailing) fire and resolve.

## 8. Image checks (F5)

- [ ] `bootyctl platform fleet --image-checks --image-severity CRITICAL`. The Trivy server pod is Ready and its DB downloads.
- [ ] `bootyctl fleet image-check <signed-image> -w` passes. The unsigned or vulnerable image fails.
- [ ] Applying a fleet with the failing image is blocked. `--override-image-check <image>` goes through, and the override is audited.
      *Risk: the gate either blocks everything or lets everything through.*

## 9. CI

- [ ] The `zfs-integration` job in `.github/workflows` is green on the branch PR (builds OpenZFS 2.4.4 with a cache hit on the rerun).
      Locally: `sudo make test-zfs-integration`.
