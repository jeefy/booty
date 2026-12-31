# Booty

A simple iPXE server for booting Flatcar-Linux, Fedora CoreOS (including [Universal Blue](https://universal-blue.org) images) and [Bluefin Server](https://github.com/projectbluefin/server) on BIOS and x86-64 UEFI machines.

## Features

* iPXE boot (BIOS and x86-64 UEFI) into the latest Flatcar-Linux or CoreOS, and UEFI HTTP Boot of Bluefin Server's signed netboot UKI (diskless, or installed to disk)
* MAC address based hostnames
* Automatic conversion of Butane YAML to Ignition JSON
  * Variable injection in Butane/Ignition
* JSON "Hardware Database" (Containing boot-time config data)
* Automatic updates retrieved from Flatcar-Linux, CoreOS and the Bluefin Server releases
* Automatic drain/reboot of nodes (in conjunction with [Kured](https://github.com/weaveworks/kured))
* Web UI to add/edit/remove hosts
* Configuration view (`/config`: every effective setting with its source, secrets redacted) and a Butane template editor with Butane validation, read-only aware for GitOps/ConfigMap mounts (see [Configuration view and editor](docs/configuration.md#configuration-view-and-editor))
* Builtin Ignition fragment (hostname, SSH keys, update timer, install-complete callback, health report) merged into every host's config -- your Butane only carries what is specific to your fleet
* Fleet status: every host reports what it is running and whether a reboot is pending (`/update-check`, `/info`), and what it looks like after boot (`/health`: failed units, journal errors, hardware)
* Autopilot: `--autopilot=guard` gates every reboot into a new release (kernel/Ignition fetched, OS up, no failed units, node Ready with its workloads healthy within 15 min), retries once, rolls the host back to `lastGood` and holds the fleet there when the release is at fault; `full` adds the Bluefin canary-serial rollout, TIMEOUT/retry, quarantine and skip-to-next. With `--autopilotSoak`/`--autopilotCooldown` the rollouts are paced: `canary: true` hosts still follow every release, and the rest of the fleet moves in waves, one per cooldown, onto releases that soaked healthy on a canary. Reboots go through kured, SSH or the Kubernetes API (see [Autopilot](docs/autopilot.md#autopilot))
* `--profile=kubeadm-worker`: the whole Kubernetes worker setup (CNI, kubeadm/kubelet/kubectl/crictl, kubelet units, `kubeadm join` on every boot) as a versioned, embedded Ignition fragment
* `--kubeadmJoin=auto`: a fresh, one-hour kubeadm bootstrap token per boot, minted through the Kubernetes API -- no long-lived token on the boot network
* `--controlPlane=managed`: Booty generates the cluster CA and renders a whole kubeadm control plane (persistent state on `--controlPlaneDisk`, CNI installed from it) so a cluster boots from bare metal with nothing but Booty (see [Cluster bootstrap](docs/cluster.md#cluster-bootstrap))
* `--clusterDistribution=k0s`: the same with k0s -- a controller and workers on Flatcar, Fedora CoreOS **and Bluefin Server**, which gets `k0s` as its opt-in sysext and its role through its node Ignition; workers get a one-hour join token per boot, minted like the kubeadm ones (see [Managed k0s](docs/cluster.md#managed-k0s))
* Unrecognized MAC addresses go into the brig (boot loop till the MAC is registered), or are registered automatically with `--autoRegister` (see [Auto-registration](docs/booting.md#auto-registration))
* `booty init` scaffolds a data directory with a commented starter Butane template and prints the DHCP settings
* Support for different operating systems and ignition files per machine
* Bluefin Server: diskless boots over UEFI HTTP Boot with a per-host Ignition config (hostname, a `core` user with SSH keys and sudo, a persistent `/var` disk, opt-in zfs/kubestellar/k0s/NVIDIA sysexts), optional unattended install to disk, releases from GitHub or an OCI artifact with optional signature checking (see [Bluefin Server](docs/bluefin.md#bluefin-server))
* **EXPERIMENTAL**: Support for per-ostree images per machine (in conjunction with [ignition rebase scripts](examples/bazzite.but)); the host rebases straight from its registry, Booty only hands the reference to the template
* When "Install" is set to Y, it auto-flips to N once the host fetches its Ignition config (i.e. the installer has started)
* A **Storage** page and `GET /storage`: what the data directory holds per OS and release, why each release is kept, and how to free space (see [Storage](docs/storage.md#storage))
* Self-contained binary: the iPXE bootloaders (`undionly.kpxe`, `ipxe.efi`, `snponly.efi`) and the Web UI are embedded, so it starts without network access
* `--secureBoot`: UEFI HTTP Boot for machines with Secure Boot enabled -- a Microsoft-signed iPXE shim handed out over ProxyDHCP, the signed artefacts synced and pinned, the Flatcar Secure Boot CA extracted for enrolment (see [Secure Boot](docs/secure-boot.md#secure-boot-uefi-http-boot))
* **Homelab Platform (`--platform=solo|fleet` + `bootyctl`)**: OS-agnostic single-node homelab bootstrap (`bootyctl up` → k0s + Cilium + local-path storage + `booty.service`) with Day-0 GitOps (`bootyctl platform bootstrap` → Argo CD, Gitea, Envoy Gateway, cert-manager, Renovate + `pr-gate`/`deploy-watchdog`, Kured, Descheduler, Spegel (fleet mode), CoreDNS, AdGuard Home, optional Velero S3/B2/GCS/Azure backups, optional democratic-csi ZFS storage with VolumeSnapshots), curated + Artifact Hub + custom Helm catalog (`bootyctl app`, `/ui/apps`), multi-channel alerting (`Discord`, `Slack`, `ntfy`, `Pushover`, `Email`, `Webhook` with built-in lite monitor or optional Prometheus/Alertmanager stack, `/ui/alerts`), and a one-way, irreversible `solo → fleet` promotion (`bootyctl fleet promote` + `bootyctl join`) to scale across additional Linux hosts
* `/healthz` for liveness/readiness probes; graceful shutdown on SIGTERM

## Quick start

```
booty init ./data          # writes data/config/ignition.yaml (commented starter Butane) and data/hardware.json
booty --dataDir ./data     # --serverIP is autodetected; pass it explicitly behind a VIP/NAT
```

`booty init [dir]` (default: `--dataDir`, `BOOTY_DATADIR` or `./data`) never overwrites existing files -- rerunning it prints `exists, skipped` -- and ends with the DHCP settings for your network (`next-server`, `filename undionly.kpxe` / `ipxe.efi`), the run command and the UI URL. The starter template is valid on its own: hostname, SSH keys, the update timer and the booted callback come from the [builtin fragment](docs/ignition.md#composition), so edit it only for what is specific to your fleet.

### Homelab Platform (Solo -> Fleet)

Turn any fresh Linux machine (Ubuntu, Debian, Fedora, Arch, etc.) into a GitOps-managed homelab, then scale out when you add more machines:

```bash
# 1. Bring up a single-node k0s + Cilium + Booty homelab on this Linux host
sudo bootyctl up

# 2. Bootstrap Day-0 GitOps (Gitea, Argo CD, Envoy Gateway, cert-manager, Renovate, Kured, Descheduler, CoreDNS, AdGuard)
bootyctl platform bootstrap --watch       # re-attach later: bootyctl platform status --watch

# 3. Install apps from the curated catalog, Artifact Hub, or any Helm repo
bootyctl app catalog
bootyctl app install jellyfin --expose
bootyctl app search immich

# 4. Route alerts (Discord, Slack, ntfy, Pushover, Email, Webhook)
bootyctl alert add --type discord --name homelab --webhook "https://discord.com/api/webhooks/..."
bootyctl alert test

# 5. Optional: configure backups (Velero), DNS rewrites (CoreDNS/AdGuard), or addons
export BOOTY_BACKUP_ACCESS_KEY=... BOOTY_BACKUP_SECRET_KEY=...   # kept out of shell history
bootyctl platform backups --enable --provider s3 --bucket homelab-backups --endpoint https://s3.example.com
bootyctl platform dns --rewrite nas.home.lan=192.168.50.5   # replaces the rewrite list
bootyctl platform storage --enable --parent-dataset tank/k8s --default-class dataset   # democratic-csi ZFS PVs (docs/zfs.md)
bootyctl platform addons
bootyctl zfs list pools   # ZFS API/UI (/ui/zfs, docs/zfs.md); --target takes a NAME from this list
bootyctl zfs job create pool.scrub --target ZFSPool/<node>-tank --confirm tank

# 6. Scale from Solo -> Fleet (one-way; warns before promoting) and join more Linux nodes.
#    Promote also deploys Spegel, the peer-to-peer image mirror. It needs a peer,
#    so until the first node joins, its Argo CD app stays Progressing and its pod
#    restarts (PodCrashLoopBackOff alerts, or PodCrashLooping under
#    --monitoring prometheus). A fleet back at one node does the same.
#    To stop the restarts and alerts on a fleet that stays at one node: if the
#    gone node's Node object still exists, run kubectl delete node <gone node>
#    first. Then run bootyctl platform spegel --disable. Once the next join
#    has completed and the old spegel Application is gone, run
#    bootyctl platform spegel --enable.
bootyctl fleet promote --endpoint 192.168.50.10 --yes
bootyctl fleet token
# On another Linux host:
sudo bootyctl join http://192.168.50.10:8080 --token <enrollment-token>
```

**Backups of local-path volumes.** The `local-path` StorageClass makes `local` PersistentVolumes, which Velero's file-system backup reads. Earlier builds made `hostPath` volumes, which Velero skips: their Backup completes but holds none of their data. A new install gets the new class. On an install made before, upgrading Booty does not change the class: run `kubectl annotate storageclass local-path defaultVolumeType=local --overwrite` once (`bootyctl platform bootstrap` applies it too). Only claims made after that get `local` volumes; a volume keeps the type it was made with. List the volumes with `kubectl get pv -o custom-columns=NAME:.metadata.name,SC:.spec.storageClassName,NAMESPACE:.spec.claimRef.namespace,CLAIM:.spec.claimRef.name,PATH:.spec.hostPath.path`: a `local-path` volume with a PATH is a `hostPath` one.

`local` volumes cost something too. The kubelet changes the group and mode of every file on a `local` volume each time a pod with an `fsGroup` mounts it, so such pods start more slowly when their volume holds many files: Prometheus, for one, has `fsGroup: 2000` and 15 days of TSDB, which its claim sizes at 20Gi (local-path does not enforce the size). Backups grow by the volumes' data. Velero copies the files of a running database, such as Gitea's, so its copy is crash-consistent at best.

To convert a `hostPath` volume in place:

1. Set the PV's reclaim policy to `Retain`, so that no step below deletes its data: `kubectl patch pv <pv> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'`. Then save the PV and its claim, before anything stops: `kubectl get pv <pv> -o yaml > pv.yaml` and `kubectl get pvc <claim> -n <namespace> -o yaml > pvc.yaml`. A StatefulSet with `persistentVolumeClaimRetentionPolicy.whenScaled: Delete` deletes the claim when it scales down. Then stop what uses its claim. If Argo CD deploys it, first turn off automated sync of `homelab-apps` and of the app, or self-heal undoes the steps below. Scale a Deployment or StatefulSet to 0 replicas, set a Prometheus resource's `spec.replicas` to 0, or hibernate a CloudNativePG cluster with `kubectl annotate clusters.postgresql.cnpg.io <name> -n <namespace> cnpg.io/hibernation=on`. Wait until no pod mounts the claim.
2. Delete the claim, if it is still there, then the PV. The PV's `Retain` policy keeps the data on the node.
3. In `pv.yaml`, rename `hostPath:` to `local:`, keep its `path` and delete its `type` (a `local` volume has none). Keep `spec.nodeAffinity`: a `local` volume needs it, and it pins the volume to the node that holds the data. Delete `metadata.uid`, `metadata.resourceVersion`, `metadata.creationTimestamp`, `status`, `spec.claimRef.uid`, `spec.claimRef.resourceVersion` and, if it is there, the `pv.kubernetes.io/bound-by-controller` annotation. The `claimRef` then reserves the PV for the new claim by its namespace and name; with the old claim's `uid` left in, Kubernetes would release the PV instead. Keep `persistentVolumeReclaimPolicy: Retain` and the other annotations, and create the PV with `kubectl create -f pv.yaml`.
4. In `pvc.yaml`, delete `metadata.uid`, `metadata.resourceVersion`, `metadata.creationTimestamp`, `status`, and the annotations `pv.kubernetes.io/bind-completed` and `pv.kubernetes.io/bound-by-controller`: with them, Kubernetes treats the new claim as already bound and marks it `Lost`. Keep `spec.volumeName` and every other label and annotation: `spec.volumeName` binds the claim to the PV, and an operator such as CloudNativePG finds its claim by its labels and annotations. Create the claim with `kubectl create -f pvc.yaml`, and wait until `kubectl get pvc <claim> -n <namespace>` shows `Bound`.
5. Start the workload again (for CloudNativePG, the same `kubectl annotate` with `cnpg.io/hibernation=off --overwrite`), and turn sync back on. Once it runs with its data, set the PV's reclaim policy back to `Delete`, as the class gives every `local-path` volume: `kubectl patch pv <pv> -p '{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}'`.

Or copy the data into a new claim, made after the class change, with a pod on the same node.

**Install paths.** `bootyctl up` and `bootyctl join` install k0s into `/usr/local/bin`, and `join` also installs the node-health script into `/usr/local/lib/booty`. On hosts where `/usr/local` is read-only, such as Bluefin Server and Flatcar, they use `/var/lib/booty/bin` and `/var/lib/booty/libexec` instead, and print the layout they picked (`Install layout: ...`). Fedora CoreOS and other ostree hosts, whose `/usr/local` links to the writable `/var/usrlocal`, keep the `/usr/local` paths. On a host with a read-only `/usr/local`, put `booty` and `bootyctl` in `/var/lib/booty/bin` too; that directory is not on `sudo`'s `PATH`, so run `bootyctl` by its full path there, while `/fleet/join.sh` finds it on its own. `--k0s-bin` overrides the k0s path for both commands, and `--booty-bin` the `booty` path for `up`. With SELinux enforcing, systemd cannot run binaries from `/var/lib`, so preflight refuses those paths; pass a `bin_t` location such as `/usr/local/bin`. Run as root, both commands check that every destination is writable before changing anything, so `join` stops before it spends its enrollment token on a host that cannot take the install.

**Re-running `up`.** `bootyctl up` writes Booty's settings to `/etc/booty/booty.env`. A re-run merges into that file: it keeps the lines it does not manage, such as the OIDC settings of [docs/auth.md](docs/auth.md), and the values of its own keys unless you pass their flags (`--endpoint`, `--http-port`, `--data-dir`, `--cni`, `--k0s-version`).

For full end-to-end verification, run `make test-e2e` (isolated binary E2E suite) or `hack/e2e-cluster.sh` (live `kind` cluster smoke test).

### Container

```
docker run --rm -it \
  --network=host \
  --cap-drop ALL --cap-add NET_BIND_SERVICE --cap-add NET_RAW \
  -v $PWD/data:/data/ \
  ghcr.io/jeefy/booty:v1.1.1 \
  --serverIP=192.168.1.10
```

The image runs as **nonroot** (uid 65532; applies to `:main` and v1.1.0 and later) with the `NET_BIND_SERVICE` and `NET_RAW` file capabilities on the binary, so the two `--cap-add` flags are required to keep them in the bounding set, and the `/data` volume must be writable by uid 65532 (`chown -R 65532:65532 data`, or `fsGroup: 65532` plus `runAsUser: 65532` on Kubernetes). This also applies to **Podman**: its default capability set lacks `NET_RAW`, and with the setcap `+ep` binary exec fails with `EPERM` unless `NET_RAW` is in the bounding set, so Podman users must pass `--cap-add NET_RAW --cap-add NET_BIND_SERVICE` just like the docker example above. See [Trust model and capabilities](docs/trust-model.md#running-as-root--capabilities).

### Kubernetes

[Example deployment](examples/k8s.yaml): Booty in `kube-system` on the control-plane node with `hostNetwork`, `--profile=kubeadm-worker --kubeadmJoin=auto`, the ServiceAccount and Roles the token minting needs, a ConfigMap with the site-only Butane, a Secret with the SSH keys mounted for `--sshAuthorizedKeysFile`, `/healthz` probes, `runAsNonRoot` with `NET_BIND_SERVICE`+`NET_RAW` only, and two MetalLB Services sharing one VIP. Set `--serverIP` to the address booting machines actually reach.

More runbooks: [Examples and development](docs/development.md#examples).

### Releases

Container tags: `ghcr.io/jeefy/booty:vX.Y.Z` tags are built by CI from the
tagged commit with SLSA provenance and a keyless cosign signature. Verify a
release with:

```
# Signature: made by this repository's release workflow.
cosign verify \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity-regexp='^https://github\.com/jeefy/booty/\.github/workflows/docker-publish\.yml@refs/tags/v' \
  ghcr.io/jeefy/booty@<digest>

# SLSA provenance: made by the slsa-github-generator reusable workflow.
COSIGN_EXPERIMENTAL=1 cosign verify-attestation --new-bundle-format=false \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity-regexp='^https://github\.com/slsa-framework/slsa-github-generator/\.github/workflows/generator_container_slsa3\.yml@refs/tags/v' \
  --type slsaprovenance ghcr.io/jeefy/booty@<digest>
```

Each tag also has a `<tag>-zfs-agent` image (the ZFS agent with
smartmontools), signed and attested the same way; verify it with the same
commands and its own digest.

The `:main` tag tracks the default branch. Release-candidate tags
(`-rc.N`) do **not** move `:latest`. Base images are pinned by digest.
Each semver tag also attaches cross-compiled standalone binaries
(`booty-linux-{amd64,arm64}`, `bootyctl-linux-{amd64,arm64}`,
`bootyctl-darwin-{amd64,arm64}`) and `SHA256SUMS.txt` to the GitHub Release.
Notable changes between releases are listed in [CHANGELOG.md](CHANGELOG.md);
release notes with upgrade steps live under `docs/releases/`
([v1.0.0](docs/releases/v1.0.0.md), [v1.1.0](docs/releases/v1.1.0.md),
[v1.1.1](docs/releases/v1.1.1.md)).

## Flags

Every flag can be set on the command line or through the environment as `BOOTY_<FLAGNAME>` (upper-cased, e.g. `BOOTY_SERVERIP=192.168.1.10`, `BOOTY_PROFILE=kubeadm-worker`). The full reference -- the complete `--help` output, startup validation rules and the endpoint-override flags (`--githubAPIURL`, `--fedoraMirrorURL`, ...) -- is in [docs/configuration.md](docs/configuration.md). The settings you will touch first:

| Flag | Default | What it is |
|---|---|---|
| `--dataDir` | `/data` | Directory to store stateful data |
| `--serverIP` | autodetected | IP address clients connect to; set explicitly behind a VIP/NAT |
| `--serverHttpPort` | `--httpPort` | HTTP port clients use when it differs from the listen port |
| `--httpPort` | `8080` | Port of the HTTP server |
| `--tftpPort` | `69` | UDP port of the TFTP server |
| `--flatcarChannel` / `--coreOSChannel` | `stable` | Release channel to track, or `none` to disable the OS |
| `--flatcarVersion` / `--bluefinVersion` | newest | Pin one release instead of tracking the channel |
| `--autoRegister` | off | Register unknown MACs on first boot as this OS |
| `--profile` | none | `kubeadm-worker` appends the Kubernetes worker setup |
| `--kubeadmJoin` | `static` | `auto` mints a one-hour bootstrap token per boot |
| `--controlPlane` | `external` | `managed` makes Booty render the control plane itself |
| `--clusterDistribution` | `kubeadm` | `kubeadm` or `k0s` |
| `--autopilot` | `off` | `guard` gates upgrades, `full` adds the serial Bluefin rollout |
| `--platform` | `off` | `solo` or `fleet` homelab platform mode (one-way `solo -> fleet`) |
| `--proxyDHCP` | off | Answer PXE clients alongside the existing DHCP server |
| `--secureBoot` | off | Answer UEFI HTTP Boot clients with the signed iPXE shim |
| `--oidcIssuer` / `--auth` | none | Require OIDC login for the API and UI ([docs/auth.md](docs/auth.md)) |

`--serverIP` is the address booting machines use to reach Booty. When left empty it is autodetected at startup from the default route (logged as `serverIP autodetected`). Set it explicitly whenever that address is not what clients should use -- behind a MetalLB/keepalived VIP, a NAT or a hostPort mapping the node IP is the wrong answer. `--serverHttpPort` only matters when clients reach Booty on a different port than it listens on (port mapping); it defaults to `--httpPort`, and `:80` is omitted from generated URLs.

## Documentation

* [Booting: DHCP, iPXE and ProxyDHCP](docs/booting.md) -- bootloaders, the boot sequence, auto-registration, zero-touch ProxyDHCP
* [Ignition: composition, profiles and join tokens](docs/ignition.md) -- the builtin fragment, the kubeadm worker profile, per-boot tokens
* [Cluster bootstrap (kubeadm and k0s)](docs/cluster.md) -- managed and external control planes, disks, CNI, cluster status
* [Fleet status and autopilot](docs/autopilot.md) -- update checks, health gates, rollouts, soak/cooldown, actuators, reports
* [Bluefin Server](docs/bluefin.md) -- releases, boot paths, per-host Ignition, kubeadm joins, NVIDIA, installing to disk
* [Secure Boot (UEFI HTTP Boot)](docs/secure-boot.md) -- the signed iPXE shim, trusted CAs, enrolment, artefacts
* [Storage](docs/storage.md) -- release layout, retention and pruning, the Storage page
* [Power](docs/power.md) -- power tracking, Wake-on-LAN, reboot and shutdown
* [Configuration](docs/configuration.md) -- full flag/environment reference and the config view and editor
* [Authentication and roles](docs/auth.md) -- OIDC login, viewer/operator/admin, audit log, `bootyctl login`, bundled Dex
* [Trust model and capabilities](docs/trust-model.md) -- what stays unauthenticated (boot endpoints); the capabilities the server needs
* [Examples and development](docs/development.md) -- example configs, building, testing, CI
* [Homelab lab](docs/lab.md) -- the VM lab that runs the verification checklist, its report and expected failures

## Additional thoughts

**Why?**

I like treating (most of) my machines like cattle. This is an easier and more lightweight way to tackle network booting and patch management.

**Can you make it do X?**

Feature requests / optimizations / PRs are welcome! Feel free to ping me [@jeefy](https://twitter.com/jeefy) on Twitter.
