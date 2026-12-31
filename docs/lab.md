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
- Read access, without sudo, to the journal of `booty-lab-booty.service`, which the lab runs under your uid: `phase0/node*-installed` reads Booty's install log from it. With persistent journald storage you can read your own uid's logs; with volatile storage you must be in `wheel`, `adm` or `systemd-journal`. `preflight` does not check this.

`hack/lab/lab preflight` checks all of this except the journal access, and prints `ok` or `FAIL` for each check. It refuses to go on when any check fails. `up`, `run` and `smoke` run it first.

The state dir is `$LAB_STATE`, or `/var/tmp/booty-lab` when that is unset. The Bluefin release cache is `~/.cache/booty-lab` (`$XDG_CACHE_HOME/booty-lab`).

### Commands

Run every command from the repository root through `hack/lab/lab`, which runs `go run ./e2e/lab/cmd/lab`.

| Command | What it does |
|---|---|
| `hack/lab/lab preflight` | Checks the host and fails closed. |
| `hack/lab/lab up` | Brings up the host side: network `booty-lab` on `virbr-blab`, the firewall, the lab CA, the registry, the docker.io cache, MinIO, the branch build, the pinned Bluefin release and the lab Booty. Then it builds the workstation images and defines node1, node2, ws1 and ws2 without starting them. It is idempotent. |
| `hack/lab/lab run --fresh` | Runs `down`, then `up`, then phases 0 to 8 from scratch. Only a fresh run counts for sign-off. |
| `hack/lab/lab run --from N` | Restores the checkpoint taken after phase N-1, then runs phases N to 8. N is 1 to 8, and `phaseN` works too. When #104's branch has moved since the checkpoint, it first moves the nodes onto the current build in place: new `booty` and `bootyctl`, and the in-cluster image re-synced. It then waits, up to 15 minutes, until every in-cluster workload on the Booty repository runs the new image and has rolled out, and fails the resume if one does not. When #104's branch has not moved, the nodes keep the checkpoint's build, and when that differs from the current one (another lab commit, or a dirty tree) the report has a note naming both images. Such a resume that runs phase 3 fails `phase3/agent-daemonset` when the agent's image is not this run's Booty image: use `run --fresh`, or move #104's branch. The report says `resumed`. Its preflight, which needs 40 GiB free instead of 100, runs before anything is restored, so when the previous run's VMs still run, run `down` first to free their memory. |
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

The first item of phase 6, `phase6/wave-b`, cordons, drains and shuts down node2, then starts ws1 and ws2, so the lab never runs all four VMs at once. Before it starts them it checks `MemAvailable` again and stops when it is below ws1's and ws2's 8.5 GiB. Phase 6 ends by decommissioning ws2; phases 7 and 8 use ws1. Phase 8 ends by disabling Flight Control (`phase8/fleet-disable`), which is safe because no `run --from` restores the checkpoint after phase 8.

After each passing phase the lab takes a checkpoint into `checkpoints/phase<N>`. It shuts the VMs down cleanly, freezes their disks, and copies their NVRAM and TPM state, the lab Booty data dir, the registry and MinIO. The run stops at the first failed phase, so the newest checkpoint is the place to resume from with `run --from`. A resumed run is useful while fixing things, but it does not count for sign-off.

After a checkpoint, and when `run --from` has restored one, the lab boots the VMs again and waits until they are ready, in this order:
1. SSH as root on every running VM.
2. The ZFS pools: the lab imports any pool a node did not import at boot (see below).
3. Once node1 has k0s: the API server's `/readyz` and node1 Ready. Then, once each is deployed, Gitea's `/api/healthz`, Dex's discovery document and Flight Control's API through the gateway, each asked from node1 as Booty reaches it.
4. Once node1 has `booty.service`: Booty's `/healthz`.

A node imports its ZFS pools when it boots: Booty's Ignition config enables `zfs-import-cache.service` on nodes with the `zfs` extension (see [Pools at boot](zfs.md#pools-at-boot)). Once SSH answers, on each running node the lab waits, up to 10 minutes, for the boot to end (`systemctl is-system-running --wait`), so the boot's own import has run, and then imports, over SSH, every pool the node's disks hold that is still not imported (`zpool import -d /dev/disk/by-id/ <pool>`: node1's `tank`, node2's `backup`), and adds a note for each pool it imported. A run from a fresh install has no such note; a note means the node's boot import failed (Z15), or its disk was installed by a Booty without the fix. When a node's boot has not ended after the 10 minutes, the lab notes that and imports anyway; the nodes' waits count against the lab's 15 minutes for the VMs to come back. The lab does this before the cluster checks because a check can depend on a volume on a pool: Flight Control's database is on `zfs-dataset`, so its API cannot answer until `tank` is imported.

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
- **Core dumps.** Every lab VM caps systemd-coredump with `/etc/systemd/coredump.conf.d/50-lab-cap.conf`, which sets `ProcessSizeMax=2G` and `ExternalSizeMax=2G`: a crash processes and keeps at most 2 GiB of its core. Without the cap one crash of FRR's zebra in the MetalLB speaker wrote about 33 GiB to node1's disk. The nodes get the file from `phase0/node1-provision` and `phase0/node2-provision`, before `bootyctl up`, and ws1 and ws2 from their image. Nodes restored from a checkpoint taken before the cap have none until the next `run --fresh`. The cap is lab-only: Booty renders none for its own nodes (#208).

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
- each ZFS pool a node did not import at a checkpoint boot, which the lab then imported (Z15)
- each node whose checkpoint boot had not ended 10 minutes after SSH answered
- the workaround of phase 7: node2's Node deleted so Argo CD can finish the monitoring syncs
- phase 8 putting fleet `bluefin` back on its image, when a probe left it on another
- where the debug bundle is
- why the disk guard stopped the run
- phase 9, in this order:
  - `phase9 CI: #104's head is <sha>, the PR SHA this run tested`, or a `STALE` note when #104's head is another commit, so its checks do not cover the tested code
  - `phase9 CI: #104 has <n> checks: ...`
  - a `checklist section 9 (CI) is not met` note when the `zfs-integration` check is missing or not `SUCCESS`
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
| `shadow/rollback-v110-denies` | S3 | v1.1.0 serves `auth/` and `platform/` over `/data/` and TFTP. The released binary never changes, so this entry is permanent. v1.1.1 (M0b) backports the deny list and is pinned for the shadow run, so a passing `shadow/rollback-v111` meets shadow check 5. |

### Defects

The defects the lab tracks, and the items they fail:
- **Fleet:**
  - F23: a flightctl chart upgrade cannot change the chart's migration Job (unverified; a follow-up). No item.
- **Shadow:**
  - S3: v1.1.0 serves `auth/` and `platform/` over `/data/` and TFTP. Fixed on #104 and in v1.1.1, but the entry is permanent, because the released v1.1.0 never changes. `shadow/rollback-v110-denies`.

F23 fails no item at all. The Notes of the checklist table below name the defects the items are written around (for example B4, B7, Z1, F1 and P9).

## Checklist ↔ test-ID table

The table below maps every bullet of [verification-checklist.md](verification-checklist.md) to the report ids that cover it. Each row gives the bullet's line number and the text of its first line. `manual:` marks what VMs cannot show.

`go test ./e2e/lab/labtest/ -run TestLabDoc` fails in these cases:
- a bullet is missing from the table, or its text changed
- an id names no item in `e2e/lab`
- an item appears in neither this table nor the next one

Update the table in the same commit as the checklist. Docs-only commits skip CI, so run the test locally. In the item text, `\|` stands for `|`.

| Line | Checklist item | Report ids | Notes |
|---|---|---|---|
| 14 | **node1**: Bluefin/bootc server with the zfs sysext, ≥8 GiB RAM, 2+ spare | `phase0/boot-nodes`<br>`phase0/node1-netboot`<br>`phase0/node1-installed`<br>`phase0/node1-disk-boot`<br>`phase0/node1-provision`<br>`phase0/node1-hardware` | node1 is a VM with 8 vCPUs, 12 GiB and three blank 10 GiB SATA spares. It netboots from the lab Booty, installs Bluefin to disk, and gets the branch's `booty` and `bootyctl`. `phase0/node1-installed` also reads the lab Booty's journal: node1's `booty-install.service` success report, not the netboot timing, must have marked it installed (P9). |
| 16 | **node2**: second Linux node with ZFS and one spare disk. Used for join and replication. | `phase0/node2-netboot`<br>`phase0/node2-installed`<br>`phase0/node2-disk-boot`<br>`phase0/node2-provision`<br>`phase0/node2-hardware` | node2 has one blank 10 GiB spare. Like node1, `phase0/node2-installed` checks that node2's install report marked it installed (P9). |
| 17 | **ws1**: Bluefin workstation VM with UEFI, from an image with the [device prerequisites](fleet.md#device-prerequisites). Used for enrollment, telemetry and image checks. | `phase6/wave-b`<br>`phase6/enroll-ws1-qr`<br>`phase6/approve-ws1` | ws1 boots with Secure Boot and swtpm from the workstation image `hack/lab/lab up` builds (`hack/lab/ws`), which carries the device prerequisites. It starts in wave B, when node2 shuts down. |
| 18 | **ws2**: a second workstation VM like ws1. It is denied, enrolled again and decommissioned in section 6. | `phase6/wave-b`<br>`phase6/deny-ws2`<br>`phase6/reenroll-ws2`<br>`phase6/decommission-ws2` | ws2 runs the same image as ws1 and starts with it in wave B. |
| 19 | LAN DNS resolves `*.<domain>` to the gateway IP; with simple exposure, `*.<first pool address>.nip.io` does. The first MetalLB pool address is reserved for ingress, and the pool is free. | `phase0/dns-and-pool` | dnsmasq on the lab network resolves `*.lab.booty.test` to 10.77.0.200; the MetalLB pool is 10.77.0.200-220. node1 probes every pool address, and the lab host's 10.77.0.1 as the positive control: a probe that misses the host fails the item. |
| 20 | A scratch S3 bucket (MinIO is fine) for Velero, and a registry with one signed image and one unsigned image. | `phase0/services-healthy`<br>`phase1/velero`<br>`phase8/push-images`<br>`phase8/sign-images` | MinIO on 10.77.0.1:19000 is the Velero bucket. Phase 8 pushes and signs its images on ttl.sh. |
| 21 | `zfs version` reports ≥ 2.3 on node1/node2 (the agent uses `-j`). *Risk: older ZFS breaks every parser.* | `phase0/node1-provision`<br>`phase0/node2-provision` | Provisioning fails unless `zfs version -j` names ZFS 2.3 or newer. |
| 25 | `sudo bootyctl up --monitoring prometheus` on node1 (Gitea starts on sqlite). | `phase1/up`<br>`phase1/up-join-zfs-label` | Runs as root over SSH with `--monitoring prometheus --exposure custom --domain lab.booty.test`, and without `--zfs`: `up` finds node1's zfs module and labels node1 `booty.dev/zfs=true` (Z2). |
| 27 | `bootyctl platform bootstrap --watch` (the command `bootyctl up` prints) ends at `ready`: Gitea is seeded and the Argo CD root Application is applied. | `phase1/bootstrap`<br>`phase1/argo-apps-healthy`<br>`phase1/coredns-addon`<br>`phase1/envoy-vip`<br>`phase1/platform-ca` | The lab starts the bootstrap and polls `bootyctl platform status --json` instead of `--watch`. |
| 30 | **Gitea stays on SQLite**: create a test repo, a user and an admin token, then run `bootyctl platform config --gitea-db postgres`. | `phase1/gitea-db-postgres-before-bootstrap`<br>`phase1/gitea-db-postgres-rejected` | B4: Booty has no SQLite-to-Postgres migration for Gitea, so it rejects `--gitea-db postgres` before and after bootstrap. The items check the rejection, and that the test repo and user survive it, not a migration. |
| 33 | **Argo CD adoption**: re-run `bootyctl platform bootstrap` against the running platform. | `phase1/argo-adoption` |  |
| 36 | **Alertmanager proxy**: the web Alerts view and the API (`GET /alerts/active`, `GET\|POST /alerts/silences`, `DELETE /alerts/silences/<id>`) list active alerts and create and delete a silence through `alertmanager-operated:9093`. | `phase1/alertmanager-proxy`<br>`phase1/ui-alerts` | `phase1/alertmanager-proxy` creates and deletes a silence through Booty's API, and `phase1/ui-alerts` through the web Alerts view. |
| 38 | **AdGuard**: `bootyctl platform dns --adguard --adguard-replicas 2`. | `phase1/dns-config`<br>`phase1/adguard` | AdGuard is pinned to 10.77.0.201 and 10.77.0.202 before bootstrap. `phase1/dns-config` also checks that Booty refuses the ingress VIP, 10.77.0.200, as an AdGuard IP (B7), and `phase1/envoy-vip` that MetalLB reserves it for Envoy. |
| 41 | **Velero**: `BOOTY_BACKUP_SECRET_KEY=... bootyctl platform backups --enable --bucket <b> --endpoint <minio> --access-key <k>`. | `phase1/velero`<br>`phase1/velero-fsb`<br>`phase1/velero-maint-excluded` | `phase1/velero-fsb` also backs up a local-path claim, and its data comes back. B25: `phase1/velero-maint-excluded` starts a repository-maintenance Job and checks that its pod carries `velero.io/exclude-from-backup=true`, that a Backup of namespace `velero` lists no maintenance pod, that `velero backup delete` removes that Backup for good, and that the `velero` Application stays Synced and Healthy. |
| 43 | `bootyctl platform addons` shows each addon with the state you expect. | `phase1/addons`<br>`phase1/default-image-not-latest` | Z3: the lab always passes `--booty-image`, so `phase1/default-image-not-latest` runs a bootstrap without it in-process, with `BOOTY_IMAGE` set, and checks that `platform status` prints the image. B23: in solo mode the spegel row reads `on` and adds `(fleet only: deploys at fleet promote)`. |
| 44 | `bootyctl join <booty-url>` on node2. Expected: 2 Ready nodes, and node2 appears in hosts. | `phase1/fleet-promote`<br>`phase1/join-node2`<br>`phase1/spegel-healthy`<br>`phase1/zfs-label` | `bootyctl fleet promote` mints the join URL and token. `join` finds node2's zfs module and labels node2 `booty.dev/zfs=true` (Z2). B23: Booty deploys Spegel at `fleet promote`, and Spegel is Ready only once it has a peer on node2, so `phase1/spegel-healthy` runs after the join. |
| 48 | `bootyctl platform dex --enable --booty-url http://<booty-host>:8080 ...`, then restart Booty with the settings in [auth.md](auth.md#bundled-dex). | `phase2/dex-enable`<br>`phase2/notify-token`<br>`phase2/oidc-drop-in`<br>`phase2/oidc-ca-file`<br>`phase2/roles-comma-separated`<br>`phase2/roles-restored`<br>`phase2/up-rerun`<br>`phase2/up-preserves-booty-env` | The Booty URL is node1's `http://10.77.0.11:8080`. `phase2/up-rerun` and `phase2/up-preserves-booty-env` check that a `bootyctl up` re-run keeps the settings. The lab keeps the OIDC keys in a systemd drop-in. The drop-in also hands Booty a trust bundle without the platform CA, so Booty trusts Dex only through `--oidcCAFile`. |
| 51 | Browser login redirects to Dex and back. The user menu shows the expected role. | `phase2/browser-login`<br>`phase2/logout` | Playwright. |
| 52 | `bootyctl login` (device flow), `bootyctl whoami`, and the cache file is mode 0600. A refresh after expiry works. | `phase2/device-login`<br>`phase2/token-cache`<br>`phase2/token-refresh` |  |
| 53 | A viewer account gets 403 on a mutation, and the UI hides those actions. The audit log records the admin user on mutations. | `phase2/viewer`<br>`phase2/role-none-hides-actions`<br>`phase2/restore-admin` | Playwright. `phase2/viewer` also checks the audit entries: the viewer's refused POST (`result` `denied`) and an admin change. |
| 55 | Machine endpoints still work without login: PXE boot of a host, and `bootyctl join` with a token. | `phase2/machine-endpoints`<br>`phase2/enroll-bad-token`<br>`phase2/enroll-minted-token` |  |
| 57 | `--auth=none` logs the startup warning. | `phase2/auth-none-warning` |  |
| 61 | Agent DaemonSet is Running on node1 and node2. `bootyctl zfs list pools` and `list devices` show the real disks with correct serials. | `phase3/agent-daemonset`<br>`phase3/list-devices` | The serials come from SMART, read by the agent image's `smartctl`, and from udev for a disk without SMART data. |
| 62 | **DESTRUCTIVE**: `bootyctl zfs preview -f pool.yaml` (a ZFSPool named `tank`, a mirror of the two spare disks), then `bootyctl zfs apply -f pool.yaml --confirm tank`. | `phase3/pool-preview`<br>`phase3/pool-mirror-apply` | The mirror uses node1's spares LABN1D1 and LABN1D2. |
| 64 | Create a dataset with `bootyctl zfs apply -f dataset.yaml --confirm tank/data`. `zfs get all tank/data` shows the requested properties. | `phase3/dataset-properties`<br>`phase3/datasets-mounted` | `phase3/datasets-mounted` checks from the host that `tank` and `tank/data` are mounted. |
| 65 | `bootyctl zfs job create pool.scrub --target ZFSPool/tank --confirm tank`. Expected: progress in `bootyctl zfs get jobs ...`, Events, and `zpool status` shows the scrub. | `phase3/scrub-job`<br>`phase5/cli-job-progress` |  |
| 66 | Restart the agent pod mid-scrub. Expected: the job re-attaches and does not restart. *Risk: orphaned jobs.* | `phase3/scrub-reattach` |  |
| 67 | SMART: every disk shows SMART health from `smartctl` (`SMARTAvailable=True`). A disk that hides SMART reports `SMARTAvailable=False` with the reason. | `phase3/smart` | Bluefin Server ships no `smartctl`, so the agent runs the one in its image (`<tag>-zfs-agent`) against the host's `/dev`. QEMU emulates the spares' SMART data. |
| 68 | Metrics: `booty_zfs_*` appear in Prometheus. `zpool offline` one disk of `tank`, and check that `ZFSPoolDegraded` fires. | `phase3/metrics`<br>`phase3/degraded-alert` | `phase3/degraded-alert` takes one disk of `tank` offline and expects `ZFSPoolDegraded` to fire within 8 minutes. |
| 70 | Snapshot policy: snapshots are created on schedule and pruned per retention. | `phase3/snapshot-policy` |  |
| 71 | Encryption: after a node reboot `tank` is imported, and a dataset with a keyfile Secret in the agent namespace stays locked (`status.keyStatus: unavailable`). | `phase3/encryption-setup`<br>`phase3/reboot-pool-imported`<br>`phase3/encryption-locked-after-reboot`<br>`phase3/encryption-unlock-job` | Z1: Booty does not unlock at boot. The items expect the key unavailable after the reboot and loaded by the unlock job. |
| 73 | Replication to node2 (ssh Secret per zfs.md): the first full send and an incremental send succeed. A wrong `known_hosts` is refused. | `phase3/replication-full`<br>`phase3/replication-incremental`<br>`phase3/replication-known-hosts-refused`<br>`phase3/replication-cleanup` |  |
| 75 | TPM2/Tang key providers: test if the hardware exists, otherwise note them as untested. | `phase3/tpm2-tang`<br>manual: node1 has no TPM and the lab runs no Tang server, so the item always skips as untested; the tpm2 and tang-clevis providers need real hardware | Listed under manual-only in the sign-off. |
| 79 | `bootyctl platform storage --enable --parent-dataset tank/k8s --default-class dataset --snapshot-parent-dataset tank/k8s-snapshots`. | `phase4/storage-datasets`<br>`phase4/storage-enable` |  |
| 80 | A PVC binds, and `zfs list -r tank/k8s` shows the volume. The `ZFSDataset.status.csiVolumeRef` field is set. | `phase4/pvc-bind` |  |
| 81 | VolumeSnapshot create and restore works. Repeat with `--zvol`. | `phase4/snapshot-restore`<br>`phase4/zvol-enable`<br>`phase4/zvol-pvc-bind`<br>`phase4/zvol-snapshot-restore` |  |
| 82 | **DESTRUCTIVE (test PVC only)**: delete the PVC. With the Delete reclaim policy the dataset goes away, and with Retain it stays. | `phase4/reclaim-delete`<br>`phase4/reclaim-retain`<br>`phase4/cleanup` | The cleanup deletes the adopted ZFSDatasets of the destroyed volumes, which stay `NotFound` ([zfs.md](zfs.md#democratic-csi-storage-addon)). |
| 86 | `bootyctl zfs snapshots list\|browse\|download\|diff tank/data <snap>` returns correct data. A download above 64 MiB returns 413. | `phase5/setup`<br>`phase5/snapshots-list`<br>`phase5/snapshots-browse`<br>`phase5/snapshots-download`<br>`phase5/snapshots-download-413`<br>`phase5/snapshots-diff` |  |
| 87 | `bootyctl zfs job create dataset.rollback --target ZFSDataset/<object> --param snapshot=<snap> --confirm tank/data --dry-run` changes nothing. | `phase5/rollback-dry-run`<br>`phase5/confirm-mismatch-server`<br>`phase5/confirm-mismatch-agent` | `phase5/confirm-mismatch-agent` creates a real rollback ZFSJob with `kubectl`, past the server. |
| 90 | `bootyctl zfs apply ... --gitops` makes a commit in Gitea, and Argo applies it. | `phase5/gitops-commit`<br>`phase5/gitops-argo-applied`<br>`phase5/gitops-tracked`<br>`phase5/gitops-apply-not-direct` |  |
| 91 | Web ZFS section: pools, disks, snapshots and job progress render, and destructive actions require the typed name. | `phase5/ui-pools`<br>`phase5/ui-pool-vdevs`<br>`phase5/ui-disks`<br>`phase5/ui-snapshots`<br>`phase5/ui-snapshots-browse`<br>`phase5/job-progress-pct`<br>`phase5/ui-job-progress`<br>`phase5/job-progress-done`<br>`phase5/ui-destructive-confirm` | Playwright. |
| 95 | `bootyctl platform fleet --enable --domain fleet.<domain>`. All flightctl pods are Ready. The home page shows Flight Control status. | `phase6/fleet-enable`<br>`phase6/fleet-home-status`<br>`phase6/fleet-status-oidc` | The lab passes `--db-size 2Gi`, because node1's `tank` is small. The database goes on zfs-dataset, phase 4's default class, which needs F14's `fsGroup`. |
| 97 | `bootyctl fleet fleets apply -f bluefin.yaml` before any device enrolls. `rollout bluefin` shows the batch plan. | `phase6/fleet-apply-first` | F1: the fleet is applied before any device enrolls. |
| 99 | `bootyctl fleet bundle --ttl 7d -l site=home --format qr` (also try `ignition`). On ws1, use an image with the [device prerequisites](fleet.md#device-prerequisites). | `phase6/bundle-ignition`<br>`phase6/enroll-ws1-qr` | The workstation images carry the device prerequisites (`hack/lab/ws`). |
| 101 | `bootyctl fleet enrollments` shows ws1. Run `approve <name> --fleet bluefin --ring canary`. | `phase6/approve-ws1` | `phase6/approve-ws1` records ws1's `status.integrity` as information only. |
| 103 | Enroll ws2 with `--format shell`, then `bootyctl fleet enrollments deny <name>`. Expected: the request is `Denied`, and no device appears. | `phase6/deny-ws2`<br>`phase6/reenroll-ws2` | The lab resets ws2's agent with `systemctl stop flightctl-agent && find /var/lib/flightctl -mindepth 1 ! -type d -delete`. |
| 106 | With ws1 and ws2 enrolled, change the image in `bluefin.yaml` and apply it. `rollout bluefin` shows the canary batch updated while the last batch waits. | `phase6/rollout-v2`<br>`phase6/v3-bad-suspends`<br>`phase6/resume` | The bad image is v3. ws2 is in the last batch, so the suspended rollout must not reach it. |
| 109 | `bootyctl fleet fleets rollback bluefin --to <v> --confirm bluefin`. Expected: devices return to the old image. *Risk: a bricked fleet.* | `phase6/rollback-v1` |  |
| 110 | `bootyctl fleet devices rendered <name>` matches the fleet template. It compares specs on the server, so a local edit on ws1 does not show. | `phase6/rendered-resume` |  |
| 113 | `bootyctl fleet console <device> --reason test`. Expected: an interactive shell, an audit entry with user and reason, and a cross-Origin WebSocket is rejected. | `phase6/console`<br>`phase6/console-cross-origin` | `phase6/console` runs a `--notty` session. |
| 115 | **DESTRUCTIVE (ws2 only)**: `bootyctl fleet devices decommission <ws2> --confirm <ws2>`. Keep ws1 for sections 7 and 8. | `phase6/decommission-ws2` |  |
| 119 | `bootyctl platform fleet --telemetry`, then `bootyctl fleet telemetry bluefin`. | `phase7/ws1-node-exporter`<br>`phase7/enable-telemetry`<br>`phase7/fleet-telemetry`<br>`phase7/otel-cert`<br>`phase7/otlp-in-prometheus`<br>`phase7/node-exporter-series` |  |
| 121 | `bootyctl fleet health <device>` and the web device panel show live data. | `phase7/fleet-health`<br>`phase7/web-device-panel` | Playwright. |
| 122 | Stop ws1 or break an update. Expected: the workstation alerts (e.g. BootcUpdateFailing) fire and resolve. | `phase7/hot-textfile`<br>`phase7/hot-alert-fires`<br>`phase7/hot-alert-resolves`<br>`phase7/promtool-rules` | WorkstationHot fires and resolves live from a node_exporter textfile on ws1. promtool unit tests cover the rules whose `for` is too long to wait for, BootcUpdateFailing among them. |
| 126 | `bootyctl platform fleet --image-checks --image-severity CRITICAL --image-public-key cosign.pub`. The Trivy server pod is Ready and its DB downloads. | `phase8/cosign-key`<br>`phase8/enable-image-checks` |  |
| 128 | `bootyctl fleet image-check <signed-image> -w` passes. The unsigned or vulnerable image fails. | `phase8/push-images`<br>`phase8/sign-images`<br>`phase8/signed-image-passes`<br>`phase8/unsigned-image-fails`<br>`phase8/vuln-image-fails` | When ttl.sh, Rekor or the Sigstore TUF repository is down these items skip with `upstream unavailable`. A skip is not a pass. |
| 129 | Applying a fleet with the failing image is blocked. `--override-image-check <image>` goes through, and the override is audited. | `phase8/apply-blocked`<br>`phase8/apply-override`<br>`phase8/override-audited`<br>`phase8/apply-override-check-error`<br>`phase8/rollback-override`<br>`phase8/resume-override` |  |
| 135 | The `zfs-integration` job in `.github/workflows` is green on the branch PR (builds OpenZFS 2.4.4 with a cache hit on the rerun). | manual: phase 9 is not a lab item; lab run records the CI checks of #104 in the report notes and ci-checks.json, and the ZFS integration test runs outside the lab | `hack/lab/lab run` notes whether the checks ran on the tested PR SHA and whether `zfs-integration` is `SUCCESS`. The cache hit is checked by hand: in the rerun, the job's `Build OpenZFS` step is `skipped`. Locally: `sudo make test-zfs-integration`. |

## Items beyond the checklist

| Report id | Why it is not on the checklist |
|---|---|
| `phase1/dockerio-cache` | B24: in solo, before any Spegel, a docker.io pull on node1 must appear in the lab cache's access log. Phase 0 points docker.io at the cache in `/etc/containerd/certs.d`, which k0s's containerd reads only through Booty's drop-in, `/etc/k0s/containerd.d/booty-registry.toml`. `phase1/up` and `phase1/join-node2` check the drop-in's contents. |
| `phase1/k0s-var-lib` | Install-layout acceptance (B12, [install-layout spec](superpowers/specs/2026-12-22-bootyctl-install-layout-design.md) §5): `bootyctl up` runs k0s from `/var/lib/booty/bin/k0s` on Bluefin Server, with no `/usr/local` shim. |
| `phase1/data-bin-404` | Install-layout acceptance (§5): Booty's `/data/` route answers 404 for the k0s binary it keeps under its default data dir. |
| `phase1/spegel-solo-off` | B23: Spegel is Ready only with a peer on another node, so Booty renders it only in fleet mode. Before `fleet promote`, node1 has no spegel Application, no DaemonSet in namespace `spegel`, and no Spegel mirror in `/etc/containerd/certs.d/docker.io/hosts.toml`. |
| `phase1/descheduler-runs` | B20: one run of the descheduler CronJob succeeds and evicts no pod in namespace `velero`. Before the fix every run failed on a DefaultEvictor arg descheduler v0.37.0 does not know. The log is the item's `descheduler.log` artifact. |
| `phase1/control-plane-alerts` | B18: on k0s, `KubeSchedulerDown` and `KubeControllerManagerDown` stay out of Prometheus and `GET /alerts/active`, pending or firing, because Booty turns off the monitoring of the control-plane components that k0s runs as host processes, not pods. |
| `phase1/no-kured-uncordon` | B17: Booty renders no kured-uncordon safety-net CronJob, so `kube-system` has none. kured uncordons the nodes it reboots itself. |
| `phase1/spegel-mirror` | B24: a pull on node1 must reach Spegel's registry through the mirror config Spegel writes to `/etc/containerd/certs.d`, which k0s's containerd reads through Booty's drop-in. Without it containerd 2.3 uses its default `config_path`, a two-directory list its image pulls never read (containerd#14747). Phase 1 still removes the drop-in older lab builds wrote, so the run tests Booty's alone. |
| `phase1/node-health-failed-units` | Install-layout acceptance (B13, §5): node2's health report, from the node-health script `bootyctl join` installs, lists a failed unit and is empty once the unit is reset. |
| `phase1/inotify-limits` | B26: once node2 has joined, node1 and node2 run with at least the inotify limits of Booty's sysctl drop-in, `fs.inotify.max_user_instances` 8192 and `fs.inotify.max_user_watches` 524288, and the `/etc/sysctl.d/60-booty-inotify.conf` that `bootyctl up` and `join` wrote has Booty's contents. Each node's `<node>-inotify.txt` also lists, without judging them, the sysctl.d lines that set the limits, the current boot's journal counts of the B26 errors and the open inotify instances per uid (approximate). |
| `phase2/register-anon-limits` | A10: under OIDC, `POST /register` without a login creates only workers. A `control-plane` host, whose node config would carry the cluster CA key, and an `ignitionFile` are refused with 403 naming the operator role and stay unregistered, so the MAC's `bluefin-node.ign` is 404 and names no controller file; the control-plane refusal is audited as denied. An explicit `role: worker` registers, and its node config names no controller file either. The admin removes all three probe hosts. |
| `phase2/watchdog-history-admin` | The admin side of the A1 probe: an admin can read the deploy watchdog's history route under OIDC. |
| `phase2/watchdog-history-notify-token` | A1: the deploy watchdog calls the same route with the notify token, which must keep working under OIDC. |
| `phase4/reclaim-class-change` | Z5: both democratic-csi Applications carry `compare-options: ServerSideDiff=false`. `platform storage --reclaim-policy Retain` and then `Delete` recreate both StorageClasses (each gets a new UID) with the new policy, `is-default-class` stays `"true"` on `zfs-dataset` and `"false"` on `zfs-zvol`, and both Applications return to Synced and Healthy. A sync that changes nothing and a refresh keep both classes. |
| `phase4/default-class-change` | Z5: `platform storage --default-class zvol` and then `dataset` move the default: the new default class has `is-default-class` `"true"`, the other `"false"`, each switch recreates both StorageClasses (each gets a new UID), and both Applications return to Synced and Healthy. It checks only the two zfs classes, because `local-path` may be a default class too. |
| `phase4/local-path-not-served` | S7: a `local-path` claim gets its volume below `/var/lib/booty-local-path`, outside Booty's data dir. A canary volume in `/var/lib/booty/local-path`, where hosts set up before the move keep theirs, gets 404 over `/data/`, the deny list's refusal over TFTP (probed from a host-network pod on node1, whose firewall keeps UDP 69 from the lab host) and 400 from the template editor. |
| `phase8/baseline` | Setup: records the image of fleet `bluefin` from phase 6, so phase 8 can put it back. |
| `phase8/restore` | Teardown: deletes the probe fleet, turns image checks off, and puts fleet `bluefin` back on its image. |
| `phase8/fleet-disable` | F22 acceptance, the run's last item: after `bootyctl platform fleet --disable` the flightctl Application is gone within 10 minutes with no `DeletionError`, the chart's `flightctl-cleanup` Job has completed, and Booty prunes `flightctl/` from Git only once the Application is gone. |
| `shadow/clean-start` | Shadow check 1 (spec §6.3): `/healthz` is OK, the logs and the data-dir changes are on the allow-list. |
| `shadow/no-auth-platform-off` | Shadow check 1: nothing appears under `auth/` with `--platform=off` but the audit log, `auth/audit.jsonl` and its `.1` rotation (S1). |
| `shadow/renders-identical` | Shadow check 2: every render for every production MAC matches v1.1.0, or `e2e/lab/shadow-allow.yaml` lists the difference. |
| `shadow/no-cluster-writes` | Shadow check 3: no mutating request reaches the recorder kube API. |
| `shadow/no-notify-token-write` | Shadow check 3: no notify-token Secret write with `--platform=off` (S2). |
| `shadow/memory` | Shadow check 4: peak RSS on the production data stays below 128 MiB. |
| `shadow/rollback-v110-starts` | Shadow check 5: v1.1.0 starts on a data dir #104 has used. |
| `shadow/rollback-v110-denies` | Shadow check 5: probes whether v1.1.0 serves the files and canaries under `auth/`, `platform/` and `cluster/`, and `hardware.json`. It does, and always will (S3), so the item is a permanent xfail. |
| `shadow/rollback-v111` | Shadow check 5: v1.1.1 starts on a data dir #104 has used and serves nothing under `auth/`, `platform/` or `cluster/`, and not `hardware.json`. Its pass is what meets check 5. |
