# Homelab lab for PR #104: design

- **Date:** 2026-12-21
- **Status:** approved. The implementation plans are kept outside the repo.
- **Covers:** PR #104 (`feat/homelab-platform`). That PR adds the ZFS agent and CRDs, OIDC login through Dex, the Flight Control fleet, the platform addons behind `bootyctl up`, telemetry, and image checks.
- **Branches:**
  - Fixes to #104 go on `feat/homelab-platform`.
  - The lab harness and this spec go on `feat/homelab-lab`, a branch cut from `feat/homelab-platform` and opened as a PR into it.
  - The v1.1.1 backport goes on `release/v1.1.1`, cut from tag `v1.1.0`.

## 1. Goal

Test PR #104 against real machines before it merges, without touching the production homelab.

Two pieces do that:

1. **A lab on the workstation.** libvirt/KVM VMs are provisioned by a lab Booty built from #104. An automated suite then walks every item of the rewritten `docs/verification-checklist.md`. Each run produces a pass/fail report that can be repeated on every push.
2. **A shadow run against production.** #104 runs against a *copy* of the production Booty data and config, with no network, and its output is compared byte for byte with v1.1.0. This proves the upgrade is safe before any real rollout.

Mapping the code for the lab also found real defects. Those are fixed in #104 (M0), and the lab validates the fixes.

### Non-goals

- Running the lab in GitHub CI. It needs KVM, about 20 GiB of RAM and hours of wall time. CI only vets and lints the `lab` build tag and unit-tests the untagged harness packages (§5.6).
- Air-gapped operation. `bootyctl up` and the addons need internet egress by design.
- Hardware that VMs cannot provide. That covers real SMART failures, TPM2/Tang key providers on real hardware, physical disk pulls and vendor NIC firmware. Each has a substitute or an explicit "untested" note (§5.2).
- Image checks against private registries (F6). That is a follow-up issue.
- Upgrading production. The post-merge runbook (§7) is for the user to run.

## 2. Decisions

| Topic | Decision | Why |
|---|---|---|
| Where the lab runs | One workstation with libvirt/KVM and the RAM and disk that preflight asks for (§4.1) | Production must not be disturbed. Everything has to fit on one host. |
| Production involvement | Lab first, then a read-only shadow run on a copy of the production data | Shows that #104 behaves on real config and data without touching production |
| Node OS | Bluefin Server installed to disk by the lab Booty (UEFI HTTP Boot + ProxyDHCP) | This exercises #104's own boot and install path |
| Automation | Full harness plus an automated suite covering every checklist item, with Playwright (in its pinned container) for the browser items | Repeatable on every push |
| Where commands run | `bootyctl` and `kubectl` run on node1 over SSH. The workstation holds no kubeconfig. | The production kube context can never be used by mistake |
| Harness location | Stacked PR `feat/homelab-lab` into `feat/homelab-platform` | Keeps #104's diff reviewable |
| Shape | Checkpointed phase pipeline (§4.8) | A fix-and-retest cycle should not cost a 30–60 min rebuild |
| Phase 8 registry | ttl.sh plus a throwaway cosign key, with public Rekor | Scan pods cannot pull from private or self-signed registries (F6) |
| Defects found | Fix them in #104 (M0). Until a fix lands, its items are `xfail` entries keyed by defect ID, so the fix shows up as `unexpected-pass`. | The report shows green for the right reasons, and the lab does not wait for M0 |
| v1.1.1 | Backport the data-dir deny list | v1.1.0 serves any file in the data dir over TFTP (S3). The backport also makes a rollback from #104 safe (S1). |

## 3. Milestones and acceptance criteria

M0 and M0b each get their own implementation plan. M1–M5 share one plan. The plans are kept outside the repo.

Order: M1 → M5. M0 and M0b are independent of each other and of M1–M4. The lab does not wait for M0: each open defect's items are `xfail` entries (§5.4), and a fix that lands turns them into `unexpected-pass` until the entry is deleted. M1 does not wait for P4 either. The lab network gives its fixed hosts 24h DHCP leases (§4.2), so ProxyDHCP next to libvirt's dnsmasq cannot break a renewal during a run.

### M0: fix #104 (on `feat/homelab-platform`)

Every fix:
- gets a failing unit test first,
- is a small commit with `Signed-off-by` and a `Co-Authored-By` trailer,
- keeps CI green,
- deletes its items' `xfail.yaml` entries once it is merged into the lab branch. S3 is the exception: its entry, `shadow/rollback-v110-denies`, is permanent (§5.4).

The IDs come from the review that ran alongside the lab mapping, and from writing the lab plan (Appendix A). A `(D-<ID>)` tag in a row or a code comment names the M0 decision for that defect: the rule that the row states.

| ID | Sev | Fix |
|---|---|---|
| B4 | high | Gitea `--gitea-db postgres` must not orphan the day-0 SQLite data. Day-0 always installs Gitea on SQLite (`dayZeroGiteaState`). Until a SQLite→Postgres migration exists, `platform config --gitea-db postgres` and the matching API call are **rejected** with an error that names the missing migration, and GitOps keeps rendering Gitea on SQLite. A state that already says `postgres` is left unchanged, and Booty logs a warning at startup. If such a state has never bootstrapped, `platform bootstrap` is refused until it is switched back with `--gitea-db sqlite` (D-B4). HEAD already rejects the switch after bootstrap, and the lab checks that. The fix closes the path before bootstrap. |
| B8 | high | Simple exposure names must resolve to the gateway. `BaseDomain` should use the pinned ingress VIP (`<sub>.<vip>.nip.io`), not the node IP. The domain is recorded in state once the platform is bootstrapped, so later pool or endpoint changes do not rename hosts; installs bootstrapped before the fix keep their endpoint names (D-B8). |
| B12 | high | `bootyctl up` and `join` install to a layout picked at run time: `/usr/local/bin` where `/usr` is writable, `/var/lib/booty/bin` where it is read-only (Bluefin Server, Flatcar). `join` checks every destination before it spends the enrollment token. Spec: `2026-12-22-bootyctl-install-layout-design.md`. |
| Z11 | high | The ZFS agent must enter the host mount namespace (`nsenter -t 1 -m`) instead of a bare chroot into `/proc/1/root`. Then snapshot browse, download and diff work, and new datasets mount. Fix `docs/zfs.md:5` and the agent's package comment, which already claim `nsenter`. |
| Z16 | high | The snapshot-controller runs with `--enable-distributed-snapshotting`. democratic-csi runs csi-snapshotter per node (`--node-deployment=true`), which acts only on the VolumeSnapshotContents the controller labels with its node, so without the flag no VolumeSnapshot becomes ready and phase 4's snapshot, restore and reclaim items fail. |
| B13 | med | The node-health script lists failed units with bash builtins, not `awk`, and runs as `ExecStart=/bin/bash <script>`. Same spec as B12. |
| S7 | med | Local-path PersistentVolumes in `/var/lib/booty/local-path` sit in the data dir that `/data/` and TFTP serve without auth. Both: `local-path/` is denied on `/data/`, TFTP and the template editor, new volumes go to `/var/lib/booty-local-path`, and the startup temp sweep skips `local-path/` (S9). Own plan. |
| Z13 | med | Bluefin Server has no `smartctl`, so SMART health, self-tests, the SMR guard and serial/WWN are blind there. Fixed by the `<tag>-zfs-agent` image (#121). M0 first landed one slice: a missing `smartctl` sets `SMARTAvailable=False` with reason `NotInstalled` and logs one warning. |
| B5 | med | Spegel on k0s: set `containerdSock=/run/k0s/containerd.sock` and the k0s content path. The containerd drop-in this row first ruled out turned out to be needed: it is B24. |
| B7 | med | Pin the Envoy Service to the effective ingress IP and reserve it in a `/32` `autoAssign: false` pool. The API rejects an AdGuard IP equal to that IP (D-B7). |
| B10 | med | Add `--oidcCAFile` (system pool plus that file). `bootyctl up` must merge `booty.env` instead of clobbering it, keeping unknown keys. |
| Z2 | med | `bootyctl up` and `join` label ZFS-capable nodes `booty.dev/zfs=true`, via `--zfs` with auto-detection. |
| Z3 | med | The in-cluster Booty and ZFS agent image defaults to `$BOOTY_IMAGE`, else `ghcr.io/jeefy/booty:<version>` for release builds. `:latest` is only for dev builds. `platform status` shows which image was used. |
| Z8 | med | Find a ZFS object's Argo CD owner by the configured tracking method (by default the `argocd.argoproj.io/tracking-id` annotation, which Argo CD 3.x writes), not only by `argocd.argoproj.io/instance`. |
| Z10 | med | The UI jobs table and `bootyctl zfs list jobs` read `status.progressPct`, the field the agent writes. |
| A1 | med | The watchdog's `/monitor/apps/<x>/history` call accepts the notify token under `--auth=oidc`. |
| A2 | med | The UI logout sends a POST with the CSRF token. |
| A3 | med | `BOOTY_AUTHADMINS`, `BOOTY_AUTHVIEWERS` and `BOOTY_OIDCSCOPES` split on commas and spaces. Booty logs the parsed role lists at startup. |
| A6 | med | Dex connector config keeps YAML types (lists and bools are not quoted into strings). |
| F8 | med | `bootyctl fleet fleets rollback` and `resume` gain `--override-image-check`. On `resume` the flag is only for parity: resume only lowers the fleet's success threshold, so no image check gates it. |
| F12 | med | Honour `--override-image-check` before the "image check running" 409, and do not replace an errored check with a new running one forever. |
| F18 | med | The fleet-telemetry collector's Prometheus exporter uses `resource_constant_labels`, not `resource_to_telemetry_conversion`. |
| F19 | med | Booty's telemetry provider ships a certs.d request Flight Control accepts, its CA and an afterupdating reload hook. |
| F20 | med | Devices send telemetry to the fleet listener's port 443. |
| F21 | med | Toggling telemetry restarts the telemetry gateway. |
| S1 | med | `auth/notify.token` is created only when the platform mode is not off. CHANGELOG and release notes get a rollback procedure. |
| P4 | low | ProxyDHCP's :67 socket binds the broadcast address when relay is off. A co-located dnsmasq then keeps its unicast renewals. Document co-locating Booty with dnsmasq. |
| Z9 | low | The ZFS UI prints each vdev's `layout`, not `type`. |
| P6 | low | The install boot's own `/booted` must not mark a host `installed`, and the "install complete" log must not fire on every `/booted`. Pre-existing. |
| B1, B3, B11, Z4, Z5, A5, S2, S4, P3 | low | Several small fixes. Wrong `bootstrap` hint. Make `--watch` wait out `pending`: the server records `running` before it answers 202, and `status --watch` on `pending` exits non-zero. Wire or drop `--enable-pxe`. Take the disk serial from by-id or sysfs when SMART is missing. Make a reclaimPolicy change recreate the StorageClasses (`Force=true,Replace=true`, with `ApplyOutOfSyncOnly=true` and `compare-options: ServerSideDiff=false` on their Applications, because 3.6's Server-Side Diff fails on the immutable field), and render `is-default-class` as `"true"` or `"false"` on both classes so a default-class change reaches them. Hide actions for role `none`. Gate the notify-token Secret loop on platform mode. Fix the e2e temp-dir leak. Add `--tftp=false` to disable TFTP. |
| B2, F1–F5, F10, F11, Z1, Z6, Z7, Z12, A4, A7 | docs | Rewrite `docs/verification-checklist.md` and fix `auth.md`, `fleet.md` and `zfs.md` to match the code. Details in §5.2 and Appendix A. The rewrite also fixes what the lab found. Dry-run jobs need the typed confirmation too (`zfs.md:268`, Z12). A post-bootstrap `--gitea-db postgres` is rejected, not migrated (checklist lines 28–29, B4). The destructive step decommissions ws2, not ws1 (:96, :101–103). `devices rendered` shows no drift, and `devices resume` reports 0 (:94, F3). Line 34 asks for a CLI silence, but `bootyctl alert` has only list, add and test. |
| S3 | docs | CHANGELOG Security entry for the TFTP/data-dir deny fix already on #104. The released v1.1.0 keeps the defect, so its shadow item stays xfail (§6.3). |

*Accepted when:* every row is merged on #104, the new tests fail before the fix and pass after it, CI is green, and a lab run shows each fixed defect's items passing with their xfail entries deleted. S3's item is tested against v1.1.0, which never changes, so it is the one entry that stays (§5.4).

*Changes from the M0 mapping:* checking every ID against the code before the fixes changed the table above in these ways:
- B5 needs no k0s containerd drop-in of its own. The lab later found that containerd's default `config_path` reaches no `hosts.toml` (B24), so every k0s node gets one.
- B3 moved from the docs row to a code fix, because `platform bootstrap --watch` itself returns on `pending`.
- B4 also refuses to bootstrap a state that already says `postgres`, because the startup warning alone still loses the day-0 data.
- B6 did not reproduce, so it moved to "Refuted or by design" (Appendix A).
- P1 is accepted as designed. Step 4 of "How a host boots" in `docs/booting.md` documents it, so it has no row.
- Z13's `NotInstalled` slice lands in M0. The SMART source stays in Z13's own plan.
- F8's `resume --override-image-check` is parity only.
- The lab's own IDs have no row but are M0 work too, each with an issue: B15–B26, Z14, Z15, Z17, A9–A14, F13–F17, F22, P7–P9, S8 and S9 (Appendix A). S9 goes with S7's plan. F23 is a follow-up, not M0 work.

### M0b: v1.1.1 backport

- Cut `release/v1.1.1` from `v1.1.0`.
- Backport `config.DeniedDataPathFor` to `/data/` and to TFTP. It denies `auth/`, `platform/`, `cluster/`, `registry/`, `hardware.json`, `flatcar_pin.txt` and `*.tmp`. Bring the regression tests with it.
- Add `docs/releases/v1.1.1.md` and a CHANGELOG entry. Open a PR to main following the `release/v1.1.0` precedent.
- Ask the maintainer before pushing the `v1.1.1` tag. Pushing the tag publishes images. Rolling v1.1.1 out to production is not part of this repo.
- Once v1.1.1 is published, pin its image and checksum for the shadow run (`SHADOW_V111_*` in `hack/lab/versions.env`), so `shadow/rollback-v111` runs (§6.3).

*Accepted when:* the release CI on the tag is green (build, provenance, verify), and a v1.1.1 binary refuses `auth/*` and `hardware.json` over both `/data/` and TFTP.

### M1: lab base (on `feat/homelab-lab`)

Deliverables:
- `hack/lab/lab` with `preflight`, `up`, `run`, `down`, `prune` and `smoke`. M3 fills in the suite that `run` drives, and M4 adds `shadow`.
- the libvirt network, the nftables table with its runtime firewalld rules, and the lab CA
- the lab Booty unit and the pinned Bluefin cache
- the registry, MinIO and the docker.io pull-through cache
- VM domains and disks, checkpoint, restore and upgrade-in-place
- vet, test and lint coverage for the `lab`, `live` and `zfsintegration` tags (S5)

*Accepted when:*
- `hack/lab/lab smoke` HTTP-boots the scratch VM `booty-lab-scratch` (`.99`) diskless from the lab Booty, and it answers SSH as `core`.
- `down` leaves no `booty-lab-*` object behind.
- Preflight refuses each bad environment: a kubeconfig or a `BOOTY_*`/`KUBERNETES_*` variable visible to lab commands, subnet already routed, not enough RAM or disk, no passwordless `sudo`.

### M2: install-to-disk spike and P2 fix

- **Spike.** Install one VM to disk with the current code and record what survives: hostname, the `root` and `core` users and their SSH keys, sysexts, `/etc`. Confirm that `/usr/local/bin` is writable. The spike leaves a gate file, and provisioning names it if `/usr/local/bin` turns out read-only.
- **Fix (on #104).** Chosen: a sysinstall credential. Booty renders a second Ignition config, `/etc/booty/installed.ign` (mode 0600). `booty-install.service` passes it to `systemd-sysinstall` with `--load-credential` as `ignition.config`. The credential is sealed to the TPM when there is one. The disk initrd's `bluefin-ignition-credentials` applies it on every boot. It carries only:
  - `/etc/hostname`
  - `root` with the SSH keys and no password, plus sshd enabled
  - `core` exactly as on the netbooted node (wheel, same keys, no password, a sudoers drop-in), because the autopilot SSH actuator logs in as `core` (P5)
  - one `booty-sysext-<name>.service` per extension, which fetches the sysext from Booty once and checks its sha256

  `docs/bluefin.md` describes it. The fix is merged into `feat/homelab-lab`.

*Accepted when:* node1 and node2 install to disk unattended and come back with their hostname, key-based SSH as `root` and as `core` (with `sudo -n` working), the zfs sysext active, `zfs version` ≥ 2.3 and `smartctl`.

### M3: lab suite

`e2e/lab` phases 0–8 (§5), Playwright specs, `xfail.yaml`, the report with its debug bundle, and `docs/lab.md` (how to run the lab, and which items cover each checklist line).

*Accepted when:* `hack/lab/lab run --fresh` finishes with every item passing or listed in `xfail.yaml` under its defect ID. The only skip is the untested TPM2/Tang item.

### M4: shadow run

`hack/lab/lab shadow` and `TestShadow` (§6).

*Accepted when:* `TestShadow` passes against a fresh copy of the production data, apart from its xfail entry for S3, and `rollback-v111` passes once M0b has published v1.1.1. S3 is permanent: the released v1.1.0 never changes, so `rollback-v110-denies` stays xfail, and `rollback-v111` passing is what meets check 5, rollback safety (§6.3; user decision 2026-12-25).

### M5: sign-off

- A green `--fresh` lab report and a green shadow report, both attached to #104. Green means pass or xfail.
- The lab PR is merged into #104.
- #104 is ready to merge to main. That needs M0 first: the lab and shadow reports may have no xfail left apart from the permanent S3 entry, `shadow/rollback-v110-denies`.

## 4. Lab infrastructure

### 4.1 Host prerequisites and preflight

`hack/lab/lab preflight` also runs before `up`, `run` and `smoke`, and fails closed. It checks:

- The tools: `virsh`, `virt-install`, `qemu-img`, `swtpm`, `swtpm_setup`, `podman`, `nft`, `go`, `git`, `npm`, `ssh`, `scp`, `ssh-keygen`, `sudo` and `systemd-run`. Also `/dev/kvm`, libvirt at `qemu:///system`, and the four OVMF files (Secure Boot and plain, code and vars). `go.mod` asks for Go ≥ 1.27.5.
- `npm` builds `web/dist` for the #104 binaries. Playwright, cosign, promtool and the QR decoder run in podman containers pinned by digest, so the host needs no Node for them.
- `sudo -n true` succeeds, so the root-only steps (§4.9) never prompt.
- RAM and disk: at least 22 GiB `MemAvailable`, and free space on the lab state volume: at least 100 GiB for `up` (so for `run --fresh` too), `smoke` and `preflight`, and at least 40 GiB for `run --from N`, which restores its checkpoint as reflink copies. While the suite runs, every `run` reads the free space every 30 s. Below 15 GiB it stops the suite, tears the lab down (`down` keeps the checkpoints and runs), and the report says FAIL and names the disk guard (user decision 2026-12-24). A full fresh run uses about 70 GiB, so the 100 GiB floor leaves the guard's 15 GiB plus a margin. Wave B has its own memory check (§4.7).
- The network: no route and no other libvirt network overlaps `10.77.0.0/24`. Both checks ignore the lab's own bridge and network, so they also pass while the lab is up.
- Production isolation: the scrubbed environment (§4.9) has `KUBECONFIG=/dev/null` and no `BOOTY_*` or `KUBERNETES_*` variable.

### 4.2 Network `booty-lab`

- A libvirt **NAT** network on bridge `virbr-blab`, subnet `10.77.0.0/24`, gateway `10.77.0.1`. The `default` network is never touched. The lab network has no autostart, and `up` reuses it only while it is still on `virbr-blab` and `10.77.0.1`.
- dnsmasq DHCP range `.100–.199`, with fixed 24h leases: node1 `.11`, node2 `.12`, ws1 `.21`, ws2 `.22`, and the smoke VM `booty-lab-scratch` `.99`. Each VM has a fixed MAC, `52:54:00:77:00:<last octet>`. The long leases keep renewals off the wire during a run, so the lab does not need P4.
- No PXE or boot-file options in dnsmasq. The lab Booty is the only source of boot files.
- The MetalLB pool is `.200–.220`. Booty pins Envoy to the first address, `.200`, and keeps it in an `autoAssign: false` pool of its own (B7). AdGuard is pinned to `.201` and `.202` before bootstrap, and Booty refuses `.200` as an AdGuard IP.
- DNS: a dnsmasq wildcard sends `*.lab.booty.test` to `10.77.0.200`. `.test` is a reserved TLD and is never the production domain.
- NAT gives egress to GitHub, quay.io, ghcr.io, docker.io, registry.k8s.io, the Helm repos, ttl.sh and Rekor. The host firewall (§4.9) blocks forwarding into the LAN and other private ranges.

### 4.3 Lab Booty

- Built from the branch under test with `CGO_ENABLED=0` and release ldflags (`main.version` = git describe).
- Runs as the transient system unit `booty-lab-booty.service`, started with `sudo -n systemd-run` as the user's own uid and gid. Its only capability (ambient and bounding) is `CAP_NET_BIND_SERVICE`, its working directory is `<state>/booty-data`, and it logs to journald. The binary runs from `<state>/bin/booty`, labelled `bin_t` so that systemd may execute it under SELinux.
- Start refuses unless the lab nft table is loaded and the ports are free. After `/healthz` answers, the harness checks with `ss` that ProxyDHCP is bound to `virbr-blab`, and fails closed otherwise.
- Flags:
  - `--dataDir=<state>/booty-data --serverIP=10.77.0.1 --httpPort=18080 --tftpPort=16969`. TFTP is not on 69, so OVMF falls through from PXEv4 to native HTTPv4 Boot.
  - `--proxyDHCP=true --proxyDHCPListen=virbr-blab` (ProxyDHCP on 67 and 4011)
  - `--bluefinVersion=<pinned>` with `--flatcarChannel=none --coreOSChannel=none`
  - `--doInstallClearOn=next-boot --installMinDuration=1h`. Each install's success report marks the host installed (P9), and the hour keeps the timing fallback out of reach of a lab install, which reboots after 28-41 s (see `InstallMinDuration` in `e2e/lab/infra/labbooty.go`)
  - `--platform=off --auth=none --sshAuthorizedKeysFile=<state>/ssh/id_ed25519.pub --updateSchedule='0 0 1 1 *'`, and the default `--builtin`
- The Bluefin release is pinned in `hack/lab/versions.env`. A release missing from the cache is downloaded once by a short-lived seed Booty: the lab binary with the platform off and no ProxyDHCP, using Booty's own release download. It lands in `$XDG_CACHE_HOME/booty-lab/bluefin/<v>/`. The cache counts as complete when its `manifest.json` names that version and every file it lists is there and non-empty. Each run copies it, reflinked where possible, into its data dir with the `current` and `lastGood` links pre-set, so the lab Booty downloads nothing.
- Hosts are registered with `POST /register`. node1 and node2 get `os=bluefin`, `extensions=[zfs]`, `installDisk=/dev/vda`, `doInstall=true` and a hostname. They never get the `k0s` extension, because its `k0s-first-boot.service` would fight the k0s that `bootyctl up` installs.

### 4.4 Host services

All three run under rootless podman, as `booty-lab-registry`, `booty-lab-cache` and `booty-lab-minio`, and publish only on `10.77.0.1`.

| Service | Port | Purpose |
|---|---|---|
| Registry (TLS, signed by the lab CA) | 5000 | #104 Booty image (`--booty-image`), ws images v1/v2/v3-bad |
| docker.io pull-through cache (TLS, same CA) | 5001 | Avoids anonymous docker.io rate limits across fresh runs |
| MinIO (plain HTTP) | 19000 | Velero BackupStorageLocation, bucket `velero`. The console is not published. |

- A per-lab CA (`<state>/ca/`) signs the registry and cache certificate. MinIO stays plain HTTP because Velero's values carry no CA.
- After install the harness writes, over SSH: the CA into the OS trust store, `certs.d/10.77.0.1:5000/hosts.toml`, and a docker.io mirror entry pointing at `:5001`. It writes no k0s containerd drop-in: k0s's containerd reads `/etc/containerd/certs.d` through the drop-in `bootyctl up` and `join` write, as on a user's host, so `phase1/dockerio-cache` and `phase1/spegel-mirror` test that drop-in (B24). Phase 1 removes the k0s containerd drop-in that older lab builds wrote, before k0s first starts on a node.
- The cache keeps its data in the user cache dir, so it survives `down` and fresh runs.
- The ws images bake the CA in.
- Phase 0 checks the registry and cache `/v2/`, MinIO's health and the `velero` bucket.

### 4.5 Node VMs

| VM | vCPU | RAM | Disks | Firmware |
|---|---|---|---|---|
| node1 | 8 | 12 GiB | `vda` 80 GiB thin (install target), plus 3× 10 GiB **SATA** spares, serials `LABN1D1`–`LABN1D3` | OVMF, Secure Boot off |
| node2 | 4 | 6 GiB | `vda` 50 GiB thin, plus 1× 10 GiB SATA spare `LABN2D1` | OVMF, Secure Boot off |

- SATA (AHCI) spares, not virtio, give real `/dev/disk/by-id/ata-QEMU_HARDDISK_<serial>` names and SMART data.
- The spares get libvirt `<iotune>` caps, so scrubs and resilvers last long enough to interrupt.
- Spare disks are recreated on `--fresh`, so stale ZFS labels never leak between runs.
- Post-install setup over SSH, once root SSH answers on the installed disk and systemd has settled:
  - wait for `booty-sysext-zfs.service`, then check the hostname, sshd, the zfs sysext in `/var/lib/extensions`, `zfs version -j` ≥ 2.3 and `smartctl`
  - turn off zram swap and the systemd-sysupdate timers
  - install the lab CA and containerd `certs.d` (§4.4)
  - cap systemd-coredump at 2 GiB a core (`ProcessSizeMax` and `ExternalSizeMax` in `/etc/systemd/coredump.conf.d/50-lab-cap.conf`), so a crash cannot fill the disk
  - copy in the #104 `booty` and `bootyctl` binaries to `/usr/local/bin`, which M2 confirmed is writable
  - if firewalld is active, open the ports k0s, Cilium and MetalLB need, plus HTTP, HTTPS and DNS, and trust the pod and service CIDRs

### 4.6 Workstation images and VMs

- `hack/lab/ws/Containerfile`:
  - base `ghcr.io/ublue-os/bluefin:stable@sha256:<pinned>`
  - flightctl-agent, flightctl-selinux and flightctl-greenboot 1.4.2 from rpm.flightctl.io. The 1.4.1 server has no Fedora 45 agent RPM. The agent stays disabled until enrollment.
  - the `otelcol-contrib` binary from the pinned collector image, run by a unit that reads `/etc/otelcol/config.yaml` (the path Booty writes, F11). A flightctl `afterupdating` hook restarts it.
  - node_exporter on `127.0.0.1:9101` with its default collectors (including hwmon and power_supply) and the textfile collector
  - a timer that writes `booty_bootc_staged_failed` every 5 minutes
  - the lab CA, and root's lab SSH key through an sshd drop-in
  - the nodes' systemd-coredump cap (§4.5)
  - `uupd` and the Flatpak preinstall turned off, so the image never updates itself
- Three tags go to the lab registry:
  - `v1`
  - `v2`, which adds a marker file
  - `v3-bad`, which adds a greenboot `required.d` check that always fails, so the update rolls back and the device reports failure
- `bootc-image-builder` (rootful podman) turns `v1` into a qcow2. `up` builds the images and the qcow2 before any VM starts, so the build does not compete for RAM. ws1 and ws2 each boot from their own overlay on that qcow2.
- **ws1:** 4 vCPU, 5 GiB, 64 GiB thin. **ws2:** 2 vCPU, 3.5 GiB, 64 GiB thin.
- Both use OVMF with Secure Boot on (MS keys, Bluefin's shim is MS-signed, SMM on) and an emulated TPM 2.0 (`tpm-crb`, swtpm through libvirt). libvirt runs `swtpm_setup`, which creates the EK certificate. The lab does not call it itself.

### 4.7 Memory waves

| Wave | Phases | Running | Approx. RAM |
|---|---|---|---|
| A | 0–5 | lab Booty, node1, node2 | 18.5 GiB |
| B | 6–8 | lab Booty, node1, ws1, ws2. node2 is cordoned, drained and shut down. | 20.5 GiB |

- Phase 6's first item, `wave-b`, switches waves. It cordons and drains node2, shuts it down, checks memory and starts ws1 and ws2.
- The memory check needs `MemAvailable` ≥ ws1 + ws2, that is 8.5 GiB, once node2 is shut down. node1, the lab Booty and the lab's containers already run, so `MemAvailable` already excludes them, and preflight checked the host before they started. More headroom would fail hosts that preflight accepts: 22 GiB, less node1's 12 GiB and about 1 GiB for the lab Booty and the containers, leaves about 9 GiB.
- Draining node2 can leave CNPG or AdGuard replicas degraded in wave B. Wave B assertions do not depend on them, and the report notes the drain.

### 4.8 Checkpoints

- After each **passing** phase the suite takes a checkpoint in `<state>/checkpoints/phaseN/`:
  1. Shut down every running VM cleanly. On a 5-minute timeout the run fails; it does not destroy the VM.
  2. Copy each VM's directory (disks and NVRAM, reflinked where possible), its inactive domain XML, and its swtpm state (a tar taken under sudo that keeps SELinux labels and xattrs).
  3. Copy the lab Booty data dir, the registry and MinIO data, and the lab's saved values and MinIO credentials. The docker.io pull-through cache stays in the user cache dir (§4.4) and is not checkpointed.
  4. Write `manifest.json` with the #104 SHA, lab SHA, Bluefin version, image digests (including a stamp of the ws base qcow2), the running VMs and the date.
  5. Start the VMs that were running again, wait for root SSH, import any ZFS pool a node did not import at boot (Z15), then wait until k0s and Booty are ready.

  The checkpoint is written as `phaseN.tmp` and renamed when complete. There is no qcow2 overlay chain.
- `run --from N` (N is 1–8) restores the checkpoint of phase N-1:
  - It refuses before restoring if that checkpoint's ws1 and ws2 disks overlay a different ws base qcow2, and asks for `run --fresh`.
  - It stops the lab Booty and the services, restores the VM files and data, rebuilds the artifacts, and restarts the services and the lab Booty.
  - It boots the VMs that were running and waits for root SSH, imports the nodes' ZFS pools, then waits for k0s and Booty `/healthz` on node1.
- If the #104 SHA differs from the checkpoint's, the harness **upgrades the lab in place** before continuing. There is no flag for this, and an upgrade without a SHA change is not supported.
  - The lab Booty already runs the new binary, from the restart above.
  - Each running node gets the new `booty` and `bootyctl` where it has them, then its `booty.service` restarts.
  - When node1 runs, the new image is re-synced with `platform bootstrap --booty-image`. The harness then waits, up to 15 minutes, until every in-cluster workload on the Booty repository runs the new image and has rolled out, and fails the resume otherwise. A DaemonSet that targets a node the checkpoint left shut off, as the ZFS agent after phase 6, never replaces its pods on the running nodes, so the harness deletes the stale ones there and the DaemonSet rolls on them; the shut-off node's pod is ignored.
- A resume that keeps the #104 SHA but runs another lab build (another lab commit, or a dirty tree) does not upgrade the nodes. They keep the checkpoint's `booty`, `bootyctl` and in-cluster image, while the lab Booty runs the new build. The report then gets a note that names both images and points to `run --fresh`. When such a resume runs phase 3 and the agent's image is not the run's Booty image, `phase3/agent-daemonset` fails.
- Every `--from` run is marked `resumed` in the report.
- Time-bound credentials are minted inside each phase, never carried across a checkpoint. That covers join tokens, ID tokens and the 15-minute enrollment bundles.
- Only `run --fresh` counts for sign-off. It runs `down`, `up`, then phases 0–8. `prune` keeps the newest 3 checkpoints by default (`--keep N`).

### 4.9 Safety rails

- **Scrubbed environment.** Every workstation command gets only `PATH`, `HOME`, `USER`, `LOGNAME`, `LANG`, `LC_ALL`, `TMPDIR` and `XDG_RUNTIME_DIR`, plus `KUBECONFIG=/dev/null` and explicit per-call extras. Everything else is dropped, including `BOOTY_*`, `KUBERNETES_*`, `SSH_AUTH_SOCK`, `GH_TOKEN` and `GITHUB_TOKEN`.
- **No kubeconfig on the workstation.** `bootyctl` and `kubectl` run on node1 over SSH, as root with the lab key and the lab's own `known_hosts`. kubectl is k0s's. bootyctl talks to `http://10.77.0.11:8080` and keeps its token cache on node1. So bootyctl uses node1's DNS and trust store, which phase 1 extends with the platform CA. The production kube context is never readable from inside the lab.
- **LAN exposure.** The nftables table `inet booty-lab`:
  - accepts from `virbr-blab` only established traffic, ICMP, DHCP (67, 4011), and DNS and the lab ports on `10.77.0.1` (18080/tcp, 16969/udp, 5000, 5001, 19000), and drops the rest
  - drops traffic to `10.77.0.1`, 18080/tcp and 16969/udp from every other interface except `lo`
  - drops forwarding from the lab to RFC1918, CGNAT and link-local ranges outside the lab subnet, all IPv6 forwarding, and new connections into the bridge

  firewalld owns the zone of `virbr-blab` (`libvirt`), so the lab also adds matching runtime-only rich rules there. Permanent firewalld config is never edited. `down` removes the table and the rules.
- **Root operations.** Only these use `sudo -n`: nft and firewall-cmd; `systemd-run` and `systemctl` for the lab Booty, and `ss` to check its binds; rootful podman for the ws images and bootc-image-builder; and `tar` for the swtpm state in checkpoints.
- **DNS.** Host DNS and `/etc/hosts` are never modified.
  - Playwright runs in its pinned container with host networking and `--host-resolver-rules=MAP *.lab.booty.test 10.77.0.200`. Its test fixture aborts every https request to a host outside `*.lab.booty.test`, so `ignoreHTTPSErrors` only ever covers lab hosts.
  - The Go suite's HTTP client dials `*.lab.booty.test` at `10.77.0.200` directly, without a DNS lookup.
  - `bootyctl` runs on node1, which uses the lab DNS and the trusted CA.
- **Naming.** Every libvirt object, podman container, nft table and systemd unit is named `booty-lab` or `booty-lab-*`. `down` removes only those names, then checks that none is left.
- **ProxyDHCP** is bound to `virbr-blab`, so production PXE clients on the LAN never see the lab Booty. The harness checks that bind after every start.

## 5. Test suite

### 5.1 Layout and entry points

```
hack/lab/lab                 # wrapper: go run ./e2e/lab/cmd/lab "$@"
hack/lab/versions.env        # every pin: Bluefin, ws base, container images, flightctl agent, Playwright, v1.1.0
hack/lab/ws/                 # Containerfile, files/, v3-bad/, bib-config.toml.tmpl
hack/lab/playwright/         # package.json, package-lock.json, playwright.config.ts, lib/, specs/
e2e/lab/
  lab_test.go                # //go:build lab. TestLab: phases 0..8 as ordered subtests
  phaseN_*_test.go           # //go:build lab. one file per phase
  checkpoint_test.go         # //go:build lab. the checkpoint hook
  shadow_test.go             # //go:build lab. TestShadow (§6)
  cmd/lab/                   # the lab CLI
  labenv/ labtest/ report/   # scrubbed exec and SSH; items, Playwright runner, debug bundle; report and xfail
  preflight/ infra/ vm/      # host checks; network, firewall, services, lab Booty; domains and checkpoints
  topology/ bootstrap/ login/ zfslab/ fleetlab/ telemetrylab/ imagelab/ shadow/   # per-phase helpers
  xfail.yaml, shadow-allow.yaml
```

- Commands: `preflight`, `up`, `down`, `run [--fresh|--from N]`, `smoke [--install]`, `prune [--keep N]`, `shadow fetch --from-production` and `shadow run`.
- `hack/lab/lab run` does four things:
  1. Builds `web/dist`, `booty`, `bootyctl` and the #104 image, and pushes the image.
  2. Brings the lab up (`--fresh`), or restores a checkpoint (`--from`).
  3. Runs `go test -tags=lab -count=1 -timeout=16h -run '^TestLab$' ./e2e/lab` with `LAB=1`. The state dir, run dir, start phase and mode go in as `-lab.*` flags.
  4. Records phase 9 (§5.2).
- The suite skips unless `LAB=1` is set and `/dev/kvm` exists.
- Only the test files carry the `lab` build tag. The helper packages are untagged, so the repo's gofmt, vet, lint and plain `go test` cover them. There are no XML templates: domain and network XML are rendered in Go.
- Child processes stop with SIGTERM. A process that ignores it is killed after a grace period, and a shadow Booty that needs the kill fails its check.

### 5.2 Phase map

Each item is a subtest `TestLab/phaseN/<id>`, reported as `phaseN/<id>`. `docs/lab.md` maps every checklist line to its items. A phase that fails stops the run, and a checkpoint is taken only after a pass. Items inside a phase are soft-fail: the rest of the phase keeps running, so one run shows every problem.

| Phase | Items (what is asserted, and how) |
|---|---|
| **0 Topology** (wave A) | The registry, the cache, MinIO and the `velero` bucket are healthy. node1 and node2 are registered (§4.3) and started. Per node: it HTTP-boots from the lab Booty, and the host record shows the UKI fetch and `netbootPlatform=efi`. It reaches `mode=installed` when its install reports success, just before it reboots into the disk, and the lab Booty's journal names the report as the trigger (P9). Its boot disk is switched to the installed disk, and root SSH answers there within 40 min. The post-install setup passes (§4.5). The SATA spares are visible by-id with SMART. Then node1 resolves `x.lab.booty.test` to `.200`, and no address in the MetalLB pool answers ping. |
| **1 Bootstrap** | Run `bootyctl up --endpoint 10.77.0.11 --monitoring prometheus --exposure custom --domain lab.booty.test --metallb-pool 10.77.0.200-10.77.0.220` on node1, without `--zfs`: `up` and later `join` detect each node's zfs module and label the node `booty.dev/zfs=true` (Z2). Pin AdGuard with `platform dns --adguard --adguard-replicas 2` and IPs `.201` and `.202` before bootstrap. Then `platform bootstrap --booty-image 10.77.0.1:5000/booty:<sha>`, polling `platform status --json` until ready. The lab polls instead of using `--watch`, which B3 fixed, so that a failed run leaves its last status as an artifact. Every Argo CD Application must reach Synced/Healthy within 20 min (B2). A docker.io pull on node1 reaches the lab cache through Booty's containerd drop-in (B24). Solo renders no Spegel, which is Ready only with a peer on another node (B23). The Envoy VIP is `.200` (B7). The platform CA goes into node1's and node2's trust stores. Gitea DB (B4): `platform config --gitea-db postgres` is rejected before bootstrap and again after it. After bootstrap Gitea stays on SQLite and Healthy, and an admin token and repo made before the attempt still work. Re-running `platform bootstrap` produces no delete events (Argo adoption). Alertmanager proxy: through Booty's API, list alerts, then create and delete a silence. Playwright does the same in the Alerts view (bootyctl has no silence command). AdGuard: pods Ready, `schema_version: 28`, `.201` resolves `x.lab.booty.test` to `.200`, and the sync job runs. Velero against MinIO: BSL Available, a Backup completes, and a Restore brings back a deleted test namespace. A backup of a local-path claim keeps its data, and the restore brings it back (B22). One run of the descheduler CronJob succeeds and evicts nothing in `velero` (B20). On k0s, `KubeSchedulerDown` and `KubeControllerManagerDown` stay out of the active alerts (B18). `kube-system` has no kured-uncordon CronJob (B17). Velero's repository-maintenance pods carry its exclude label, a Backup of namespace `velero` lists none of them, `velero backup delete` removes that Backup for good, and the `velero` Application stays Synced and Healthy (B25). `platform addons` lists the expected states. The default in-cluster image is not `:latest` (Z3; probed in-process, because the lab always passes `--booty-image`), and `platform status` prints the image. `fleet promote --yes`, then `bootyctl join` on node2: two nodes Ready, node2 appears in hosts, and both nodes carry `booty.dev/zfs`. Spegel, which `fleet promote` deploys, then becomes Ready (B23), and a pull on node1 reaches it (B24). Both nodes run with at least the inotify limits of the sysctl drop-in `up` and `join` write (B26). |
| **2 Login / Dex** | `--auth=none` logs its warning. Run `platform dex --enable --booty-url http://10.77.0.11:8080 ...` and wait until the issuer discovery document matches. The notify token exists and is mirrored to the renovate namespace. Restart node1's Booty with OIDC from an env file and a systemd drop-in: `--oidcIssuer`, `--oidcClientID=booty`, `--oidcClientSecretFile`, `--oidcCLIClientID=bootyctl`, `--authPublicURL`, `--authAdmins`. Booty trusts Dex only through `--oidcCAFile` (B10): the drop-in hands it a trust bundle without the platform CA, and a restart without the flag must fail discovery on Dex's certificate. `bootyctl login` device flow (approved through Playwright), `whoami`, token cache mode 0600. Playwright: browser login, then the role badge. Machine endpoints without login: `/bluefin/<mac>/…` returns 200 for a registered host, a bad enroll token returns 401, and an admin-minted token enrolls. Without a login, `/register` refuses `role: control-plane` and an `ignitionFile` with 403 and stores nothing, so neither MAC's own node config is served (A10). The watchdog history call works for the admin, and with the notify token under OIDC (A1). Comma-separated admins parse (A3). A re-run of `bootyctl up` keeps the drop-in and Booty on OIDC. It also keeps the `booty.env` keys it does not manage (B10). Viewer: swap Dex's single static user, then the UI hides actions and a POST mutation returns 403 and is audited. Role `none` hides actions (A5). Log out ends the session and lands on a page that starts no new login (A2). Refresh works after the cached expiry is forced into the past. |
| **3 ZFS Z1–Z4** | The agent DaemonSet runs on both nodes. `zfs list devices` shows serials `LABN1D*` and `LABN2D1`, with SMART available. `zfs preview -f` and `zfs apply -f … --confirm tank` of `tank` as a mirror of D1 and D2: `zpool status` shows ONLINE. Dataset `tank/data` gets the requested properties. `tank` and `tank/data` are mounted as seen from the host. A failure there is a real Z11 finding, and the item then mounts them from the host so phases 4 and 5 can run. A scrub job over several GiB of data with iotune caps: progress, Events, and `zpool status`. Restarting the agent mid-scrub re-attaches the job. `booty_zfs_*` metrics reach Prometheus. `zpool offline` fires ZFSPoolDegraded within 8 min (Z7), and onlining the disk resolves it. A snapshot policy with a 1-minute schedule and retention 2 creates and prunes. Encryption: a key Secret, then reboot node1. The pool is imported again, `keyStatus` is unavailable, then a `dataset.unlock` job makes it available again (Z1). Replication to node2: an SSH Secret from `ssh-keyscan`, then a full and an incremental send. A wrong `known_hosts` is refused. TPM2 and Tang: recorded as **untested** (skip with reason). |
| **4 democratic-csi** | Pre-create `tank/k8s` and `tank/k8s-snapshots`. `platform storage --enable --parent-dataset tank/k8s --default-class dataset --snapshot-parent-dataset tank/k8s-snapshots`. A PVC binds, the volume shows in `zfs list`, and `csiVolumeRef` is set. A VolumeSnapshot is created and restored. Repeat with `--zvol`. Deleting a PVC removes its dataset under `Delete`. For `Retain` the test patches one PV, so later claims keep `Delete`: the dataset stays. Last, `platform storage --reclaim-policy Retain` and then `Delete` recreate both classes (new UIDs) on Applications that diff client-side (`ServerSideDiff=false`), a sync that changes nothing and a refresh keep them, and `--default-class zvol` and then `dataset` move the explicit `is-default-class` annotation, recreating both classes each time (Z5). A `local-path` claim gets its volume in `/var/lib/booty-local-path`, and a canary volume in `/var/lib/booty/local-path` is served neither over `/data/` nor over TFTP, and the template editor rejects it (S7). |
| **5 ZFS Z6** | `zfs snapshots list` returns the expected data. Snapshot browse, download, the 413 for a download over 64 MiB, and diff work (Z11). `zfs job create dataset.rollback --target ZFSDataset/<name> --confirm … --dry-run` changes nothing. The dry run needs `--confirm` too (Z12). `--target` takes the object name, not the dataset path (Z6). A typed-confirmation mismatch is rejected by both the server and the agent. `zfs apply --gitops` produces a Gitea commit that Argo applies. A preview names the GitOps owner, and a plain apply leaves an Argo-managed object alone (Z8). Job progress: kubectl sees `progressPct` move and finish. The UI and `zfs list jobs` show it too (Z10). Playwright: pools, disks and snapshots render, and destructive actions require the typed name. In the UI, the vdev layout (Z9) and snapshot browsing (Z11) render. |
| **6 Flight Control** (wave B) | The first item moves to wave B (§4.7). `platform fleet --enable --domain fleet.lab.booty.test`: flightctl pods Ready, and Playwright sees the home-page status. Fleet status through OIDC. **Create the fleet first (F1):** `fleets apply -f bluefin.yaml`, a BatchSequence with a canary batch and a fleet-level `successThreshold` (F2). The Ignition bundle carries the requested labels. ws1 enrolls through `bundle --format qr`: the test decodes the PNG in a container and runs the install URL on ws1 over SSH within 15 min. The link works once, then returns 404 (F10). ws2 enrolls through the `shell` bundle and is **denied**, then re-enrolled and approved. `approve ws1 --fleet bluefin --ring canary`: labels are present, and `status.integrity` is captured as information only (F4). Both device names are saved as run values, so phases 7 and 8 find them after a resume. Rollout v1→v2 shows per-batch progress. `v3-bad`: the batch misses its threshold, the rollout shows Suspended, then `resume` (the threshold is restored afterwards). `fleets rollback bluefin --to v1 --confirm bluefin`: `bootc status` on both devices shows v1. `devices rendered` shows no drift, and `devices resume` reports 0 (F3). Console: a scripted shell runs, an audit entry records the user and reason, and a cross-Origin WebSocket gets 403 and is audited. **DESTRUCTIVE (ws2):** `devices decommission ws2 --confirm ws2`. |
| **7 Telemetry** | ws1's node_exporter answers locally. `platform fleet --telemetry` and `fleet telemetry bluefin`. The collector on ws1 gets its certificate. ws1's OTLP traffic reaches the collector through the gateway, and ws1's node_exporter series appear in Prometheus. `fleet health ws1` and the web device panel (Playwright) show live data. Live alert: a textfile metric (`node_hwmon_temp_celsius` 95) fires WorkstationHot, and removing it resolves the alert. Alerts that need 30 min to 72 h (Stale, BootcUpdateFailing, DiskFull, MemoryPressure, BatteryLow) are covered by `promtool test rules` against the PrometheusRule pulled from the cluster, which must also match the checked-in copy. |
| **8 Image checks** | Generate a throwaway cosign key. Push to `ttl.sh/booty-lab-<run>-…:2h` a signed image, an unsigned image, and a copy of an old base image with known CRITICAL CVEs. Run `platform fleet --image-checks --image-severity CRITICAL --image-public-key cosign.pub` (F5): the Trivy server is Ready and its DB downloads. `image-check <signed> -w` passes. The unsigned and vulnerable images fail. `fleets apply` with a failing image is blocked. `--override-image-check` goes through and is audited. `rollback` and `resume` take the override too (F8). An override for an image whose check errors goes through too (F12). At the end image checks are turned off again. |
| **9 CI** | Not run by the suite. After the suite, `hack/lab/lab run` asks `gh` for #104's checks, in the user's own environment, and adds notes to the report: whether #104's head is the tested SHA (STALE otherwise), whether `zfs-integration` is missing or not SUCCESS, and one note per check. Notes never change the result. If `gh` is unavailable, a note says so. |

### 5.3 Playwright

- `@playwright/test` is pinned in `hack/lab/playwright/package.json`, and its lockfile resolves against registry.npmjs.org (same rule as `web/`). It matches the pinned Playwright container image, which brings its own Chromium. Only the Chromium project runs.
- The Go suite runs each spec in that container with host networking. `hack/lab/playwright` is the work dir, and the run's `playwright/` dir takes the results. The container runs `npm ci`, then the spec with the JSON reporter. The suite folds the results into the report and keeps traces and screenshots for failures.
- Browsers run headless. `ignoreHTTPSErrors` is on, but the shared `test` fixture (`lib/test.ts`) aborts every https request to a host outside `*.lab.booty.test`. Booty is reached at `http://10.77.0.11:8080`.
- Specs log in through `lib/login.ts` with `LAB_BOOTY_URL`, `LAB_DEX_EMAIL` and `LAB_DEX_PASSWORD`.
- Selectors come from the UI code: `.user-menu .badge`, `data-requires`, and Dex's `#login`, `#password`, `#submit-login` and `#user_code`.

### 5.4 Expected failures

- `e2e/lab/xfail.yaml` holds entries of the form `{id, defect, reason, issue?}`. `id` is `phaseN/<item>` for a phase item, or `shadow/<check>` for a `TestShadow` check. `defect` is an Appendix A ID, and `issue` is an optional link. Each entry covers exactly one item.
- An xfail item that fails is reported as `xfail`. An xfail item that **passes** is reported as `unexpected-pass` and fails the run, so stale entries get removed. That is how the lab validates each M0 fix.
- At plan time the file holds 26 entries: 4 in phase 1, 6 in phase 2, 10 in phase 5, 3 in phase 8 and 3 for the shadow run.
- After M0 only `shadow/rollback-v110-denies` (S3) should remain. It is permanent, because the released v1.1.0 never changes (user decision 2026-12-25). Shadow check 5 is met by `shadow/rollback-v111` passing instead (§6.3). Environment limits are `skip` with a reason, never xfail.

### 5.5 Report and debug bundle

- `<state>/runs/<ts>/report.md` and `report.json` contain:
  - every item with its status (pass, fail, xfail, unexpected-pass or skip), duration and artifact paths
  - versions: #104 SHA, lab SHA, the #104 image, and every pin from `versions.env`
  - notes, including the node2 drain and phase 9
  - `fresh` or `resumed`
- On any failure the harness collects a debug bundle:
  - journals since the run started, for the lab Booty and, over SSH, for node1's `booty` and `k0scontroller`
  - the cluster's events and every Argo CD Application
  - `bootyctl platform status --json`
  - Playwright traces
  - `virsh dumpxml` for each VM

### 5.6 CI hooks (compile-only)

The Makefile `vet` and `lint-go` targets and CI's test job gain the following (S5):
- `go vet -tags=lab ./e2e/lab/...` and `golangci-lint run --build-tags=lab ./e2e/lab/...`
- the same checks for `live` (`./pkg/autopilot/report/`) and `zfsintegration` (`./pkg/zfs/...`)
- `./e2e/lab/...` in the plain vet and `go test` runs, which cover the untagged helper packages

## 6. Production shadow run (M4)

### 6.1 Inputs (read-only on production)

`hack/lab/lab shadow fetch --from-production` is the only command that contacts production. Without the flag it refuses. The lab names no production host: the user sets `LAB_PROD_HOST` (`<prod-host>`, the production host's SSH alias, which is also its kube context name) and `LAB_PROD_DATA` (`<prod-data>`, the absolute path of Booty's data dir on that host). The command refuses to run when either is unset or empty, or when the host is not a plain name or the path is not absolute and clean, before it prompts. Then the user must type `<prod-host>` before the first SSH or rsync. It runs in the user's own environment, because it needs their SSH alias and kube context; the two variables never reach the lab's scrubbed environment. Only the fetch record, `<state>/shadow/fetch.json`, carries their values on: it names the source `<prod-host>:<prod-data>`, and `TestShadow` copies it into the report's Notes.

1. Measure `<prod-data>` with `ssh <prod-host> sudo -n du -sb <prod-data>`. The workstation needs three times that plus 1 GiB free.
2. Copy it into `<state>/shadow/prod-data` with `rsync -aH --no-owner --no-group`, using `sudo -n rsync` on the far side and leaving out `/config`. On the production host rsync only reads. `du` and `rsync` run under `sudo -n` there and fail if sudo would prompt. ACLs and xattrs are not copied. The pod image is distroless, so `kubectl cp` is not an option.
3. Copy the `booty-config` ConfigMap keys (`authorized_keys`, `ignition.yaml`, `join.sh`) into `<copy>/config/` with `kubectl --context <prod-host> get`. This is a read.

Nothing on production is written: not the cluster, the pod nor the hostPath. The copy is mode 0700, is never committed, and is deleted after the run unless `KEEP_SHADOW=1`.

### 6.2 Runs

Two binaries are compared, each against its **own fresh clone** of the copy. A fresh clone matters because GETs such as `/ignition.json` mutate `hardware.json`.

- **v1.1.0:** the binary from the pinned v1.1.0 image, checked against its pinned sha256.
- **#104:** the branch build with `CGO_ENABLED=0`.

Each run is isolated the same way:
- A user and network namespace with only loopback (`unshare -rn`), and `env -i`. There is no GitHub token, no service-account token and no `KUBERNETES_*`.
- `systemd-run --user --scope -p MemoryMax=128M` starts Booty in that namespace. 128 MiB is a tight bound, chosen so that a memory regression in either binary fails the run rather than passing unnoticed. The memory check (§6.3) holds peak RSS to the same bound.

Flags:
- **The same render settings for both binaries, so responses compare byte for byte:** `--serverIP=192.168.1.10 --serverHttpPort=80 --profile=kubeadm-worker --k8sVersion=v1.34.3 --cniVersion=v1.1.1 --containerdDisk=/dev/sda --flatcarChannel=stable --coreOSChannel=none --sshAuthorizedKeysFile=<clone>/config/authorized_keys`
- **Changed for isolation:**
  - `--autopilot=off --proxyDHCP=false` and unprivileged `--httpPort`/`--tftpPort`
  - for #104 only, `--platform=off`, and `--kubeconfig` pointed at the recorder (§6.3)
  - `--githubAPIURL=http://127.0.0.1:9 --githubDownloadURL=http://127.0.0.1:9` and `BOOTY_FLATCARURL=http://127.0.0.1:9/%s/%s/%s`
  - `--updateSchedule='0 0 1 1 *'`
  - `--kubeadmJoin=static` with a fixed `--joinString`

### 6.3 `TestShadow` checks

1. **Clean start.** `/healthz` is OK. The logs contain only the expected sync failures against the blackholed upstreams. The data-dir diff after start is on an allow-list. No `auth/` secrets appear with the platform off (S1, #138).
2. **Byte-identical renders.** For every MAC in the production `hardware.json`, fetch `booty.ipxe`, `ignition.json`, `update-check`, `version.txt` and `version.json`, plus `/info`, and diff #104 against v1.1.0. Any intended difference must be in `e2e/lab/shadow-allow.yaml` with a reason.
3. **No cluster writes.** #104 runs with `--kubeconfig` pointed at the `pkg/cluster/k8s/fake` recorder. It sends no mutating request apart from the notify-token PATCH to `renovate/booty-notify-token`. That PATCH is its own item (S2, #139): with the platform off, #104 must not send it.
4. **Memory.** Peak RSS on the real data stays below 128 MiB.
5. **Rollback safety.** Start v1.1.0, and separately v1.1.1, on a clone that #104 has already used, with canary files under `auth/`, `platform/` and `cluster/`, and its `hardware.json`. Both must start. v1.1.1 must serve none of them over `/data/` or TFTP. v1.1.0 does serve them, and always will: S3 is permanent, because the released v1.1.0 never changes (user decision 2026-12-25), so `rollback-v110-denies` stays an xfail entry for good. The check is met when `rollback-v111` passes, once M0b has published and pinned v1.1.1. v1.1.1 is pinned (`SHADOW_V111_*` in `hack/lab/versions.env`).

These make nine items: `clean-start`, `no-auth-platform-off`, `renders-identical`, `memory`, `no-cluster-writes`, `no-notify-token-write`, `rollback-v110-starts`, `rollback-v110-denies` and `rollback-v111`.

## 7. Post-merge production runbook

This goes in `docs/releases/` with the release that carries #104.

1. Move production to **v1.1.1** first.
2. Bump to the release that carries #104.
3. Watch `/healthz`, the pod's memory against its limit, and the logs for 30 min.
4. Rollback is one tag bump back to v1.1.1. It is safe because v1.1.1 denies `auth/` and `platform/` (S1, S3). That holds only while the data directory is on a case-sensitive filesystem that does not normalize names, with no link to the denied files (A14, #218). Never roll back to v1.1.0, which serves them (S3, permanent).
5. Optional: rotate `auth/notify.token` after the upgrade settles.

## 8. Risks and open spikes

| Risk | Mitigation |
|---|---|
| The P2 fix needed a mechanism (sysinstall credentials vs. a first-boot pull from Booty) | Chosen in M2: a second Ignition config passed as a sysinstall credential (§3). The spike also gates `/usr/local/bin` writability and `core` SSH with `sudo`. |
| Z11 can leave new datasets unmounted, and phases 4 and 5 need them | `phase3/datasets-mounted` reports it as a real finding, then mounts the datasets from the host so the later phases still run. |
| OVMF goes PXEv4 → timeout → HTTPv4, which costs about 30 s per boot | Boot deadlines allow minutes. |
| Unknowns about Bluefin Server (firewall, zram, `/usr/local` writability, root SSH for replication) | The M2 spike records them. Provisioning checks and configures them over SSH after every install (§4.5). |
| bootc-image-builder or Secure Boot for the Bluefin desktop image | `up` builds the images before any test depends on them. Fall back to Secure Boot off for ws2 if needed (recorded in the report). |
| docker.io and ghcr.io rate limits, ttl.sh availability, Rekor reachability | Pull-through cache (§4.4) and checkpoints reduce pulls. Phase 8 retries, then reports `skip: upstream unavailable`, which never counts as a pass. |
| Disk budget: one host's free disk vs. VM disks, images, registry and checkpoints | Thin disks, reflinked checkpoint copies, the preflight floors (100 GiB for a fresh run, which uses about 70 GiB, and 40 GiB for `run --from N`), every run stopping itself and tearing the lab down below 15 GiB free (user decision 2026-12-24), and `prune` keeping the newest 3 checkpoints |
| Time-based flakiness (Argo sync, Dex discovery, Trivy DB, alert `for:`) | Poll with explicit deadlines, never fixed sleeps. Deadlines are listed per item in the suite. |
| Rekor publishes the throwaway public key and test-image digests | Throwaway key and random image names. Nothing identifying is published. |

## Appendix A: defect IDs

The IDs come from the adversarial review of #104 on 2026-12-21. Each finding was checked against the code with file:line evidence, and many were reproduced with probe tests. Z8–Z12, F12, P5 and P6 were found while writing the lab plan, and each was checked by an independent verifier. B12, B13, S7 and Z13 were found by the M2 install-to-disk spike on 2026-12-22 and the assessment that followed it. B14 was found by the lab's first phase 1 run on 2026-12-23, and B15 and B16 once the B14 fix let every Application compare. Z14–Z16, F13 and F15–F21 were found by the lab's runs of phases 3 to 7, and F14, F18 and F20 are worked around by those runs. B17–B25, Z17, A9, F22, F23, P7, P8, S8 and S9 were found by the lab and by the M0 mapping that checked every ID against the code before the fixes. A11 was found on 2026-12-26 by the review of the A6 fix and confirmed on 2026-12-29. A10 was found on 2026-12-28 by a review of what `/register` accepts without a login. P9 was found on 2026-12-28 by the lab's fresh run after the P6 fix. B26 was found on 2026-12-29 in node1's journal after the lab's `--from 1` run, whose checks all passed. A12 was found on 2026-12-29 by the review of the plan for the A11 fix. A13 was found on 2026-12-29 by the research for the A12 fix. A14 was found on 2026-12-30 by the security review of the plan for the M0 docs; the M0 mapping had listed its two halves as a minor gap.

- **B (platform):**
  - B1: wrong `bootstrap` hint
  - B2: `ready` does not mean Synced/Healthy
  - B3: `status --watch` exits on `pending`
  - B4: Gitea Postgres switch orphans the day-0 data
  - B5: Spegel paths on k0s
  - B7: AdGuard can take the Envoy VIP
  - B8: simple-exposure names point at the node, not the gateway
  - B10: no OIDC CA option, and `booty.env` is clobbered
  - B11: `--enable-pxe` does nothing
  - B12: `up`/`join` install under `/usr/local`, which a read-only `/usr` lacks, and `join` spends the token before finding out
  - B13: node health needs `awk`, so `failedUnits` is always empty without it
  - B14: Argo CD v2.14.2 cannot diff Deployments on Kubernetes 1.35+ (`.status.terminatingReplicas` is not in its schema), so Applications stay Sync Unknown (fixed on #104: Argo CD v3.6.7)
  - B15: the monitoring AlertmanagerConfig renders `spec.route.routes: null` when no receiver is enabled, which the CRD rejects; Booty commits it on the first settings change, promote or receiver change after bootstrap, and the monitoring Application stays OutOfSync from then on
  - B16: the velero node-agent DaemonSet crash-loops (unexpected directory structure for host-pods volume), so the velero Application stays Progressing
  - B17: the kured-uncordon CronJob runs `/bin/sh` in `registry.k8s.io/kubectl:v1.32.3`, which has no shell, so every run fails
  - B18: on k0s the critical alerts KubeSchedulerDown and KubeControllerManagerDown fire permanently
  - B19: kured never reboots a node under Prometheus monitoring: with no `--alert-filter-regexp` every firing alert blocks it, and Watchdog always fires
  - B20: the descheduler's DefaultEvictor `namespaceFilter` is not a v0.37.0 field, and v0.37.0 decodes each plugin's args strictly (`pkg/api/v1alpha2/conversion.go:40`, `EnableStrict`), so every run of the descheduler CronJob fails (BackoffLimitExceeded)
  - B21: CronJobFailedNoRecovery never fires for a CronJob that never succeeded
  - B22: Velero's file-system backup skips the data of local-path volumes: local-path v0.0.35 makes hostPath PVs unless the class asks for local ones, and Velero skips every hostPath PV
  - B23: Spegel is Ready only with a peer on another node, so on a one-node solo platform it restarts every 180 s and its Application stays Progressing
  - B24: k0s's containerd reads no `hosts.toml`: containerd 2.3 pulls through its transfer service, which takes the default `config_path` list as one directory, so Spegel and the lab's docker.io cache are never asked
  - B25: Velero's repository-maintenance pods and Booty's image-check scan pods have emptyDir volumes in namespaces the default Schedules back up, so a Backup that lists one while it runs fails on its volumes once the pod has finished, ends PartiallyFailed, and keeps the `velero` Application Degraded until it expires
  - B26: k0s hosts keep the kernel's 128 inotify instances per user, and k0s, containerd, the kubelet, the control plane and the pods that run as root share root's, about 140 on a controller+worker once the platform is up, so `inotify_init1` fails with `EMFILE` and systemd cannot start root's user manager (pre-existing for the k0s hosts whose Ignition Booty renders; `bootyctl up` and `join` hosts are new in #104)
- **Z (zfs):**
  - Z1: a keyfile dataset stays locked after reboot until a `dataset.unlock` job runs
  - Z2: no `booty.dev/zfs` label from `up`/`join`
  - Z3: agent image defaults to `:latest`
  - Z4: serial comes only from SMART
  - Z5: changing reclaimPolicy breaks the Argo sync
  - Z6: `--target` takes the object name
  - Z7: alert `for:` timing missing from the docs
  - Z8: the Argo CD owner is found only by `argocd.argoproj.io/instance`, which neither Argo CD v2.14.2 nor v3.6.7 writes (v3.6.7 tracks by the `argocd.argoproj.io/tracking-id` annotation)
  - Z9: the UI prints each vdev's `type`, not its `layout`, so every vdev reads `stripe`
  - Z10: the UI and `zfs list jobs` read `status.progress`, but the agent writes `progressPct`
  - Z11: the agent chroots into `/proc/1/root` without the host mount namespace, so snapshot browse and download answer 409, diff answers 500, and new datasets may stay unmounted
  - Z12: the confirm guard also covers dry-run jobs, against `docs/zfs.md:268` (docs)
  - Z13: no `smartctl` on Bluefin Server: SMART, self-tests, the SMR guard and serial/WWN are blind
  - Z14: the agent does not map a pool's `-part1` leaves back to their disks, so it plans a `zpool add` that the DeviceInPool guard blocks, and the pool stays `Blocked`
  - Z15: nothing imports a pool at boot, and the agent plans `zpool create` on an importable pool
  - Z16: the snapshot-controller runs without `--enable-distributed-snapshotting`, so the node-deployed csi-snapshotter never sees a VolumeSnapshotContent and no zfs-dataset or zfs-zvol VolumeSnapshot becomes ready
  - Z17: the ZFS UI's replication table reads `phase` and `lastSuccessfulSync`, but the CRD's fields are `state` and `lastSyncTime`
- **A (auth):**
  - A1: watchdog gets 401 under OIDC
  - A2: logout sends GET
  - A3: comma-separated role env vars
  - A4: GET denials are not audited
  - A5: role `none` sees operator buttons
  - A6: Dex connector types
  - A7: OIDC flags missing from the docs
  - A9: an operator can set the Dex identity fields (`addons.dex` admin email and password hash, connector, client and connector secrets) through `POST /platform/config` and so log in as an admin
  - A10: with `--oidcIssuer`, `POST /register` below the operator role, even without a login, could add a new MAC as `role: control-plane`, and under `--controlPlane=managed` the boot endpoints then served that control-plane host's Ignition, with the cluster CA key and the bootstrap tokens, to anyone who knew the MAC; such a request could also set a new host's `ignitionFile`
  - A11: with `--oidcIssuer`, `GET /platform/status`, which needs only the viewer role, returned the whole platform state, as did the replies of `/platform/config`, `/platform/bootstrap` and `/platform/promote` to an operator, so a viewer or an operator could read every value of the bundled Dex connector's `config`, such as an LDAP connector's `bindPW` (the connector's `clientSecret` was never in it)
  - A12: with `--oidcIssuer`, the same four routes also returned the bundled Dex's static user below the admin role, so a viewer or an operator could read its email (`addons.dex.adminEmail`) and the bcrypt hash of its password (`addons.dex.adminPasswordHash`)
  - A13: with `--oidcIssuer`, `GET /config`, which needs only the viewer role, listed the values of `authAdmins`, `authOperators` and `authViewers`, so a viewer or an operator could read every group and user (`user:<name>`) named in them, the admin logins included, such as the bundled Dex's static user in the setup docs/auth.md shows (`/auth/settings`, which serves the same mapping, needs the admin role)
  - A14: the deny list that keeps `/data/`, TFTP, the template editor and Ignition template paths away from the hardware map, the pin file, temp files and the `registry/`, `cluster/`, `platform/`, `auth/`, `bin/`, `libexec/` and `local-path/` trees compared names byte for byte, so on a data directory whose filesystem ignores letter case or normalizes names, a name that differed only in letter case or form reached the denied file, and `/data/` and TFTP served it without a login; on any filesystem, so did a path through a symbolic link in the data directory that leads to a denied file (also in the `/data/` and template editor of v1.0.0 to v1.1.1, and in v1.1.1's TFTP)
- **F (fleet):**
  - F1: checklist approves before the fleet exists
  - F2: no pause API; suspension comes from batch thresholds
  - F3: rendered drift compares server-side specs
  - F4: TPM attestation is not shown
  - F5: `--image-public-key` missing, and image flags replace the whole policy
  - F6: scan pods cannot use private registries (follow-up)
  - F8: CLI has no override flags for rollback/resume
  - F10: install bundle is single-use and lives 15 min
  - F11: telemetry prerequisites on the device are undocumented
  - F12: an image-check override is ignored while the check is running or has errored, so the apply gets 409 forever
  - F13: Argo CD runs the flightctl chart's Helm hooks on the first sync too, and the PreSync migration dry run waits for Secret `flightctl-ca-bundle`, which only a PostSync hook makes, so the first sync never ends
  - F14: Booty leaves the flightctl chart's `db.builtin.fsGroup` empty, so PostgreSQL cannot create its data directory on a zfs-dataset volume
  - F15: `fleet enrollments deny` sends an approval with `approved: false`, which Flight Control 1.4.1 ignores, so the request stays Pending
  - F16: Booty's Flight Control service identity may not resume or decommission devices (403)
  - F17: a `--notty` console session gets no command, so the agent's `sudo` prints its usage and exits 1
  - F18: the fleet-telemetry collector crash-loops: collector-contrib 0.166.0 refuses Booty's `resource_to_telemetry_conversion` while a feature gate is on
  - F19: Flight Control rejects the collector certificate request Booty puts in the fleet template (400), and the request is not in the agent's certs.d schema either
  - F20: devices send telemetry to `telemetry.<fleet domain>:4317`, but the Gateway serves that host only on port 443
  - F21: nothing restarts the telemetry gateway when its ConfigMap changes, so it drops what devices send
  - F22: `platform fleet --disable` leaves the flightctl Application stuck deleting: Booty deletes the Application and its `$values` file in one commit, and Argo CD re-renders the sources to run the chart's post-delete hook
  - F23: a flightctl chart upgrade cannot change the migration Job, a fixed-name Sync resource with an immutable pod template, so new code may start on the old schema (unverified; follow-up)
- **P (provisioning):**
  - P1: `doInstallClearOn=ignition` trade-off (accepted as designed: step 4 of "How a host boots" in `docs/booting.md` documents it)
  - P2: install-to-disk carries nothing over (pre-existing)
  - P3: no way to disable TFTP
  - P4: ProxyDHCP next to dnsmasq on the same host
  - P5: the autopilot SSH actuator logs in as `core`, so the installed disk must keep `core` (pre-existing; fixed with P2 in M2)
  - P6: the install boot's own `/booted` marks the host installed early, and the "install complete" log fires on every `/booted` (pre-existing)
  - P7: `BOOTY_SSHAUTHORIZEDKEYS` is split on whitespace, so one key becomes three entries (pre-existing)
  - P8: `recordInstallServed` stamps a Bluefin `doInstall` host that has no install disk, so under `--doInstallClearOn=next-boot` or `booted` a netboot at least `--installMinDuration` later marks it installed, gets 404 and strands it (pre-existing)
  - P9: with P6 fixed, `--doInstallClearOn=next-boot` and `booted` count a Bluefin install as done only at the first netboot at least `--installMinDuration` after the install boot, so an install that reboots sooner (28-41 s in the lab, against the lab's then 1m) is served again on every boot (pre-existing without the booted builtin; exposed by P6)
- **S (shadow and infra):**
  - S1: `notify.token` is created when the platform is off, which makes a rollback unsafe
  - S2: notify-token Secret loop runs when the platform is off
  - S3: v1.1.0 serves any data-dir file over TFTP and `/data/` (fixed on #104, and M0b backports the fix to v1.1.1; permanent in the released v1.1.0, so `shadow/rollback-v110-denies` stays xfail)
  - S4: e2e temp-dir leak
  - S5: `live` and `zfsintegration` tags are not vetted or linted
  - S7: local-path PV data is under the served data dir
  - S8: an absolute `--hardwareMap` path escapes the deny list, so `/data/` and TFTP serve the hardware map (also in v1.1.0's `/data/`)
  - S9: the startup `*.tmp` sweep walks the whole data dir, so it deletes `*.tmp` files inside local-path volumes

Refuted or by design, so no action: B6 (k0s v1.36.4's applier skips an unchanged manifest and patches from its last-applied copy, so it does not fight Booty's coredns addon; the addon owns the Corefile in `kube-system/coredns`, turning the addon off leaves Booty's Corefile in place, and `phase1/coredns-addon` stays as a guard for k0s upgrades), B9 (a non-zero exit on a sync warning is intended), A8 (`/register` creates new worker MACs anonymously by design; a control-plane host or an `ignitionFile` without a login was A10), F9 (409 during a running scan), S6 (v1.1.0's flags stay compatible with #104), C11 (ProxyDHCP does not tell PXE clients a non-standard TFTP port: DHCP has no option for one, `docs/booting.md` documents the limit, and the lab's port 16969 deliberately falls through to HTTP boot).
