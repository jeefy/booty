# Homelab lab

The homelab lab runs the [real-environment verification checklist](verification-checklist.md) on virtual machines. `hack/lab/lab` builds `booty`, `bootyctl` and the Booty image from the checked-out branch and starts a lab Booty on an isolated libvirt network. The lab Booty netboots two Bluefin Server nodes and installs them to disk. The suite in `e2e/lab` then works through the checklist as Go test items, phase 0 to phase 8. A separate shadow run compares the branch with the released v1.1.0 on a copy of the production data dir. The design is in the [lab spec](superpowers/specs/2026-12-21-homelab-lab-design.md).

CI never starts the lab. It vets, lints and unit-tests the harness, including the `lab` build tag.

## Running the lab

### Prerequisites

The host needs:

- KVM (`/dev/kvm`) and libvirt on `qemu:///system`, with `virsh`, `virt-install`, `qemu-img`, `swtpm` and `swtpm_setup`.
- OVMF from `edk2-ovmf`: `/usr/share/edk2/ovmf/OVMF_CODE.fd` and `OVMF_VARS.fd`, plus their `.secboot.fd` variants.
- `podman`, `nft`, `go` (1.27.5 or newer), `git`, `npm`, `ssh`, `scp`, `ssh-keygen`, `sudo` and `systemd-run`.
- At least 22 GiB `MemAvailable`, and at least 100 GiB free on the volume that holds the state dir (40 GiB for `run --from N`, which restores its checkpoint as reflink copies). A full `run --fresh` uses about 70 GiB. While the suite runs, `run` checks the free space every 30 s. Below 15 GiB it stops the suite and tears the lab down (`down`), keeping the checkpoints and the runs, and the report says FAIL.
- `10.77.0.0/24` must be free: not routed, and not used by another libvirt network.
- A cached sudo ticket. Run `sudo -v` in the same shell first. The lab runs its few root-only steps with `sudo -n` and never prompts. Each checkpoint runs `sudo -n` long after sudo's `timestamp_timeout` (5 minutes by default), so keep the ticket alive while `run` runs, as the session below does.

`hack/lab/lab preflight` checks all of this and prints `ok` or `FAIL` for each check. It refuses to go on when any check fails. `up`, `run` and `smoke` run it first.

The state dir is `$LAB_STATE`, or `/var/tmp/booty-lab` when that is unset. The Bluefin release cache is `~/.cache/booty-lab` (`$XDG_CACHE_HOME/booty-lab`).

### Commands

Run every command from the repository root through `hack/lab/lab`, which runs `go run ./e2e/lab/cmd/lab`.

| Command | What it does |
|---|---|
| `hack/lab/lab preflight` | Checks the host and fails closed. |
| `hack/lab/lab up` | Brings up the host side: network `booty-lab` on `virbr-blab`, the firewall, the lab CA, the registry, the docker.io cache, MinIO, the branch build, the pinned Bluefin release and the lab Booty. Then it builds the workstation images and defines node1, node2, ws1 and ws2 without starting them. It is idempotent. |
| `hack/lab/lab run --fresh` | Runs `down`, then `up`, then phases 0 to 8 from scratch. Only a fresh run counts for sign-off. |
| `hack/lab/lab run --from N` | Restores the checkpoint taken after phase N-1, then runs phases N to 8. N is 1 to 8, and `phaseN` works too. When #104's branch has moved since the checkpoint, it first moves the nodes onto the current build in place: new `booty` and `bootyctl`, and the in-cluster image re-synced. Otherwise the nodes keep the checkpoint's build, and when that differs from the current one (another lab commit, or a dirty tree) the report has a note naming both images. The report says `resumed`. Its preflight, which needs 40 GiB free instead of 100, runs before anything is restored, so when the previous run's VMs still run, run `down` first to free their memory. |
| `hack/lab/lab smoke` | Boots the throwaway VM `booty-lab-scratch` from the lab Booty, then removes it. `--install` installs to disk, `--ignition-file PATH` serves that Ignition, `--extensions A,B` registers the VM with those extensions instead of the nodes' own, `--keep` keeps the VM, and `--destroy` removes a kept one. With the lab down, `--destroy` removes the VM and leaves its registration for `down`. |
| `hack/lab/lab down` | Removes every `booty-lab-*` object: VMs, the network, the nft table, the firewalld runtime rules, the containers and the lab Booty unit. It fails if any object is left. It keeps the caches, the CA, the SSH key, the binaries, the checkpoints and the runs. |
| `hack/lab/lab prune --keep N` | Deletes all but the newest N checkpoints. N defaults to 3. |
| `hack/lab/lab shadow fetch --from-production` | **Contacts production** (the host in `LAB_PROD_HOST`), read-only. See [Shadow run](#shadow-run). |
| `hack/lab/lab shadow run` | Runs `TestShadow` on the fetched copy. See [Shadow run](#shadow-run). |

A typical session:

```bash
sudo -v
( while sleep 120; do sudo -n -v || exit; done ) & keep=$!
hack/lab/lab preflight
hack/lab/lab run --fresh
# after fixing the cause of a failure in phase 5. down stops the failed
# run's VMs, whose memory preflight needs, and keeps the checkpoints:
hack/lab/lab down
hack/lab/lab run --from 5
hack/lab/lab down
hack/lab/lab prune --keep 3
kill "$keep"
```

`run` starts the suite as `go test -tags=lab -count=1 -timeout=16h -v -run '^TestLab$' ./e2e/lab` with `LAB=1`. A fresh run takes hours. After the suite, `run` records the CI status of #104 as phase 9 (see [Reading the report](#reading-the-report)). On failure it prints `suite: ... (report: <path>)`.

### Phases and checkpoints

Phase N covers section N of the checklist:

| Phase | Name | Wave | Running VMs |
|---|---|---|---|
| 0 | topology | A | node1, node2 |
| 1 | bootstrap | A | node1, node2 |
| 2 | login | A | node1, node2 |
| 3 | zfs | A | node1, node2 |
| 4 | csi | A | node1, node2 |
| 5 | zfs-api | A | node1, node2 |
| 6 | fleet | B | node1, ws1, ws2 |
| 7 | telemetry | B | node1, ws1, ws2 |
| 8 | image-checks | B | node1, ws1, ws2 |

The first item of phase 6, `phase6/wave-b`, cordons, drains and shuts down node2, then starts ws1 and ws2, so the lab never runs all four VMs at once. Before it starts them it checks `MemAvailable` again and stops when it is below ws1's and ws2's 8.5 GiB. Phase 6 ends by decommissioning ws2 (while F16 is open the decommission gets 403 and ws2 stays enrolled); phases 7 and 8 use ws1.

After each passing phase the lab takes a checkpoint into `checkpoints/phase<N>`. It shuts the VMs down cleanly, freezes their disks, and copies their NVRAM and TPM state, the lab Booty data dir, the registry and MinIO. The run stops at the first failed phase, so the newest checkpoint is the place to resume from with `run --from`. A resumed run is useful while fixing things, but it does not count for sign-off.

After a checkpoint, and when `run --from` has restored one, the lab boots the VMs again and waits until they are ready:
- SSH as root on every running VM.
- Once node1 has k0s: the API server's `/readyz` and node1 Ready. Then, once each is deployed, Gitea's `/api/healthz`, Dex's discovery document and Flight Control's API through the gateway, each asked from node1 as Booty reaches it.
- Once node1 has `booty.service`: Booty's `/healthz`.

Nothing imports a ZFS pool when a node boots (Z15). So on each running node the lab then imports, over SSH, every pool the node's disks hold that is not imported (`zpool import -d /dev/disk/by-id/ <pool>`: node1's `tank`, node2's `backup`), and adds a note for each pool it imported.

ws1's and ws2's disks are overlays of `images/ws-v1.qcow2`, which a checkpoint does not copy, and `up` rebuilds that base when v1 changes. A checkpoint therefore records which v1 the base was built from, and `run --from` refuses a checkpoint holding ws disks on another base; run `run --fresh` instead.

### Shadow run

`hack/lab/lab shadow fetch --from-production` is the only lab command that contacts production. Ask the production owner before you run it. It learns where production is from two variables in your own environment, and refuses to run, before it prompts or contacts anything, when either is unset, empty or malformed:

- `LAB_PROD_HOST`: the production host's ssh alias, which is also the name of its kube context. It must be a plain name: letters, digits, `.`, `_` and `-`, starting with a letter or a digit.
- `LAB_PROD_DATA`: the absolute path of Booty's data dir on that host. It must be a clean path: no `.`, `..` or empty (`//`) parts, no trailing slash, and not `/` itself. Each name in it uses only letters, digits and `._+@%,-`.

```bash
LAB_PROD_HOST=<prod-host> LAB_PROD_DATA=<prod-data> hack/lab/lab shadow fetch --from-production
```

It prints the three read commands it is about to run, and runs none of them until you type the host name, `<prod-host>`:

- `ssh -o BatchMode=yes <prod-host> sudo -n du -sb <prod-data>`
- `rsync -aH --no-owner --no-group '--exclude=/config' -e 'ssh -o BatchMode=yes' '--rsync-path=sudo -n rsync' '<prod-host>:<prod-data>/' '<copy>.partial/'`
- `kubectl --context <prod-host> -n kube-system get configmap booty-config -o json`

`du` and `rsync` run under `sudo -n` on the production host and fail if sudo would prompt. The fetch runs with your own environment, because it needs your ssh alias, ssh agent and kube context. It writes nothing on production. The copy goes to `<state>/shadow/prod-data` with mode 0700, and `<state>/shadow/fetch.json` records what was copied. `LAB_PROD_HOST` and `LAB_PROD_DATA` never reach the lab's scrubbed environment. Only the fetch record carries their values on: `fetch.json` names the fetch source, `<prod-host>:<prod-data>`, and the shadow run copies the record into its report's Notes. Never commit the copy.

`hack/lab/lab shadow run` builds the branch, extracts the pinned release binaries from `hack/lab/versions.env` (`SHADOW_V110_*` and `SHADOW_V111_*`, both required), and runs `TestShadow` with `LAB_SHADOW=1`. Each Booty runs on its own clone of the copy, with no network, no swap and a 128 MiB memory limit. The report goes to `<state>/runs/shadow-<UTC timestamp>/`, mode 0700. Its run table says Mode `shadow`, and its PR SHA is the merge base with `feat/homelab-platform`, as in a lab run. Afterwards the copy and the clones are deleted, unless `KEEP_SHADOW=1` is set. The run dir can hold production render bodies under `artifacts/`, so share only its `report.md`. Even that report carries production MAC addresses, file names and the fetch source (`<prod-host>:<prod-data>`) in its items and Notes, so mask those before you share it.

## State dir and safety rails

### State dir

| Path | Contents | `down` |
|---|---|---|
| `ssh/` | The lab SSH key `id_ed25519` and the lab's own `known_hosts`. Mode 0700. | keeps |
| `ca/` | The lab CA and the registry certificate. Mode 0700. | keeps |
| `bin/`, `build.json` | `booty` and `bootyctl` built from the branch, and what was built: version, PR SHA and image. | keeps |
| `images/` | The workstation base image `ws-v1.qcow2`. | keeps |
| `booty-data/` | The lab Booty's `--dataDir`. | deletes |
| `vms/<name>/` | Each VM's disks, NVRAM and TPM state. | deletes |
| `services/`, `minio.json` | The registry and MinIO volumes, and the MinIO credentials. | deletes |
| `values.json` | Values that items hand to later items, such as logins and device names. Mode 0600. | deletes |
| `checkpoints/phase<N>/` | The checkpoint taken after phase N. | keeps |
| `runs/<UTC timestamp>/` | One lab run: report, artifacts and debug bundle. | keeps |
| `runs/shadow-<UTC timestamp>/` | One shadow run. Mode 0700. | keeps |
| `shadow/` | `prod-data/` (the production copy), `fetch.json` and `bin/` (the binaries the shadow run compares). Mode 0700. | keeps |

### Safety rails

- **Scrubbed environment.** Every command the lab runs inherits only `PATH`, `HOME`, `USER`, `LOGNAME`, `LANG`, `LC_ALL`, `TMPDIR` and `XDG_RUNTIME_DIR`, plus `KUBECONFIG=/dev/null`. `KUBECONFIG`, `BOOTY_*`, `KUBERNETES_*`, `SSH_AUTH_SOCK`, `GH_TOKEN` and `GITHUB_TOKEN` never reach it, and preflight refuses to run while a lab command could still reach a cluster or a Booty. Only two steps use your own environment, on purpose: `shadow fetch`, and the `gh` calls of phase 9.
- **bootyctl and kubectl run on node1 only.** The suite runs `bootyctl --server http://10.77.0.11:8080`, with the token cache `/root/.config/booty-lab/tokens.json`, and `k0s kubectl` as root on node1 over SSH. It uses the lab's own SSH key and `known_hosts`. Nothing on the host talks to a cluster.
- **Firewall.** The nft table `inet booty-lab` accepts traffic from `virbr-blab` only to the lab ports on 10.77.0.1:
  - ProxyDHCP: 67 and 4011
  - TFTP: 16969
  - lab Booty HTTP: 18080
  - registry: 5000
  - docker.io cache: 5001
  - MinIO: 19000
  - DNS: 53

  The table also drops:
  - the lab Booty's ports on every other interface
  - traffic from the lab to 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12 and 192.168.0.0/16 outside the lab subnet
  - IPv6 from the lab
  - new connections into the lab from outside

  firewalld gets runtime rich rules only, and its configuration is never edited. `down` removes both.
- **ProxyDHCP is bound to `virbr-blab`.** The lab Booty runs as the transient unit `booty-lab-booty.service` with `--proxyDHCP=true --proxyDHCPListen=virbr-blab --platform=off --auth=none`. PXE clients on your LAN never see it. It runs as your user, and its only capability is `CAP_NET_BIND_SERVICE`.
- **Names.** Every libvirt domain, container, nft table and systemd unit the lab creates is named `booty-lab-*`, and the network and the nft table are named `booty-lab`. `down` touches nothing else.
- **DNS.** Host DNS and `/etc/hosts` are never changed. The lab network's dnsmasq resolves `*.lab.booty.test` to the Envoy VIP 10.77.0.200.

## Reading the report

Each `run` writes `<state>/runs/<UTC timestamp>/`, for example `runs/20261221T093000Z/`:

- `report.md` and `report.json`, rewritten after every item.
- `artifacts/<report id>/`: the files an item saved, such as `up.log`. They are linked from the Artifacts column.
- `playwright/NNN-<spec>/`: each Playwright run's `report.json` and `podman.log`, plus traces and screenshots of failed tests.
- `ci-checks.json`: the raw phase 9 record.
- `debug-phase<N>/`: the debug bundle of a failed phase.

`report.md` starts with `**Result: PASS** (<n> items)` or `**Result: FAIL** (<f> of <n> items failed)`. Next comes the run table:
- Mode: `fresh` or `resumed` (`shadow` in a shadow report)
- From: the first phase
- PR SHA: the newest #104 commit in the tested tree, which is `git merge-base HEAD feat/homelab-platform`
- Lab SHA
- Started and Finished

Then come a Summary of item counts per status and one table per phase, with the columns Item, Status, Duration, Defect, Message and Artifacts. Notes, Versions (`hack/lab/versions.env`) and Images close the report.

| Status | Meaning | Fails the run |
|---|---|---|
| `pass` | The item passed. | no |
| `fail` | The item failed, and `xfail.yaml` does not list it. | yes |
| `xfail` | The item failed, and `xfail.yaml` lists it. The Defect column names the defect. | no |
| `unexpected-pass` | The item passed, but `xfail.yaml` lists it. Delete the entry. | yes |
| `skip` | The item did not run. The message says why. | no |

A skip is never a pass. `phase3/tpm2-tang` always skips (see the checklist table). Any other skip in a sign-off run means the run must be repeated:
- `upstream unavailable` in phase 8: ttl.sh, Rekor or the Sigstore TUF repository was down.
- `needs ...`: an earlier item did not pass.

The report can also hold ids that are not items:
- `phase<N>/phase`: the phase failed outside its items, or was skipped.
- `phase<N>/checkpoint`: the checkpoint after the phase failed.
- `suite/go-test`: `go test` failed and no failed item explains it. The suite did not start, timed out, was interrupted or crashed, or the disk guard stopped it. Read the `go test` output.

The run stops at the first failed phase, so later phases are missing from its report.

The Notes record:
- the wave B drain
- the checkpoint and upgrade of a resumed run
- each ZFS pool the lab imported after a checkpoint boot (Z15)
- the workarounds of phase 7: node2's Node deleted so Argo CD can finish the monitoring syncs, the collector's feature-gate opt-out (F18), the lab's telemetry provider on fleet `bluefin` (F19, F20), and the restarted telemetry gateway (F21)
- phase 8 putting fleet `bluefin` back on its image, when a probe left it on another
- where the debug bundle is
- why the disk guard stopped the run
- phase 9, in this order:
  - `phase9 CI: #104's head is <sha>, the PR SHA this run tested`, or a `STALE` note when #104's head is another commit, so its checks do not cover the tested code
  - `phase9 CI: #104 has <n> checks: ...`
  - a `checklist line 114 is not met` note when the `zfs-integration` check is missing or not `SUCCESS`
  - one line per check

`run` reads phase 9 with `gh pr view 104 --json headRefOid` and `gh pr checks 104 --json name,state,link`, and saves the raw checks as `ci-checks.json`. The phase 9 notes never change the run's result.

### Debug bundle

When a phase fails, the run stops and writes `<run>/debug-phase<N>/`:

| File | Contents |
|---|---|
| `lab-booty-journal.txt` | `journalctl -u booty-lab-booty.service` since the run started |
| `node1-journal.txt` | node1's `booty` and `k0scontroller` journals since the run started |
| `events.txt` | `kubectl get events -A`, oldest first |
| `argocd-applications.json` | every Argo CD Application |
| `platform-status.json` | `bootyctl platform status --json` |
| `virsh-<machine>.xml` | `virsh dumpxml` of node1, node2, ws1 and ws2 |
| `playwright-traces.txt` | the run-relative paths of the Playwright traces of failed tests |
| `errors.txt` | the parts that could not be collected; a note in the report points to it |

To triage a failure:
1. Read the failed item's Message and its artifacts.
2. Read the `go test` output that `run` printed.
3. Read the bundle.

A lab bug gets fixed in the harness. A #104 defect gets a defect ID and an `xfail.yaml` entry (see below).

## Expected failures (xfail)

`e2e/lab/xfail.yaml` lists the items that fail because of a known, open defect. Each entry has these keys:
- `id`: the report id.
- `defect`: the defect ID, from Appendix A of the [lab spec](superpowers/specs/2026-12-21-homelab-lab-design.md) or found by the lab since. [Defects](#defects) lists the ones the lab tracks.
- `reason`: why the item fails while the defect is open.
- `issue`: a link to the GitHub issue that tracks the defect. The loader treats it as optional, but sign-off needs it for every entry.

The rules:
- An entry is for a defect in #104, or in a release the shadow run compares against. It never hides a lab bug; a lab bug gets fixed.
- An item whose entry is listed but which passes reports `unexpected-pass` and fails the run. Delete the entry in the commit that fixes the defect.
- An environment limit the lab cannot remove is a `skip` with a reason, not an xfail.
- This table must match `xfail.yaml`: same ids, same defects. `go test ./e2e/lab/labtest/ -run TestLabDoc` checks that, and that every id names an item in `e2e/lab`.

The current entries:

| Report id | Defect | Reason |
|---|---|---|
| `phase1/velero-fsb` | B22 | Velero's file-system backup skips volumes on hostPath PVs, which local-path provisions, so a restored local-path claim comes back empty. |
| `phase2/oidc-ca-file` | B10 | Booty has no `--oidcCAFile` flag. |
| `phase2/up-preserves-booty-env` | B10 | `bootyctl up` rewrites `/etc/booty/booty.env` and drops the keys it does not render. |
| `phase2/watchdog-history-notify-token` | A1 | Under `--auth=oidc` the notify token is checked as an OIDC token and gets 401. |
| `phase2/roles-comma-separated` | A3 | `BOOTY_AUTHADMINS` is split on whitespace only. |
| `phase2/role-none-hides-actions` | A5 | The UI hides actions only from the viewer and operator roles. |
| `phase2/logout` | A2 | Log out sends GET `/auth/logout`, which answers 405. |
| `phase3/list-devices` | Z4 | The agent takes a disk's serial and WWN only from `smartctl` and never backfills them, and Bluefin Server has no `smartctl` (Z13), so every ZFSBlockDevice has an empty `spec.serial`. |
| `phase3/smart` | Z13 | With no `smartctl` the agent reads no SMART data, so every ZFSBlockDevice is `SMARTAvailable=False` with health `UNKNOWN`. |
| `phase3/pool-mirror-apply` | Z14 | The agent does not map the pool's `-part1` leaves back to their disks, so it finds both disks missing and plans a `zpool add`, which the DeviceInPool guard blocks. `tank` is ONLINE but stays `Blocked`, never InSync. |
| `phase3/datasets-mounted` | Z11 | The agent runs `zfs` without the host mount namespace, so `tank` and `tank/data` are not mounted on node1. The item mounts them from the host so phases 4 and 5 run. |
| `phase3/encryption-setup` | Z11 | `tank/secure` is not mounted on node1 after the agent creates it. The item mounts it from the host to write the marker. |
| `phase3/reboot-pool-imported` | Z15 | Nothing imports `tank` when node1 boots, and the agent tries `zpool create` again instead of importing it. The item imports `tank` from the host. |
| `phase3/encryption-unlock-job` | Z11 | The unlock job's `zfs mount tank/secure` fails with Invalid argument after `zfs load-key` succeeded, so the job ends Failed. The item mounts `tank/secure` from the host to read the marker. |
| `phase4/snapshot-restore` | Z16 | The snapshot-controller runs without `--enable-distributed-snapshotting`, so the node-deployed csi-snapshotter never sees the VolumeSnapshotContent and the zfs-dataset VolumeSnapshot never becomes ready. |
| `phase4/zvol-snapshot-restore` | Z16 | As in `phase4/snapshot-restore`, the zfs-zvol VolumeSnapshot never becomes ready. |
| `phase4/reclaim-delete` | Z16 | `phase4/snapshot-restore` never creates the claim `p4-restore`, which this item deletes. |
| `phase4/reclaim-retain` | Z16 | The item first deletes VolumeSnapshot `p4-snap`, and that delete never finishes, so the Retain check is not reached. |
| `phase4/cleanup` | Z16 | Namespace `lab-csi` stays Terminating, because its VolumeSnapshots keep their finalizers. |
| `phase5/snapshots-browse` | Z11 | The ZFS agent sees every dataset unmounted, so browse answers 409. |
| `phase5/snapshots-download` | Z11 | Download answers 409 `is not mounted`. |
| `phase5/snapshots-download-413` | Z11 | The 409 comes before the size check, so there is no 413. |
| `phase5/snapshots-diff` | Z11 | `zfs diff` refuses the datasets the agent sees unmounted (500). |
| `phase5/ui-snapshots-browse` | Z11 | The web UI gets the agent's 409 and 500. |
| `phase5/gitops-tracked` | Z8 | Booty looks for the label `argocd.argoproj.io/instance`, which Argo CD v3.6.7 does not write (it tracks by the annotation `argocd.argoproj.io/tracking-id`). |
| `phase5/gitops-apply-not-direct` | Z8 | Booty does not see the Argo CD owner, so `zfs apply` without `--gitops` applies the change itself. |
| `phase5/ui-pool-vdevs` | Z9 | The pool card prints `v.type`; the CRD field is `layout`. |
| `phase5/ui-job-progress` | Z10 | The jobs table reads `status.progress`; the agent writes `status.progressPct`. |
| `phase5/cli-job-progress` | Z10 | `bootyctl zfs list jobs` reads `status.progress`; the agent writes `status.progressPct`. |
| `phase6/fleet-enable` | F13 | Argo CD runs the flightctl chart's Helm hooks on the first sync too. The PreSync migration dry run waits for objects of the Sync phase it holds up, and Secret `flightctl-ca-bundle` comes only from a PostSync hook. The item records F13 and gets past it. |
| `phase6/deny-ws2` | F15 | `bootyctl fleet enrollments deny` sends an approval with `approved: false`, which Flight Control 1.4.1 ignores, so the request stays Pending while bootyctl prints `denied`. |
| `phase6/rendered-resume` | F16 | Booty's Flight Control service identity may not resume devices, so `devices resume` gets 403. The drift check runs before it. |
| `phase6/console` | F17 | With `--notty` Booty gives the console session no command, so the agent's `sudo` prints its usage and exits 1. |
| `phase6/decommission-ws2` | F16 | Booty's Flight Control service identity may not decommission devices, so `devices decommission` gets 403 and ws2 stays enrolled. |
| `phase7/enable-telemetry` | F18 | The collector image refuses Booty's telemetry values while a feature gate is on, so the collector crash-loops. The item records F18 and commits the gate's opt-out. |
| `phase7/fleet-telemetry` | F19 | Flight Control rejects the `{{.DEVICE_ID}}` of the certificate request Booty puts in the fleet template (400). The item also records F20 and applies the lab's own telemetry provider, which sends to port 443. |
| `phase7/otel-cert` | F19 | Booty's certificate request is not in the agent's certs.d schema either, and the agent reads certs.d only at start, on SIGHUP and hourly. The item reloads the agent. |
| `phase7/otlp-in-prometheus` | F21 | Nothing restarts the telemetry gateway when its ConfigMap gets the forward, so it drops what devices send. The item restarts it. |
| `phase8/rollback-override` | F8 | `bootyctl fleet fleets rollback` has no `--override-image-check`. |
| `phase8/resume-override` | F8 | `bootyctl fleet fleets resume` has no `--override-image-check`. |
| `phase8/apply-override-check-error` | F12 | A 409 `image check running` comes before the override is read. |
| `shadow/no-auth-platform-off` | S1 | #104 creates `auth/notify.token` also with `--platform=off`. |
| `shadow/rollback-v110-denies` | S3 | v1.1.0 serves `auth/` and `platform/` over `/data/` and TFTP. The released binary never changes, so this entry is permanent. v1.1.1 (M0b) backports the deny list and is pinned for the shadow run, so `shadow/rollback-v111` meets shadow check 5. |
| `shadow/no-notify-token-write` | S2 | #104 PATCHes `renovate/booty-notify-token` also with `--platform=off`. |

### Defects

The defects the lab tracks, and the items they fail:
- **Platform:**
  - B10: no `--oidcCAFile`, and `bootyctl up` rewrites `booty.env`. `phase2/oidc-ca-file`, `phase2/up-preserves-booty-env`.
  - B22: Velero's file-system backup skips volumes on hostPath PVs, which local-path provisions, so a backup keeps no local-path claim's data. `phase1/velero-fsb`.
- **ZFS:**
  - Z4: the agent takes a disk's serial and WWN only from SMART and never backfills them. `phase3/list-devices`.
  - Z8: the Argo CD owner is looked up by a label Argo CD v3.6.7 does not write. `phase5/gitops-tracked`, `phase5/gitops-apply-not-direct`.
  - Z9: the UI prints each vdev's `type`, not its `layout`. `phase5/ui-pool-vdevs`.
  - Z10: the UI and `zfs list jobs` read `status.progress`, but the agent writes `progressPct`. `phase5/ui-job-progress`, `phase5/cli-job-progress`.
  - Z11: the agent runs `zfs` without the host mount namespace. `phase3/datasets-mounted`, `phase3/encryption-setup`, `phase3/encryption-unlock-job` and five phase 5 items.
  - Z13: no `smartctl` on Bluefin Server. `phase3/smart`, and through Z4 `phase3/list-devices`.
  - Z14: the agent does not map a pool's `-part1` leaves back to their disks. `phase3/pool-mirror-apply`.
  - Z15: nothing imports a pool at boot. `phase3/reboot-pool-imported`, and a note after every checkpoint boot that imported one.
  - Z16: the snapshot-controller runs without `--enable-distributed-snapshotting`. Five phase 4 items.
  - Z17: the UI's replication table reads `phase` and `lastSuccessfulSync`, but the CRD's fields are `state` and `lastSyncTime`. No item.
- **Auth:**
  - A1: the deploy watchdog's notify token gets 401 under OIDC. `phase2/watchdog-history-notify-token`.
  - A2: Log out sends GET. `phase2/logout`.
  - A3: role env vars are split on whitespace only. `phase2/roles-comma-separated`.
  - A5: the UI hides actions only from the viewer and operator roles, so role `none` sees them. `phase2/role-none-hides-actions`.
  - A9: an operator can set the Dex identity fields through `POST /platform/config` and so log in as an admin. No item.
- **Fleet:**
  - F8: rollback and resume have no `--override-image-check`. `phase8/rollback-override`, `phase8/resume-override`.
  - F12: an override is ignored while the image check is running or has errored. `phase8/apply-override-check-error`.
  - F13: Argo CD runs the flightctl chart's Helm hooks on the first sync. `phase6/fleet-enable`.
  - F14: Booty leaves the chart's `db.builtin.fsGroup` empty, so PostgreSQL cannot create its data directory on a zfs-dataset volume. No item: phase 6 puts the Flight Control database on `local-path` (`--storage-class local-path`).
  - F15: Flight Control ignores the approval `enrollments deny` sends. `phase6/deny-ws2`.
  - F16: Booty's Flight Control service identity may not resume or decommission devices. `phase6/rendered-resume`, `phase6/decommission-ws2`.
  - F17: a `--notty` console session gets no command. `phase6/console`.
  - F18: the collector image refuses Booty's telemetry values while a feature gate is on, so the collector crash-loops. `phase7/enable-telemetry`, which commits the gate's opt-out.
  - F19: Flight Control rejects the collector certificate request Booty puts in the fleet template, and the request is not in the agent's certs.d schema either. `phase7/fleet-telemetry`, `phase7/otel-cert`.
  - F20: devices send telemetry to `telemetry.<fleet domain>:4317`, but the Gateway serves that host only on port 443. No entry of its own: `phase7/fleet-telemetry` records it, and the lab's provider sends to port 443.
  - F21: nothing restarts the telemetry gateway when its ConfigMap changes. `phase7/otlp-in-prometheus`.
  - F22: `bootyctl platform fleet --disable` leaves the flightctl Application stuck deleting. No item: no item disables fleet.
  - F23: a flightctl chart upgrade cannot change the chart's migration Job (unverified; a follow-up). No item.
- **Provisioning:**
  - P7: `BOOTY_SSHAUTHORIZEDKEYS` is split on whitespace, so one key becomes three entries. No item.
  - P8: a Bluefin `doInstall` host with no install disk is stamped as served, so a later netboot marks it installed and gets 404. No item.
- **Shadow:**
  - S1: `auth/notify.token` is created with `--platform=off`. `shadow/no-auth-platform-off`.
  - S2: the notify-token Secret loop runs with `--platform=off`. `shadow/no-notify-token-write`.
  - S3: v1.1.0 serves any data-dir file. Fixed on #104, and M0b backports the fix to v1.1.1, but the entry is permanent, because the released v1.1.0 never changes. `shadow/rollback-v110-denies`.
  - S8: an absolute `--hardwareMap` path escapes the deny list, so `/data/` and TFTP serve the hardware map. No item.
  - S9: the startup `*.tmp` sweep deletes `*.tmp` files inside local-path volumes. No item.

F14 and F20 are open but fail no item of their own, and Z17, A9, F22, F23, P7, P8, S8 and S9 fail no item at all. The Notes of the checklist table below name the defects the items are written around (B4, B7, Z1, F1).

## Checklist ↔ test-ID table

The table below maps every bullet of [verification-checklist.md](verification-checklist.md) to the report ids that cover it. Each row gives the bullet's line number and the text of its first line. `manual:` marks what VMs cannot show.

`go test ./e2e/lab/labtest/ -run TestLabDoc` fails in these cases:
- a bullet is missing from the table, or its text changed
- an id names no item in `e2e/lab`
- an item appears in neither this table nor the next one

Update the table in the same commit as the checklist. Docs-only commits skip CI, so run the test locally. In the item text, `\|` stands for `|`.

| Line | Checklist item | Report ids | Notes |
|---|---|---|---|
| 14 | **node1**: Bluefin/bootc server with the zfs sysext, ≥8 GiB RAM, 2+ spare | `phase0/boot-nodes`<br>`phase0/node1-netboot`<br>`phase0/node1-installed`<br>`phase0/node1-disk-boot`<br>`phase0/node1-provision`<br>`phase0/node1-hardware` | node1 is a VM with 8 vCPUs, 12 GiB and three blank 10 GiB SATA spares. It netboots from the lab Booty, installs Bluefin to disk, and gets the branch's `booty` and `bootyctl`. |
| 16 | **node2**: second Linux node with ZFS and one spare disk. Used for join and replication. | `phase0/node2-netboot`<br>`phase0/node2-installed`<br>`phase0/node2-disk-boot`<br>`phase0/node2-provision`<br>`phase0/node2-hardware` | node2 has one blank 10 GiB spare. |
| 17 | **ws1**: Bluefin workstation VM with swtpm (TPM2 emulation) and UEFI. Used for enrollment. | `phase6/wave-b`<br>`phase6/enroll-ws1-qr`<br>`phase6/approve-ws1` | ws1 boots with Secure Boot and swtpm from the workstation image `hack/lab/lab up` builds. It starts in wave B, when node2 shuts down. |
| 18 | LAN DNS or `nip.io` resolves `*.<domain>` to the gateway IP. MetalLB pool is free. | `phase0/dns-and-pool` | dnsmasq on the lab network resolves `*.lab.booty.test` to 10.77.0.200; the MetalLB pool is 10.77.0.200-220. node1 probes every pool address, and the lab host's 10.77.0.1 as the positive control: a probe that misses the host fails the item. |
| 19 | A scratch S3 bucket (MinIO is fine) for Velero, and a registry with one signed image and one unsigned image. | `phase0/services-healthy`<br>`phase1/velero`<br>`phase8/push-images`<br>`phase8/sign-images` | MinIO on 10.77.0.1:19000 is the Velero bucket. Phase 8 pushes and signs its images on ttl.sh. |
| 20 | `zfs version` reports ≥ 2.3 on node1/node2 (the agent uses `-j`). *Risk: older ZFS breaks every parser.* | `phase0/node1-provision`<br>`phase0/node2-provision` | Provisioning fails unless `zfs version -j` names ZFS 2.3 or newer. |
| 24 | `sudo bootyctl up --monitoring prometheus` on node1 (Gitea starts on sqlite). | `phase1/up`<br>`phase1/up-join-zfs-label` | Runs as root over SSH with `--monitoring prometheus --exposure custom --domain lab.booty.test`, and without `--zfs`: `up` finds node1's zfs module and labels node1 `booty.dev/zfs=true` (Z2). |
| 26 | `bootyctl platform status --watch` reaches done. Gitea is seeded and the Argo CD app-of-apps is Synced/Healthy. | `phase1/bootstrap`<br>`phase1/argo-apps-healthy`<br>`phase1/coredns-addon`<br>`phase1/envoy-vip`<br>`phase1/platform-ca` |  |
| 28 | **Gitea SQLite→Postgres** (unverified): create a test repo and user, then | `phase1/gitea-db-postgres-before-bootstrap`<br>`phase1/gitea-db-postgres-rejected` | B4: Booty has no SQLite-to-Postgres migration for Gitea, so it rejects `--gitea-db postgres` before and after bootstrap. The items check the rejection, and that the test repo and user survive it, not a migration. |
| 31 | **Argo CD adoption**: re-run `bootyctl platform bootstrap` against the running platform. | `phase1/argo-adoption` |  |
| 34 | **Alertmanager proxy**: `bootyctl alert ...` and the web Alerts view list active alerts and create and delete a silence through `alertmanager-operated:9093`. | `phase1/alertmanager-proxy`<br>`phase1/ui-alerts` | Only partly met: `bootyctl alert` has only `list`, `add` and `test`, so the CLI lists alerts but cannot create or delete a silence. `phase1/alertmanager-proxy` does that through Booty's API, and `phase1/ui-alerts` through the web Alerts view. |
| 36 | **AdGuard**: `bootyctl platform dns --adguard --adguard-replicas 2`. | `phase1/dns-config`<br>`phase1/adguard` | AdGuard is pinned to 10.77.0.201 and 10.77.0.202 before bootstrap. `phase1/dns-config` also checks that Booty refuses the ingress VIP, 10.77.0.200, as an AdGuard IP (B7), and `phase1/envoy-vip` that MetalLB reserves it for Envoy. |
| 39 | **Velero**: `BOOTY_BACKUP_SECRET_KEY=... bootyctl platform backups --enable --bucket <b> --endpoint <minio> --access-key <k>`. | `phase1/velero`<br>`phase1/velero-fsb` | B22: `phase1/velero-fsb` also backs up a local-path claim, and its data does not come back. |
| 41 | `bootyctl platform addons` shows each addon with the state you expect. | `phase1/addons`<br>`phase1/default-image-not-latest` | Z3: the lab always passes `--booty-image`, so `phase1/default-image-not-latest` runs a bootstrap without it in-process, with `BOOTY_IMAGE` set, and checks that `platform status` prints the image. B23: in solo mode the spegel row reads `on` and adds `(fleet only: deploys at fleet promote)`. |
| 42 | `bootyctl join <booty-url>` on node2. Expected: 2 Ready nodes, and node2 appears in hosts. | `phase1/fleet-promote`<br>`phase1/join-node2`<br>`phase1/spegel-healthy`<br>`phase1/zfs-label` | `bootyctl fleet promote` mints the join URL and token. `join` finds node2's zfs module and labels node2 `booty.dev/zfs=true` (Z2). B23: Booty deploys Spegel at `fleet promote`, and Spegel is Ready only once it has a peer on node2, so `phase1/spegel-healthy` runs after the join. |
| 46 | `bootyctl platform dex --enable --booty-url https://booty.<domain> ...`, then restart Booty with `--oidcIssuer` and `--authAdmins` ([auth.md](auth.md)). | `phase2/dex-enable`<br>`phase2/notify-token`<br>`phase2/oidc-drop-in`<br>`phase2/oidc-ca-file`<br>`phase2/roles-comma-separated`<br>`phase2/roles-restored`<br>`phase2/up-rerun`<br>`phase2/up-preserves-booty-env` | B10: there is no `--oidcCAFile`, and `bootyctl up` drops the OIDC keys from `/etc/booty/booty.env`, so the lab keeps them in a systemd drop-in. A3: `--authAdmins` is split on whitespace only. |
| 47 | Browser login redirects to Dex and back. The user menu shows the expected role. | `phase2/browser-login`<br>`phase2/logout` | Playwright. A2: Log out sends GET `/auth/logout`, which answers 405. |
| 48 | `bootyctl login` (device flow), `bootyctl whoami`, and the cache file is mode 0600. A refresh after expiry works. | `phase2/device-login`<br>`phase2/token-cache`<br>`phase2/token-refresh` |  |
| 49 | A viewer account gets 403 on a mutation, and the UI hides those actions. The audit log records the admin user on mutations. | `phase2/viewer`<br>`phase2/role-none-hides-actions`<br>`phase2/restore-admin` | A5: the UI does not hide actions from role none. |
| 50 | Machine endpoints still work without login: PXE boot of a host, and `bootyctl join` with a token. | `phase2/machine-endpoints`<br>`phase2/enroll-bad-token`<br>`phase2/enroll-minted-token` |  |
| 52 | `--auth=none` logs the startup warning. | `phase2/auth-none-warning` |  |
| 56 | Agent DaemonSet is Running on node1 and node2. `bootyctl zfs list pools` and `list disks` show the real disks with correct serials. | `phase3/agent-daemonset`<br>`phase3/list-devices` | Z4: the agent takes serials only from `smartctl`, which Bluefin Server lacks (Z13), so the disks have no serials. |
| 57 | **DESTRUCTIVE**: `bootyctl zfs preview -f pool.yaml` (mirror of the two spare disks), then `bootyctl zfs apply -f pool.yaml --confirm tank`. | `phase3/pool-preview`<br>`phase3/pool-mirror-apply` | The mirror uses node1's spares LABN1D1 and LABN1D2. Z14: `tank` is ONLINE but stays `Blocked`. |
| 59 | Create a dataset with `bootyctl zfs apply -f dataset.yaml --confirm tank/data`. `zfs get all tank/data` shows the requested properties. | `phase3/dataset-properties`<br>`phase3/datasets-mounted` | Z11: the agent does not enter the host mount namespace, so `tank` and `tank/data` stay unmounted. The item mounts them from the host. |
| 60 | `bootyctl zfs job create pool.scrub --target ZFSPool/tank --confirm tank`. Expected: progress in `bootyctl zfs get jobs ...`, Events, and `zpool status` shows the scrub. | `phase3/scrub-job`<br>`phase5/cli-job-progress` | Z10: the CLI reads `status.progress`, the agent writes `status.progressPct`. |
| 61 | Restart the agent pod mid-scrub. Expected: the job re-attaches and does not restart. *Risk: orphaned jobs.* | `phase3/scrub-reattach` |  |
| 62 | SMART: `smartctl` data is shown for real disks (fixtures only so far). | `phase3/smart` | Z13: Bluefin Server has no `smartctl`. |
| 63 | Metrics: `booty_zfs_*` appear in Prometheus. Pull a disk, or `zpool offline` one, and check that the DEGRADED alert fires. | `phase3/metrics`<br>`phase3/degraded-alert` |  |
| 64 | Snapshot policy: snapshots are created on schedule and pruned per retention. | `phase3/snapshot-policy` |  |
| 65 | Encryption: a dataset with a keyfile Secret in the agent namespace unlocks after a node reboot. | `phase3/encryption-setup`<br>`phase3/reboot-pool-imported`<br>`phase3/encryption-locked-after-reboot`<br>`phase3/encryption-unlock-job` | Z1: HEAD does not unlock at boot. The item expects the key unavailable after the reboot and loaded by the unlock job. Z11: `tank/secure` stays unmounted, and the unlock job's mount fails. Z15: nothing imports `tank` at boot, so the lab imports it from the host. |
| 66 | Replication to node2 (ssh Secret per zfs.md): the first full send and an incremental send succeed. A wrong `known_hosts` is refused. | `phase3/replication-full`<br>`phase3/replication-incremental`<br>`phase3/replication-known-hosts-refused`<br>`phase3/replication-cleanup` |  |
| 68 | TPM2/Tang key providers: test if the hardware exists, otherwise note them as untested. | `phase3/tpm2-tang`<br>manual: node1 has no TPM and the lab runs no Tang server, so the item always skips as untested; the tpm2 and tang-clevis providers need real hardware | Listed under manual-only in the sign-off. |
| 72 | `bootyctl platform storage --enable --parent-dataset tank/k8s --default-class dataset --snapshot-parent-dataset tank/k8s-snapshots`. | `phase4/storage-datasets`<br>`phase4/storage-enable` |  |
| 73 | A PVC binds, and `zfs list tank/k8s` shows the volume. The `ZFSDataset.status.csiVolumeRef` field is set. | `phase4/pvc-bind` |  |
| 74 | VolumeSnapshot create and restore works. Repeat with `--zvol`. | `phase4/snapshot-restore`<br>`phase4/zvol-enable`<br>`phase4/zvol-pvc-bind`<br>`phase4/zvol-snapshot-restore` | Z16: the VolumeSnapshots never become ready. |
| 75 | **DESTRUCTIVE (test PVC only)**: delete the PVC. With the Delete reclaim policy the dataset goes away, and with Retain it stays. | `phase4/reclaim-delete`<br>`phase4/reclaim-retain`<br>`phase4/cleanup` | Z16: with no ready snapshot there is no restored claim to delete, the snapshot delete never finishes, and the snapshots' finalizers keep the namespace Terminating. |
| 79 | `bootyctl zfs snapshots list\|browse\|download\|diff tank/data <snap>` returns correct data. A download above 64 MiB returns 413. | `phase5/setup`<br>`phase5/snapshots-list`<br>`phase5/snapshots-browse`<br>`phase5/snapshots-download`<br>`phase5/snapshots-download-413`<br>`phase5/snapshots-diff` | Z11: browse, download and diff fail while the agent sees every dataset unmounted. |
| 80 | `bootyctl zfs job create dataset.rollback ... --dry-run` changes nothing. A typed confirmation mismatch is rejected by both the server and the agent. | `phase5/rollback-dry-run`<br>`phase5/confirm-mismatch-server`<br>`phase5/confirm-mismatch-agent` |  |
| 81 | `bootyctl zfs apply ... --gitops` makes a commit in Gitea, and Argo applies it. | `phase5/gitops-commit`<br>`phase5/gitops-argo-applied`<br>`phase5/gitops-tracked`<br>`phase5/gitops-apply-not-direct` | Z8: Booty looks for the Argo CD label `argocd.argoproj.io/instance`, which Argo CD v3.6.7 does not write (it tracks by the annotation `argocd.argoproj.io/tracking-id`). |
| 82 | Web ZFS section: pools, disks, snapshots and job progress render, and destructive actions require the typed name. | `phase5/ui-pools`<br>`phase5/ui-pool-vdevs`<br>`phase5/ui-disks`<br>`phase5/ui-snapshots`<br>`phase5/ui-snapshots-browse`<br>`phase5/job-progress-pct`<br>`phase5/ui-job-progress`<br>`phase5/job-progress-done`<br>`phase5/ui-destructive-confirm` | Playwright. Z9: vdevs read `stripe`. Z10: the progress cell stays empty. Z11: browse fails. |
| 86 | `bootyctl platform fleet --enable --domain fleet.<domain>`. All flightctl pods are Ready. The home page shows Flight Control status. | `phase6/fleet-enable`<br>`phase6/fleet-home-status`<br>`phase6/fleet-status-oidc` | The lab adds `--storage-class local-path`, which puts the Flight Control database off zfs-dataset (F14). F13: the first sync never ends, and the item gets past it. |
| 88 | `bootyctl fleet bundle --ttl 7d -l site=home --format qr` (also try `ignition`). On ws1, use an image with `flightctl-agent` layered in (fleet.md). | `phase6/bundle-ignition`<br>`phase6/enroll-ws1-qr` | The workstation images layer in `flightctl-agent` (`hack/lab/ws`). |
| 89 | `bootyctl fleet enrollments` shows ws1. Run `approve <name> --fleet bluefin --ring canary`. | `phase6/approve-ws1`<br>`phase6/deny-ws2`<br>`phase6/reenroll-ws2` | ws2 is the second VM. It is denied, then enrolls again for the rollout. F15: the deny is ignored. |
| 91 | `bootyctl fleet fleets apply -f bluefin.yaml` with 2+ devices. `rollout bluefin` shows per-batch progress. | `phase6/fleet-apply-first`<br>`phase6/rollout-v2`<br>`phase6/v3-bad-suspends`<br>`phase6/resume` | F1: the fleet is applied before any device enrolls. The bad image is v3. |
| 93 | `bootyctl fleet fleets rollback bluefin --to <v> --confirm bluefin`. Expected: devices return to the old image. *Risk: a bricked fleet.* | `phase6/rollback-v1` |  |
| 94 | `bootyctl fleet devices rendered <name>` shows drift after a local edit on ws1. `devices resume <name>` works. | `phase6/rendered-resume` | F16: `devices resume` gets 403. |
| 95 | `bootyctl fleet console <device> --reason test`. Expected: an interactive shell, an audit entry with user and reason, and a cross-Origin WebSocket is rejected. | `phase6/console`<br>`phase6/console-cross-origin` | F17: a `--notty` console gets no shell. |
| 96 | **DESTRUCTIVE (ws1 only)**: `bootyctl fleet devices decommission <name> --confirm <name>`. | `phase6/decommission-ws2` | The lab decommissions ws2, not ws1: phases 7 and 8 need ws1. F16: the decommission gets 403. |
| 100 | `bootyctl platform fleet --telemetry`, then `bootyctl fleet telemetry bluefin`. | `phase7/ws1-node-exporter`<br>`phase7/enable-telemetry`<br>`phase7/fleet-telemetry`<br>`phase7/otel-cert`<br>`phase7/otlp-in-prometheus`<br>`phase7/node-exporter-series` | The lab works around F18, F19, F20 and F21 and notes each (see [Defects](#defects)). |
| 102 | `bootyctl fleet health <device>` and the web device panel show live data. | `phase7/fleet-health`<br>`phase7/web-device-panel` | Playwright. |
| 103 | Stop ws1 or break an update. Expected: the workstation alerts (e.g. BootcUpdateFailing) fire and resolve. | `phase7/hot-textfile`<br>`phase7/hot-alert-fires`<br>`phase7/hot-alert-resolves`<br>`phase7/promtool-rules` | WorkstationHot fires and resolves live from a node_exporter textfile on ws1. promtool unit tests cover the rules whose `for` is too long to wait for, BootcUpdateFailing among them. |
| 107 | `bootyctl platform fleet --image-checks --image-severity CRITICAL`. The Trivy server pod is Ready and its DB downloads. | `phase8/cosign-key`<br>`phase8/enable-image-checks` |  |
| 108 | `bootyctl fleet image-check <signed-image> -w` passes. The unsigned or vulnerable image fails. | `phase8/push-images`<br>`phase8/sign-images`<br>`phase8/signed-image-passes`<br>`phase8/unsigned-image-fails`<br>`phase8/vuln-image-fails` | When ttl.sh, Rekor or the Sigstore TUF repository is down these items skip with `upstream unavailable`. A skip is not a pass. |
| 109 | Applying a fleet with the failing image is blocked. `--override-image-check <image>` goes through, and the override is audited. | `phase8/apply-blocked`<br>`phase8/apply-override`<br>`phase8/override-audited`<br>`phase8/apply-override-check-error`<br>`phase8/rollback-override`<br>`phase8/resume-override` | F8: rollback and resume have no `--override-image-check`. F12: an override is ignored while a check is running. |
| 114 | The `zfs-integration` job in `.github/workflows` is green on the branch PR (builds OpenZFS 2.4.4 with a cache hit on the rerun). | manual: phase 9 is not a lab item; lab run records the CI checks of #104 in the report notes and ci-checks.json, and the ZFS integration test runs outside the lab | `hack/lab/lab run` notes whether the checks ran on the tested PR SHA and whether `zfs-integration` is `SUCCESS`. The cache hit is checked by hand: in the rerun, the job's `Build OpenZFS` step is `skipped`. Locally: `sudo make test-zfs-integration`. |

## Items beyond the checklist

| Report id | Why it is not on the checklist |
|---|---|
| `phase1/dockerio-cache` | B24: in solo, before any Spegel, a docker.io pull on node1 must appear in the lab cache's access log. Phase 0 points docker.io at the cache in `/etc/containerd/certs.d`, which k0s's containerd reads only through Booty's drop-in, `/etc/k0s/containerd.d/booty-registry.toml`. `phase1/up` and `phase1/join-node2` check the drop-in's contents. |
| `phase1/k0s-var-lib` | Install-layout acceptance (B12, [install-layout spec](superpowers/specs/2026-12-22-bootyctl-install-layout-design.md) §5): `bootyctl up` runs k0s from `/var/lib/booty/bin/k0s` on Bluefin Server, with no `/usr/local` shim. |
| `phase1/data-bin-404` | Install-layout acceptance (§5): Booty's `/data/` route answers 404 for the k0s binary it keeps under its default data dir. |
| `phase1/spegel-solo-off` | B23: Spegel is Ready only with a peer on another node, so Booty renders it only in fleet mode. Before `fleet promote`, node1 has no spegel Application, no DaemonSet in namespace `spegel`, and no Spegel mirror in `/etc/containerd/certs.d/docker.io/hosts.toml`. |
| `phase1/descheduler-runs` | B20: one run of the descheduler CronJob succeeds and evicts no pod in namespace `velero`. Before the fix every run failed on a DefaultEvictor arg descheduler v0.37.0 does not know. The log is the item's `descheduler.log` artifact. |
| `phase1/control-plane-alerts` | B18: on k0s, `KubeSchedulerDown` and `KubeControllerManagerDown` stay out of Prometheus and `GET /alerts/active`, pending or firing, because Booty turns off the monitoring of the control-plane components that k0s runs inside its controller. |
| `phase1/no-kured-uncordon` | B17: Booty renders no kured-uncordon safety-net CronJob, so `kube-system` has none. kured uncordons the nodes it reboots itself. |
| `phase1/spegel-mirror` | B24: a pull on node1 must reach Spegel's registry through the mirror config Spegel writes to `/etc/containerd/certs.d`, which k0s's containerd reads through Booty's drop-in. Without it containerd 2.3 uses its default `config_path`, a two-directory list its image pulls never read (containerd#14747). Phase 1 still removes the drop-in older lab builds wrote, so the run tests Booty's alone. |
| `phase1/node-health-failed-units` | Install-layout acceptance (B13, §5): node2's health report, from the node-health script `bootyctl join` installs, lists a failed unit and is empty once the unit is reset. |
| `phase2/watchdog-history-admin` | The admin side of the A1 probe: an admin can read the deploy watchdog's history route under OIDC. |
| `phase2/watchdog-history-notify-token` | A1: the deploy watchdog calls the same route with the notify token, which must keep working under OIDC. |
| `phase8/baseline` | Setup: records the image of fleet `bluefin` from phase 6, so phase 8 can put it back. |
| `phase8/restore` | Teardown: deletes the probe fleet, turns image checks off, and puts fleet `bluefin` back on its image. |
| `shadow/clean-start` | Shadow check 1 (spec §6.3): `/healthz` is OK, the logs and the data-dir changes are on the allow-list. |
| `shadow/no-auth-platform-off` | Shadow check 1: no `auth/` secrets appear with `--platform=off` (S1). |
| `shadow/renders-identical` | Shadow check 2: every render for every production MAC matches v1.1.0, or `e2e/lab/shadow-allow.yaml` lists the difference. |
| `shadow/no-cluster-writes` | Shadow check 3: no mutating request reaches the recorder kube API. |
| `shadow/no-notify-token-write` | Shadow check 3: no notify-token Secret write with `--platform=off` (S2). |
| `shadow/memory` | Shadow check 4: peak RSS on the production data stays below 128 MiB. |
| `shadow/rollback-v110-starts` | Shadow check 5: v1.1.0 starts on a data dir #104 has used. |
| `shadow/rollback-v110-denies` | Shadow check 5: probes whether v1.1.0 serves the files and canaries under `auth/`, `platform/` and `cluster/`, and `hardware.json`. It does, and always will (S3), so the item is a permanent xfail. |
| `shadow/rollback-v111` | Shadow check 5: v1.1.1 starts on a data dir #104 has used and serves nothing under `auth/`, `platform/` or `cluster/`, and not `hardware.json`. Its pass is what meets check 5. |
