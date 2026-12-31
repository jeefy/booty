# Changelog

All notable changes to this project are documented in this file. The format is
based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Added

- **`--tftp=false` starts no TFTP server**, for networks that boot over UEFI
  HTTP Boot only or use another TFTP server (default `true`). With
  `--proxyDHCP`, PXE clients are still told to fetch their bootloader over
  TFTP from `--serverIP`, so Booty logs a warning at startup. See
  [Without TFTP](docs/booting.md#booting-dhcp-and-the-ipxe-bootloaders)
  (#167).

### Changed

- **`bin/` and `libexec/` in the data directory are no longer served** over
  `/data/` or TFTP. On hosts where `/usr/local` is read-only, such as Bluefin
  Server and Flatcar, `bootyctl up` and `bootyctl join` install k0s and the
  node-health script there, and `bootyctl up` expects the `booty` binary
  there. Fedora CoreOS and other ostree hosts, whose `/usr/local` links to the
  writable `/var/usrlocal`, keep the `/usr/local` paths.
- **`local-path/` in the data directory is no longer served** over `/data/`
  or TFTP, and the template editor no longer opens files in it. Homelab
  hosts set up with `bootyctl up` kept their local-path PersistentVolumes
  in `/var/lib/booty/local-path`, inside the default data directory, so
  anyone who could reach Booty and knew a volume's path could read its
  files, and the template editor could overwrite its `.yaml`, `.yml` and
  `.bu` files (#164).
- **New homelab hosts keep local-path volumes in
  `/var/lib/booty-local-path`**, next to the data directory instead of in
  it. On an existing host, the next `bootyctl up` or
  `bootyctl platform bootstrap` points the provisioner there, and new
  claims get their volumes there from then on. Volumes that already exist
  stay in `/var/lib/booty/local-path` and keep working: the provisioner
  keeps each volume's own path and deletes it there, and Booty no longer
  serves that directory. Nothing needs to move. To move a volume anyway,
  copy its data into a new claim with a pod on the same node, as
  "Backups of local-path volumes" in the
  [README](README.md#homelab-platform-solo---fleet) describes; a Velero
  backup of a volume made as `hostPath` holds none of its data.
- **The startup temp-file sweep skips `local-path/`.** When Booty starts, it
  deletes `*.tmp` files older than five minutes from its data directory.
  It no longer enters `local-path/`, so the `*.tmp` files of applications
  whose volumes live there are left alone (#165).
- **The ZFS agent reads SMART data with its own `smartctl`** (#121). The
  agent DaemonSet runs the `<tag>-zfs-agent` image, which adds smartmontools,
  and mounts the host's `/dev`, so SMART health, self-tests and the SMR guard
  work on hosts without smartctl, such as Bluefin Server. `zpool` and `zfs`
  still run on the host. A registry mirror of the Booty image must carry the
  `-zfs-agent` tags as well. With the floating `:latest` image, an untagged
  one, or a Booty image pinned by digest, the agent runs the Booty image and
  uses the host smartctl. A `--booty-image` that names a self-built tag needs
  its `-zfs-agent` sibling (`make image-zfs-agent`).
- **ProxyDHCP binds UDP 67 to `255.255.255.255`** when `--proxyDHCPRelay` is
  off and `--proxyDHCPListen` is empty or an interface name (still bound to
  that interface). The socket receives only broadcasts, so a DHCP server on
  the same host, such as dnsmasq, keeps the unicast renewals its clients send
  to port 67; before, Booty's socket took them. Relay mode and an IP
  `--proxyDHCPListen` bind as before. See
  [Zero-touch DHCP](docs/booting.md#zero-touch-dhcp-proxydhcp) for running
  Booty next to dnsmasq (#168).
- **`--k0sVersion` and `bootyctl up --k0s-version` must be v1.36 or later**
  (#185). Older k0s releases bundle containerd 1.7, which does not start
  with the drop-in that "k0s nodes read `/etc/containerd/certs.d`" under
  Fixed describes. Under `--clusterDistribution=k0s` Booty refuses to start
  with an older `--k0sVersion`, and `bootyctl up` refuses an older
  `--k0s-version`. Booty does not check the k0s of a pinned
  `--bluefinVersion`: pin one whose `k0s` sysext is v1.36 or later.
- **Clusters installed by an earlier build of the platform get changed
  defaults file by file.** Booty syncs the files it renders into its Gitea
  repo at `fleet promote` and on every platform settings change, and
  `bootyctl platform bootstrap` writes them again; upgrading Booty alone
  changes none of them. Each time, Booty updates a file until that file is
  edited in Git; from then on it leaves the file alone, and new Booty
  defaults for it no longer apply. Disabling an addon deletes its files,
  edited or not. After upgrading, compare any file you edited with what
  Booty renders now and carry the changes over by hand. The header comment
  of the rendered Dex, Flight Control, telemetry and Trivy files says so
  now; it used to claim that edits are overwritten.
- **Spegel works on k0s** (#113). On k0s clusters Spegel uses k0s's
  containerd socket (`/run/k0s/containerd.sock`) and content store
  (`/var/lib/k0s/containerd/io.containerd.content.v1.content`). Its mirrors
  also need the containerd drop-in that "k0s nodes read
  `/etc/containerd/certs.d`" under Fixed describes (#185). Existing clusters
  get the change with `spegel/values.yaml`.
- **Spegel deploys only in fleet mode** (#184). It needs a peer on another
  node, so `fleet promote` deploys it. Until the first node joins, its Argo
  CD app stays Progressing and its pod restarts (`PodCrashLoopBackOff`
  alerts, or `PodCrashLooping` under `--monitoring prometheus`). An existing
  solo install keeps the Spegel app until Booty next syncs its Gitea repo,
  at `fleet promote` or on a config or addon change: run
  `bootyctl platform spegel --enable` right after the upgrade. The chart's
  PostDelete cleanup then restores `/etc/containerd/certs.d`. If a node
  still has `/etc/containerd/certs.d/_backup` once the app is gone, delete
  the other entries of `certs.d`, move `_backup/*` back into `certs.d` and
  remove `_backup`. The empty `spegel` namespace may stay behind and can be
  deleted.
- **The velero node-agent works on k0s** (#115). Its pod and plugin
  volume paths are under k0s's kubelet directory (`/var/lib/k0s/kubelet`),
  so the node-agent stops crash-looping and the velero app becomes
  Healthy. Existing clusters get the change with `velero/values.yaml`.
- **Velero backs up local-path volumes** (#174). The `local-path`
  StorageClass now makes `local` PersistentVolumes, which Velero's
  file-system backup reads. It made `hostPath` volumes, which Velero skips,
  so their Backups held none of their data. Upgrading Booty does not change
  the class of an existing install: run `kubectl annotate storageclass
  local-path defaultVolumeType=local --overwrite` once, or
  `bootyctl platform bootstrap`, which applies it too. Only claims made
  after that get `local` volumes. "Backups of local-path volumes" in the
  [README](README.md#homelab-platform-solo---fleet) shows how to convert an
  existing volume and what `local` volumes cost.
- **Velero's maintenance pods and the image-check pods stay out of
  backups** (#188). Velero's repository-maintenance Job pods and Booty's
  image-check scan pods now carry `velero.io/exclude-from-backup=true`. A
  backup that listed one of them while it ran failed on its emptyDir
  volumes once the pod had finished, ended `PartiallyFailed`, and kept the
  `velero` Application Degraded until the backup expired. Existing
  clusters get the scan-pod label with the new Booty, and the
  maintenance-pod label when Booty renders `velero/values.yaml` again: at
  the next `bootyctl platform bootstrap` or platform settings change,
  unless that file was edited in Git (a merged Renovate bump of its Velero
  plugin image counts). Velero needs no restart. A backup that already
  ended `PartiallyFailed` this way stays until it expires, by default
  after 7 days for `daily-critical` and 14 days for `weekly`. To clear it
  sooner, list its PodVolumeBackups with their pods:

  ```
  kubectl -n velero get podvolumebackups -l velero.io/backup-name=<name> -o \
  custom-columns=NS:.spec.pod.namespace,POD:.spec.pod.name,PHASE:.status.phase
  ```

  If it has `Failed` rows and each is a `*-maintain-job-*` pod in namespace
  `velero` or a `booty-imagecheck-*` pod in `trivy`, run
  `velero backup delete <name> --confirm`, or, without the Velero CLI,
  `kubectl -n velero exec <pod> -c velero -- /velero backup delete <name>
  --confirm` in the server pod that `kubectl -n velero get pods -l
  name=velero` lists (`deploy/velero` can pick a node-agent pod, which has
  no `velero` container). Otherwise the backup has
  another problem; do not delete it for this one. The delete also removes
  the backup's data from object storage. `kubectl delete backup` does not
  help: Velero's backup sync brings the Backup back within about two
  minutes.
- **Control-plane monitoring is off on k0s** (#144). k0s runs the scheduler,
  the controller manager and etcd as host processes that `k0s controller`
  supervises, with no endpoint to scrape, so `KubeSchedulerDown` and
  `KubeControllerManagerDown` fired for good. On k0s the
  kube-prometheus-stack values now turn off `kubeScheduler`,
  `kubeControllerManager` and `kubeEtcd`, which drops their Services,
  ServiceMonitors and rules. kubeadm clusters keep them. Existing clusters
  get the change with `monitoring/values.yaml`.
- **The alert routes render no `routes: null`** (#133). On a cluster that
  committed the old `monitoring/alertmanager-config.yaml`, the monitoring
  app stays OutOfSync after the upgrade until Booty rewrites that file.
  Booty does that at `fleet promote`, when an alert receiver changes, and on
  any platform config change: `bootyctl platform spegel --enable`, for one,
  rewrites it at once.
- **kured reboots nodes under Prometheus monitoring** (#171). kured now
  ignores the alerts `Watchdog`, `InfoInhibitor` and `RebootRequired`;
  any other firing alert still blocks a reboot. Before, the always-firing
  `Watchdog` blocked every reboot, so after the upgrade kured reboots the
  nodes that wait for one in its next reboot window. Existing clusters get
  the change with `kured/kured.yaml`.
- **The descheduler runs** (#172). Its policy excluded velero's namespace
  with a field descheduler v0.37.0 rejects, so every run failed and
  nothing was evicted. After the upgrade the descheduler CronJob evicts
  pods by its policy, velero's excepted. Existing clusters get the change
  with `descheduler/values.yaml`.
- **`CronJobFailedNoRecovery` also fires for a CronJob that never
  succeeded** (#173), 15 minutes after its first scheduled run. After the
  upgrade it can fire for a CronJob that has failed since its first run,
  and for one whose first run takes longer than 15 minutes, until that run
  succeeds. Existing clusters get the rule with
  `monitoring/rules/gitops.yaml`.
- **The kured uncordon safety net is gone** (#143). Its CronJob's image
  has no shell, so every run failed, and kured uncordons the nodes it
  reboots itself. On the next sync Booty deletes
  `kured/uncordon-safety-net.yaml` from its Gitea repo, edited or not. The
  `uncordonSafetyNet` field of the platform config API,
  `bootyctl platform kured --uncordon-safety-net` and the `safety-net=`
  column of `bootyctl platform addons` are removed. The config API rejects
  unknown fields, so an older `bootyctl platform kured
  --uncordon-safety-net` gets HTTP 400.
- **The first MetalLB pool address is reserved for Envoy** (#153). The pool
  is now two IPAddressPools, `homelab-ingress` and `homelab-pool`, and an
  AdGuard IP on the first address is refused. On an existing install the
  metallb app re-syncs into the two pools, and Envoy may lose its address
  for a few seconds while that happens. If a Service other than Envoy's
  already holds the first pool address (`kubectl get svc -A -o wide`),
  re-pin AdGuard to another pool address with
  `bootyctl platform dns --adguard-ip`: MetalLB does not take an address
  back from a Service.
- **Simple exposure names point at the gateway on new installs** (#154). A
  new bootstrap uses `<first pool address>.nip.io` as its base domain. An
  existing simple-exposure install keeps its `<endpoint>.nip.io` names
  (recorded as `networking.simpleDomain` in `state.json`), so no host
  name, certificate or Dex issuer changes on upgrade. Changing the MetalLB
  pool after the first bootstrap does not rename hosts either: public
  nip.io then resolves the old names to the old address, while in-cluster
  DNS answers with the new one. Moving the names is not automated: stop
  Booty, set `networking.simpleDomain` in `state.json` to
  `<first pool address>.nip.io` (deleting the field is not enough, because
  Booty then records the endpoint's name again), start Booty and re-run
  `bootyctl platform bootstrap`.
- **`--gitea-db postgres` is refused before bootstrap too** (#157), because
  no SQLite to Postgres migration exists. A pending state already on
  postgres must be set back with
  `bootyctl platform config --gitea-db sqlite` before
  `bootyctl platform bootstrap`; Booty warns about it at startup.
- **`bootyctl fleet promote --enable-pxe` is removed** (#158). Netboot
  stays on `--proxyDHCP`.
- **`bootyctl up` and `bootyctl join` label ZFS nodes** (#112). Both take
  `--zfs`; without it they label the node `booty.dev/zfs=true`, which the
  ZFS agent's DaemonSet selects, when `/sys/module/zfs` or `/dev/zfs`
  exists, and print the decision on a `ZFS:` line. A re-run of `up`
  patches the Node: it adds the label, or with `--zfs=false` removes it. A
  re-run of `join` on a registered node changes no label; label it with
  `kubectl label node <name> booty.dev/zfs=true`.
- **The in-cluster Booty image follows the release** (#114). The Renovate
  jobs run `ghcr.io/jeefy/booty:<version>` of the running release, and the
  ZFS agent its `<version>-zfs-agent` image, unless `--booty-image` or
  `BOOTY_IMAGE` names one; development builds keep `:latest`. Installs that
  recorded no image move off `:latest` on the next sync.
  `bootyctl platform status` prints the image.
- **Changing the storage addon's `reclaimPolicy` or `defaultClass` recreates
  its StorageClasses** (#160). The classes carry `Force=true,Replace=true`
  and an explicit `is-default-class` of `"true"` or `"false"`, so any change
  to a class recreates it: a `reclaimPolicy` change recreates each class,
  and a `defaultClass` change each class whose value changed. Both
  democratic-csi Applications carry `compare-options: ServerSideDiff=false`,
  because Argo CD 3.6's server-side diff fails on the immutable
  `reclaimPolicy`: Argo CD diffs these two Applications client-side and
  still applies them server-side. The first sync after the upgrade recreates
  each class once; existing PVs keep the policy they were provisioned with.
  If that first sync is a `reclaimPolicy` change, an Application can show
  `Unknown` for a few minutes, until Argo CD refreshes it after
  `homelab-apps` has applied the annotation. See
  [docs/zfs.md](docs/zfs.md#democratic-csi-storage-addon).
- **The snapshot-controller runs with `--enable-distributed-snapshotting`**
  (#125), so VolumeSnapshots of `zfs-dataset` and `zfs-zvol` volumes become
  ready. Upgrading Booty does not change the flag on an existing cluster:
  Booty renders `snapshot-controller/values.yaml` again at the next platform
  settings change, `fleet promote` or `bootyctl platform bootstrap`, unless
  that file was edited in Git. VolumeSnapshotContents the old controller
  made need the step in
  [docs/zfs.md](docs/zfs.md#democratic-csi-storage-addon).
- **Booty's Flight Control identity is an org-admin** (#131), so it can
  resume and decommission devices and deny enrollment requests. Dex's
  client for Booty gets the `flightctl-org-admin` group the next time Booty
  writes `dex/values.yaml` to Gitea, unless that file was edited in Git:
  then add the group by hand
  ([docs/fleet.md](docs/fleet.md#authentication)).

### Fixed

- **`POST /booted` no longer marks a Bluefin host installed.** The live
  install boot runs `booty-booted.service` too, so its `POST /booted` marked
  the host `installed` and cleared `doInstall` before `systemd-sysinstall`
  had written the disk. A failed install then looked installed, and its next
  netboot got a 404. On Bluefin, `/booted` now leaves a pending install alone:
  it records `booted` and the IP, and `--doInstallClearOn` alone decides when
  the install is done. On a host without `doInstall` it also drops a leftover
  `installServedAt`, so setting `doInstall` again starts a new install instead
  of marking the host installed. "Host reported install complete" is logged
  only when the request cleared a pending `doInstall`; every other `/booted`
  logs "Host reported booted" (#146).
- **A Bluefin host with `doInstall` but no `installDisk` keeps netbooting.**
  Every UKI fetch stamped `installServedAt`, so under
  `--doInstallClearOn=next-boot` or `booted` the netboot
  `--installMinDuration` later marked the host `installed` and answered 404,
  although nothing was ever installed. Only a netboot that installs
  (`doInstall` with `installDisk`) is stamped now. A stamp an older Booty
  left on a host without `installDisk` is ignored, and the host's next UEFI
  netboot drops it (#170).
- **A Bluefin install no longer has to outlast `--installMinDuration`.**
  Under `--doInstallClearOn=next-boot` and `booted`, an install counted as
  done only at the first netboot at least `--installMinDuration` (default
  `3m`) after the install boot, so a host that installed and rebooted
  sooner was served the install again on every boot. Before #146 the
  install boot's own `/booted` hid this wherever `--builtin` has `booted`
  (the default). `booty-install.service` now runs `systemd-sysinstall`
  with `--reboot=no`, reports success with
  `POST /bluefin/<mac>/installed?disk=<installDisk>` and then reboots.
  Under `next-boot` and `booted` that report marks the host `installed`,
  so the reboot boots its disk. Booty takes the report only while an
  install of that disk is pending, and records it in the audit log.
  Without a report, for example while Booty is unreachable, for a report
  Booty refused or for an install unit an older Booty rendered, the
  netboot timing still decides. `--doInstallClearOn=ignition` still counts
  the install at the Ignition fetch; its install unit sends the report
  too, which changes nothing (#195).
- **Bluefin hosts with the `zfs` extension import their pools at boot.**
  Bluefin Server's zfs sysext enables only `zfs-import-scan.service`, which
  is skipped once `/etc/zfs/zpool.cache` is not empty, and `zpool create`
  writes that file, so a pool the agent created was gone after a reboot.
  Booty's Ignition config now links `zfs-import-cache.service` and
  `zfs-import.target` in, on the netbooted system and on the installed disk.
  Hosts installed before this release, or not provisioned by Booty, need
  `sudo systemctl enable zfs-import-cache.service zfs-import.target` once;
  see [Pools at boot](docs/zfs.md#pools-at-boot) (#123).
- **`BOOTY_SSHAUTHORIZEDKEYS` keeps each key whole.** The value was split
  on spaces, so one `ssh-ed25519 AAAA... comment` key became three
  authorized-keys entries and none of them worked. It is now split on
  commas and newlines only. The repeated `--sshAuthorizedKeys` flag and
  `--sshAuthorizedKeysFile` are unchanged (#169).
- **k0s nodes raise their inotify limits.** Booty set no inotify sysctl,
  so k0s nodes kept the kernel's limit of 128 inotify instances per user.
  k0s, containerd, the kubelet, the control plane and the pods that run
  as root all count against root's, and a controller running the
  platform holds about 140, so `inotify_init1` failed with "Too many
  open files" and systemd could not start root's user manager. Every k0s
  node now gets `/etc/sysctl.d/60-booty-inotify.conf`, which sets
  `fs.inotify.max_user_instances` to 8192 and
  `fs.inotify.max_user_watches` to 524288: PXE-booted Flatcar and Fedora
  CoreOS nodes and Bluefin hosts with the `k0s` extension from their
  Ignition config, and the hosts of `bootyctl up` and `bootyctl join`,
  which apply it before they start k0s. The kernel sizes
  `max_user_watches` from memory, so on hosts with more than about
  64 GiB the file lowers it; [Managed k0s](docs/cluster.md#managed-k0s)
  shows how to keep the higher value and how to add the file to nodes
  set up earlier (#197).
- **k0s nodes read `/etc/containerd/certs.d`** (#185). The containerd that
  k0s v1.36 bundles pulls images through its transfer service, which took
  the default `config_path` list as one directory, so k0s nodes applied no
  `hosts.toml`: no registry mirror, no registry CA and no Spegel. Every k0s
  node now gets `/etc/k0s/containerd.d/booty-registry.toml`, a containerd
  drop-in that sets `config_path` to `/etc/containerd/certs.d`. PXE-booted
  Flatcar and Fedora CoreOS nodes and diskless Bluefin nodes get it from
  their Ignition at their next boot, and `bootyctl up` and `bootyctl join`
  write it on the hosts they set up. Hosts that an earlier Booty set up
  with `bootyctl up` or `bootyctl join`, and Bluefin hosts it installed to
  disk, lack it until you add it: save the block in
  [Managed k0s](docs/cluster.md#managed-k0s) as `booty-registry.toml` and
  run `sudo install -D -m 0644 booty-registry.toml
  /etc/k0s/containerd.d/booty-registry.toml` there. k0s restarts containerd
  a few seconds later; running containers keep running.

### Security

- **Without a login, `/register` creates only workers** (#191). With
  `--oidcIssuer`, a request without credentials, or from a viewer or a
  user with no role, could register a new MAC as `role: control-plane`.
  Under `--controlPlane=managed` the boot endpoints then served that
  control-plane host's Ignition, with the cluster CA key and the bootstrap
  tokens (with k0s also the etcd CA and service-account keys, under
  kubeadm the certificate key), to anyone who knew the MAC. Such a request
  could also set a new host's `ignitionFile`, which picks the template the
  host boots with. Both now need the operator role. `--auth=none` and
  v1.1.x, which has no login, are unchanged: there every caller can
  register any host. If a build from before this fix ran with
  `--oidcIssuer` and a managed control plane, look for control-plane hosts
  you did not register. If the Ignition of one may have been fetched,
  treat every key and token listed above as disclosed. Booty cannot
  rotate the cluster CA, so plan a rebuild with a new one.
- **Only admins see the values in the Dex connector's `config`** (#215).
  With `--oidcIssuer`, `GET /platform/status`, which needs only the viewer
  role and which the web UI loads, returned the whole platform state, so
  every viewer and operator could read the `config` of the bundled Dex's
  upstream connector, secret settings such as an LDAP connector's `bindPW`
  included. The replies of `/platform/config`, `/platform/bootstrap` and
  `/platform/promote` carried it to operators too. Below the admin role
  all four now keep the connector's type, id and name and the keys, lists
  and objects of its `config`, and show every other value in it as `••••`.
  Admins, and every caller under `--auth=none`, still see the values. The
  connector's `clientSecret` lives only in Secret `dex/dex-connector` and
  was never in the state. v1.1.x has no platform. If a build from before
  this fix had a secret in the connector's `config` while anyone held the
  viewer or operator role, treat that secret as disclosed: change it at
  its source, for example the LDAP bind account's password, and then send
  the whole connector again as an admin. An operator can still deploy any
  chart through the app catalog, so give the operator role only to users
  you trust with the cluster and its secrets.
- **Only admins see the bundled Dex's admin password hash** (#215). With
  `--oidcIssuer`, the same four routes also returned the email
  (`addons.dex.adminEmail`) and the bcrypt password hash
  (`addons.dex.adminPasswordHash`) of the bundled Dex's static user to
  callers below the admin role, who now see each as `••••` when it is set.
  Admins, and every caller under `--auth=none`, still see both. Whoever
  read the hash can test password guesses against it offline, so if a
  build from before this fix had a static user while anyone held the
  viewer or operator role, give that user a new password: as an admin, run
  `bootyctl platform dex --admin-password-hash` with the new password's
  bcrypt hash. As above, give the operator role only to users you trust
  with the cluster and its secrets.
- **Only admins see the role lists in `GET /config`** (#217). With
  `--oidcIssuer`, `GET /config`, which needs only the viewer role and
  which the web UI's Config page loads, listed the values of `authAdmins`,
  `authOperators` and `authViewers` to every viewer and operator, although
  `/auth/settings`, which serves the same mapping, needs the admin role.
  The lists can name users as well as groups, the admin logins included:
  the [Bundled Dex](docs/auth.md#bundled-dex) setup puts the static user's
  email in `--authAdmins`. Below the admin role `GET /config` now shows
  each list as `••••` when it is set. Admins, and every caller under
  `--auth=none`, still see them. v1.1.x has no login. The lists hold no
  credential, so nothing needs to be rotated, but if a build from before
  this fix ran with OIDC, treat the names in them as known to everyone who
  held the viewer or operator role.
- **The deny list now compares names in any letter case** (#218).
  Case-insensitive filesystems, and those that normalize names, give a
  file more than one name: for example vfat, exFAT, ZFS with
  `casesensitivity=insensitive`, ext4 with casefolding, or a folder shared
  from macOS or Windows. On a data directory there, the deny list that
  keeps `/data/`, TFTP, the template editor and Ignition template paths
  away from the hardware map, the pin file, temp files and the
  `registry/`, `cluster/`, `platform/`, `auth/`, `bin/`, `libexec/` and
  `local-path/` trees compared names byte for byte, so a name that
  differed only in letter case or form reached the denied file, and
  `/data/` and TFTP served it to anyone on the network. On any filesystem,
  so did a path through a symbolic link in the data directory that leads
  to a denied file; making one takes write access to the data directory.
  The deny list now also refuses a path that reaches the hardware map, the
  pin file or a denied tree under a name that differs in letter case or
  form, or through a relative symbolic link that stays inside the data
  directory. A name that differs from a denied one only in letter case,
  such as a `BIN/` directory or a file ending in `.TMP`, is now refused on
  every filesystem, even where it is a different file. v1.0.0 to v1.1.1
  have the same gap in `/data/` and the template editor, and v1.1.1 in
  TFTP: keep their data directory on a case-sensitive filesystem that does
  not normalize names, with no link to those files. If a release or a
  build from before this fix had its data directory on any other
  filesystem, or had such a link, treat those files as disclosed. Delete
  `auth/session.key` and `auth/notify.token` and restart Booty, which
  makes new ones as it needs them ([docs/auth.md](docs/auth.md)). Whoever
  read the notify token could send alerts through `/alerts/notify`, and
  with `--oidcIssuer` whoever read the session key could sign in as an
  admin. [v1.1.1](docs/releases/v1.1.1.md#rotating-credentials) says how
  to replace the cluster CA and the bootstrap tokens. Change the Dex
  secrets in `platform/` as the entries above say, and the other tokens
  there at their source. Booty makes the secret in each alert receiver's
  `/alerts/webhook/` URL itself: to replace it, delete the receiver and
  add it again.
- **TFTP now applies the `/data/` deny list** (#140). In v1.1.0, TFTP served
  every file in the data directory to anyone on the boot network:
  `cluster/pki/ca.key` and the rest of `cluster/` (the cluster CA and
  bootstrap tokens, when Booty manages the control plane), `hardware.json` and
  `flatcar_pin.txt` included. Only `/data/` denied those. Both now use one
  deny list, which also covers `auth/` (the session signing key, the notify
  token and the audit log) and `platform/` (the platform state and its
  tokens). v1.1.1 has the same fix.
- **An absolute `BOOTY_HARDWAREMAP` no longer exposes the hardware map.**
  The map path is always joined under the data directory, so
  `BOOTY_HARDWAREMAP=/hw.json` loads `<dataDir>/hw.json`, but the `/data/`
  and TFTP deny list compared the path with its leading `/` and served the
  file. The leading `/` is now dropped before the comparison. v1.1.0's
  `/data/` has the same gap; v1.1.1 fixes it too (#166).
- **An `ignitionFile` can no longer name a file Booty never serves.**
  `POST /register`, a hand-edited `hardware.json` and `--ignitionFile`
  could point a host's template at any file in the data directory,
  `hardware.json`, the pin file and the `cluster/`, `auth/` and
  `platform/` trees included. Without a login (`--auth=none`, and v1.1.x)
  every caller can set a host's `ignitionFile`, and the boot endpoints
  render it for anyone who knows the MAC. When Butane rejected the file,
  Booty logged all of it at ERROR (`msg="Butane template contents"`), and
  it read a template of any size into memory. `/register` now refuses
  such an `ignitionFile` with a 400, for operators and admins too, and a
  host or `--ignitionFile` that still names one gets a 500 instead of its
  Ignition. So does a template larger than 1 MiB. A failed render no
  longer logs the rendered template, which held the join string too.
  Before you upgrade, list the templates in use: run
  `jq -r '.[].ignitionFile // empty' hardware.json` in the data directory
  (on your `BOOTY_HARDWAREMAP` file, if you set one), and check
  `--ignitionFile`. Move a template of your own that `/data/` does not
  serve, for example to `config/`, and update the `ignitionFile`. Clear
  an `ignitionFile` that names anything else, such as a key, a token or
  `hardware.json`: leave that file where it is and treat it as disclosed.
  Keep each template at 1 MiB or less. Treat whatever an older log shows
  in a `msg="Butane template contents"` line as disclosed. v1.1.0 and
  v1.1.1 have the same gap (#192).
- **Roll back to v1.1.1 or later, never to v1.1.0** (#138, #140). Over both
  TFTP and `/data/`, v1.1.0 serves the `auth/` and `platform/` trees this
  release writes and, where the data directory is `/var/lib/booty`, the data
  of the local-path volumes in its `local-path/`. Over TFTP it serves the rest
  of the data directory too, `cluster/` included. Deleting `auth/` and
  `platform/` before such a rollback is not enough, because v1.1.0 also serves
  the local-path volumes, and over TFTP `cluster/` and `hardware.json`. With
  the platform off (`--platform=off` and no saved solo or fleet mode) Booty no
  longer creates `auth/notify.token` (#138) or writes the
  `renovate/booty-notify-token` Secret (#139). A token an earlier start
  created is left in place. `auth/audit.jsonl` is still written in every mode
  ([docs/auth.md](docs/auth.md)). v1.1.1 brings the TFTP fix and the shared
  deny list, `local-path/` included, to the 1.1 line: roll back to v1.1.1
  instead (see
  [v1.1.1](docs/releases/v1.1.1.md#rolling-back-from-a-later-release)).
  v1.1.1's deny list still compares names byte for byte (#218): keep its data
  directory on a case-sensitive filesystem that does not normalize names, with
  no link to the denied files.

### Build

- **A ZFS agent image is published next to every Booty tag**, as
  `<tag>-zfs-agent` (for example `ghcr.io/jeefy/booty:v1.2.0-zfs-agent`). It
  is the Dockerfile's `zfs-agent` target: the agent on Alpine 3.25 with
  smartmontools 7.x. CI signs it and attests its SLSA provenance, as for the
  Booty image. `make image-zfs-agent` builds it locally.

## [1.1.1] - 2026-12-26

A security patch release for 1.1.x. TFTP in v1.1.0 and earlier served every
file in the data directory, including the cluster CA key; v1.1.1 gives TFTP
and `/data/` one deny list and adds the private trees a later release keeps
in the data directory. Upgrading is a tag bump, unless your own setup uses
files that are now denied. See
[docs/releases/v1.1.1.md](docs/releases/v1.1.1.md), which also says when to
rotate credentials.

### Security

- **TFTP no longer serves private data-directory files** (#140). The TFTP
  server, which is always on, served any file under `--dataDir` to anyone
  who could reach it: `cluster/` (with `--controlPlane=managed`, the
  cluster CA key `cluster/pki/ca.key`, which is cluster-admin, and the
  bootstrap tokens in `cluster/tokens.json`), `hardware.json`,
  `flatcar_pin.txt`, temp files and a leftover `registry/` directory.
  `/data/` already denied those. TFTP and `/data/` now share one deny list.
- **`/data/` and TFTP deny `auth/`, `platform/`, `bin/`, `libexec/` and
  `local-path/`.** 1.1.x never writes them, but the homelab platform release
  keeps its session signing key, tokens and audit log, k0s, the `booty`
  binary, the node-health script and local-path volumes there, so a data
  directory it used stays private after a rollback to v1.1.1. v1.1.0 serves
  all of them. The template editor (`/config/template`) now refuses them as
  template names too, as it already refused `cluster/` and `registry/`.
- **An absolute `--hardwareMap` is denied too** (#166). Booty resolves the
  hardware map under `--dataDir` either way, but the deny check compared the
  absolute value, so `/data/` served the map.

### Build

- **Builds require Go >= 1.27.5** (was 1.26.10). The container image is
  built with `golang:1.27.5-alpine` (#107) and the `go` directive in
  `go.mod` matches it; the CI test job fails if they differ. go1.26.10 is
  affected by net/http vulnerabilities GO-2026-6859, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052.
- **One build per release.** Publishing the GitHub release no longer starts
  a second build, so the release tag, its `major.minor` tag and `latest`
  share the digest the tag build signed and attested.

## [1.1.0] - 2026-10-29

The headline is soak/cooldown pacing for the autopilot (#80): canaries still
follow every release, and the rest of the fleet moves in waves, one per
cooldown, onto releases that soaked healthy on a canary. The release also
hardens the supply chain and the runtime after a review pass (#86): the image
runs as nonroot with file capabilities, unverifiable downloads fail closed,
`hardware.json` writes are batched, and the Web UI polls only while visible.
Rounding it out are dependency bumps across the Go modules and the Web UI
(#83, #87). Upgrading from v1.0.0 needs a `chown` of the data directory --
see [docs/releases/v1.1.0.md](docs/releases/v1.1.0.md).

### Breaking changes

- **The container image runs as nonroot (uid 65532)** with
  `cap_net_bind_service` and `cap_net_raw` as file capabilities on the
  binary instead of running as root (`USER 65532:65532`, with a
  65532-owned `/data`). The `/data` volume must now be writable by uid
  65532 (`chown -R 65532:65532`, or on Kubernetes `fsGroup: 65532` with
  `fsGroupChangePolicy: OnRootMismatch` plus `runAsUser: 65532` and
  `runAsNonRoot: true`; the example in `examples/k8s.yaml` does all of
  these), and the bounding set must still include `NET_BIND_SERVICE` and
  `NET_RAW` -- the `--cap-add` flags in the examples do exactly that.
  Note that `allowPrivilegeEscalation: false` does not fail at exec:
  with `no_new_privs` the file capabilities are silently not granted,
  so the binary starts but, as non-root, cannot bind :67/:69/:80 or
  open raw sockets -- leave it unset (or true) so the caps apply. The autopilot's
  reboot/power Pods (`booty node-reboot`) now run as root
  (`runAsUser: 0`) because the main image is nonroot; they were already
  privileged and hostPID. `make image-run` maps the container to the
  invoking user (`--user $(id -u):$(id -g)`) so the bind-mounted `./data`
  is writable.
- **Fail-closed verification.** The Flatcar, CoreOS, Secure Boot bundle and
  Flatcar CA syncs now refuse to install when the checksums or digests they
  verify against cannot be fetched (after three tries) -- they previously
  fell back to an unverified download. Unpinned Fedora RPMs (a
  non-default `--fedoraShimVersion`/`--fedoraGrubVersion`) are verified
  against the mirror's own repository metadata (`repomd.xml` to the
  primary metadata, sha256 only, xz-compressed metadata refused); when the
  metadata cannot verify them the install is refused unless
  `--allowUnverifiedFedoraRPMs` is set.

### Added

- **New endpoint-override flags** (each also `BOOTY_<FLAG>`):
  `--githubAPIURL`, `--githubDownloadURL`, `--fedoraMirrorURL`,
  `--fedoraReleases` (default derived from the `.fcNN` of
  `--fedoraGrubVersion` as `NN+1` and `NN`), `--coreOSStreamsURL` and
  `--allowUnverifiedFedoraRPMs` (default false). Startup validates the
  endpoint settings and exits on malformed values (a wrong `%s` count in
  the Flatcar/CoreOS download templates (3) or `--coreOSStreamsURL` (1), a
  non-`http(s)` URL, a non-numeric `--fedoraReleases`).
  `--tftpBlockSize` is validated to the legal 512..65464 range; `0` is
  accepted and means "library default (512)".
- **Resumable, retried downloads.** Release downloads retry three times
  with exponential backoff and resume partial files over HTTP Range;
  temporary files are named `<name>.*.tmp` and swept at startup. GitHub
  release fetches use ETag/`If-None-Match`, and a `304` does not count
  against the rate limit. Bluefin sysext zstd decompression is capped at
  16 GiB.
- **Wider prune retention.** Pruning now also keeps releases named by a
  configured pin (`--flatcarVersion`/`--bluefinVersion`), the autopilot's
  fleet hold, each host's `netbootVersion` (the release a Bluefin host
  last netbooted) and any release demoted from `current` less than an
  hour ago (kept in memory; a restart shortens the window), so hosts
  mid-boot into a replaced release can always finish.
- **`/info` gains an optional `syncErrors` field** (`{error, at}` per OS
  and scheduler) and the Home page shows them as a warning, so a stuck
  upstream is visible without reading the log.
- **Batched `hardware.json` writes.** Only routine bookkeeping (boot,
  health and power updates) is batched, flushing at most every 2 s and
  on shutdown. Register/unregister and every one-shot transition made
  through `Update` (`doInstall`, `mode`, `installServedAt`,
  `targetVersion`, the autopilot pin) is written synchronously, together
  with any pending batched change. A hand edit to `hardware.json` while
  Booty runs wins: the unflushed batched changes are dropped with a
  warning and the file is reloaded.

- **Soak and cooldown: paced autopilot rollouts.** Two new flags pace how the
  fleet adopts releases: `--autopilotSoak` (how long a release must have been
  healthy on a `canary: true` host before the other hosts of its OS may move
  to it) and `--autopilotCooldown` (the minimum time between the starts of two
  rollout waves of the same OS). Canaries are exempt from both clocks and keep
  following every release; the rest of the fleet moves in waves, one per
  cooldown, onto the newest soaked release -- skip-ahead, so several releases
  inside one cooldown cost one reboot per host, and the releases the fleet
  passed over are marked `skipped`. Waves are serial under
  `--autopilot=full`/Bluefin and pins + kured elsewhere; a release going bad
  mid-wave aborts it. Both flags default to `0`, preserving 1.0.0 behaviour
  exactly; the homelab setting is `24h`/`48h`, one reboot per host per 48 h
  with two upstream releases a day. Without a canary registered for an OS the
  soak has no effect on it (warned once per release) and the cooldown still
  applies.
- **`GET /autopilot` and the Autopilot page** gain the two clocks (`soak`,
  `cooldown`), per-OS `wave:{release,startedAt,endedAt,outcome}`,
  `nextWaveAt` and `canaries`, per-release `firstHealthyAt` and `soaked`, and
  the `skipped` release state; the UI shows the clocks in the header, a Wave
  line per OS card, soaking/soaked badges on release rows, and folds `skipped`
  in with the good history.

### Fixed

- **ARP fallback is bounded.** The ARP lookup for requests without
  `?mac=` times out after 500 ms and an IP whose lookup failed is not
  retried for 30 s.
- **Template and key-file caching.** Butane templates and SSH
  authorized-keys files are cached; an on-disk edit is picked up on the
  next request (keyed by size and mtime).
- **Web UI robustness.** Polling pauses while the tab is hidden and backs
  off on errors (up to 5 min); API responses are validated; the Bootstrap
  CSS subset is ~31% smaller; focus moves to the main content on
  navigation.

### Build

- **Builds require Go >= 1.26.10** (the `go` directive in
  `go.mod`; the floor fixes 17 standard-library CVEs). The Web UI's Node
  version is single-sourced in `web/.nvmrc` (Node 26). The Makefile
  gained `test-go`, `test-web`, `lint-go`, `lint-web` and `fmt-check`;
  Go tests run with `-timeout=5m`. Base images are pinned by digest.

## [1.0.0] - 2026-10-06

No code changes since 1.0.0-rc.1 apart from the CI tagging fix (#77: `latest`
follows only non-prerelease tags). The release candidate ran the homelab for
24 hours and rolled four unattended upstream Bluefin Server releases
(26.10.974, .1001, .1004, .1012) canary-serial through four nodes: 15 health
gates, 15 healthy, no rollbacks, no holds left behind.

## [1.0.0-rc.1] - 2026-10-04

The first release since v0.3. Booty is no longer just a PXE server that hands
out Flatcar and CoreOS: it now boots diskless and installed Bluefin Server
nodes over UEFI HTTP Boot with Secure Boot, bootstraps the cluster itself
(kubeadm or k0s, managed or external), rolls releases across the fleet with a
health-gated autopilot, and exposes power control over WoL/SSH/Kubernetes API
from the same UI. Proven on a five-node homelab of Bluefin Server and Flatcar
hosts.

This is a release candidate. See
[docs/releases/v1.0.0.md](docs/releases/v1.0.0.md) for upgrade
notes and known limitations.

### Breaking changes

- **OCI / ostree image cache removed.** The embedded registry that mirrored
  each host's `ostreeImage` into `data/registry/` is gone, together with the
  `/registry` and `/v2/` endpoints and the UI's Cache page. Hosts rebase
  straight from their own registry, exactly what `{{ .OSTreeImage }}` renders.
  `--ociGC` and `--ociGCEmpty` are accepted as deprecated no-ops so an old
  command line still starts, and go away in the next release. On start-up an
  empty `data/registry/` is removed silently; one that still holds blobs is
  left in place with a warning. (#73)
- **Data directory layout migrates to `data/<os>/<version>/`.** Flatcar,
  CoreOS and Bluefin now keep each release under `data/<os>/<version>/`
  behind relative `current`, `previous` and `lastGood` symlinks. Booty
  migrates older layouts automatically on start-up; the pre-migration
  top-level names (`data/flatcar_production_pxe.vmlinuz`,
  `data/fedora-coreos-<version>-live-*`) stay as symlinks into
  `<os>/current`, so anything that still references them keeps working.
  (#40)
- **Bluefin nodes get a `core` user; `root` is locked by the image.**
  Upstream Bluefin Server 26.10 (projectbluefin/server#275) ships root locked
  and runs sshd without PAM, so the previous "put keys on root" behaviour is
  unusable. Booty now provisions `core` with your `--sshAuthorizedKeys`,
  passwordless sudo and `sshd.service` enabled. SSH as `core`, not `root`.
  (#70)
- **`/update-check` on Bluefin answers `rebootRequired` from the target
  rule.** The rule is the same for every OS now: `rebootRequired` when the
  host's effective target (its `targetVersion` when set, else the fleet
  target) differs from what it reports running. A diskless Bluefin host
  behind its target is told to reboot and re-image. (#40)
- **`--builtin` default gains `health` and `wol`.** The default value is now
  `hostname,update,booted,sshkeys,health,wol`. Hosts pick up two new systemd
  units on next boot: `booty-health.service` POSTs a health report to
  `/health` after `multi-user.target`, and `10-booty-wol.link` arms
  Wake-on-LAN on the host's NIC. Pass `--builtin=hostname,update,booted,sshkeys`
  (or `none`) to opt out. (#40, #67)
- **`GET /cluster` adds `source` / `connected` / `nodes` / `apiServer`, and
  `ready` means "connected" in external mode.** In the default
  `--controlPlane=external` there is no bootstrap to wait for, so `ready`
  reports whether Booty can talk to the API server; `readyAt` is omitted. In
  managed mode the meaning is unchanged (`kubeadm init` finished,
  `/readyz` answers). (#64)
- **Actuator order is kured, then SSH, then the Kubernetes API.** Reboots go
  through kured when its DaemonSet is present, else `--rebootSSHKey`, else a
  privileged reboot Pod from Booty's own image as the last resort. An
  explicit SSH key now wins over the API actuator, which matches the operator
  intent of handing Booty a key. Operator Power buttons never go through
  kured. (#65, #67)
- **`--coreOSChannel=none` and `--flatcarChannel=none` are now real
  opt-outs.** Setting a channel to `none` stops version checks and downloads
  for that OS, answers `/update-check` and `/info` as if no release were
  cached, refuses new registrations of it with `400`, and serves an already
  registered host a refusal menu. The directory is left on disk and listed by
  `/storage` as `tracked:false` until you delete it by hand. (#73)
- **`GET /autopilot` is bounded by default.** The answer now carries the
  newest 10 `good` records whose files were pruned (plus every live record)
  and the newest 100 of the 200-event ring; `releaseCount` and `eventCount`
  say what was left out. Use `?releases=all` and `?events=all` for the whole
  history. (#75)

### Added

- **Cluster bootstrap from PXE** (#32, #33, #34, #36). Booty provisions a
  whole Kubernetes cluster from nothing: it generates the cluster CA under
  `data/cluster/pki/` (or loads your `--clusterCADir`), renders the
  control-plane host's Ignition and joins every other host as a worker, on
  Flatcar, Fedora CoreOS and Bluefin Server. Two distributions are supported:
  kubeadm (default) and k0s (`--clusterDistribution=k0s`), under either
  `--controlPlane=managed` (Booty renders the control plane itself) or
  `external` (today's join-only behaviour). `GET /cluster` reports the live
  connection, bootstrap progress and per-host roles. kubeadm join tokens are
  minted per boot through the Kubernetes API with `--kubeadmJoin=auto`
  (one-hour TTL, cleaned up on the update tick); k0s worker tokens are
  minted the same way. CNI (`--cni=cilium|calico|flannel|none`) is installed
  from the control plane.
- **Secure Boot, UEFI HTTP Boot and ProxyDHCP** (#25, #37, #38). `--secureBoot`
  answers UEFI HTTP Boot clients over ProxyDHCP with a Microsoft-signed iPXE
  shim that loads a signed iPXE, so machines with Secure Boot enabled can
  netboot without disabling it. Flatcar kernels are verified against the
  Flatcar Secure Boot CA extracted from the release itself once you assert
  `--secureBootTrusted=flatcar` (and enrol the CA into the firmware `db`);
  Fedora CoreOS boots through Fedora's shim; anything else gets a refusal
  menu that explains the missing piece instead of a failed boot.
  `--proxyDHCP` (PXE 2.1, off by default) answers PXE clients on UDP
  67 + 4011 alongside your existing DHCP server, so the network needs no
  `next-server`/`filename` for Booty-managed machines.
- **Bluefin Server support** (#30, #39, #63). Booty serves Bluefin Server
  diskless over UEFI HTTP Boot with a per-host Ignition config
  (`/bluefin/<mac>/bluefin-node.ign`), or installs it to disk with
  `doInstall` + `installDisk`. Hosts carry `stateDisk` (persistent `/var`),
  `extensions` (opt-in `zfs` / `kubestellar` / `k0s` / NVIDIA driver and
  `nvidia-container-toolkit` sysexts) and `mode`. Releases are tracked from
  the GitHub releases of `--bluefinRepo` (default `projectbluefin/server`)
  or from an ORAS OCI artifact via `--bluefinOCI`, every file verified
  against the release's `SHA256SUMS` (plus the `SHA256SUMS.gpg` signature
  when `--bluefinKeyring` is set, failing closed). Chainloading from iPXE
  with Secure Boot off and a legacy BIOS diskless path cover older firmware.
- **Configuration view and editor** (#31). `GET /config` shows every
  effective setting with its source (flag / env / default), secrets redacted,
  plus the Butane templates in play and whether each is writable. The UI's
  Config page reads it, and a template editor (`GET/PUT
  /config/template`, `POST /config/template/validate`) validates with Butane
  and writes atomically inside the data directory; read-only mounts (a
  Kubernetes ConfigMap, for example) are detected and refused with a clear
  reason.
- **Autopilot** (#40, #41, #42, #43, #57, #71, #72, #75). Booty is now a
  self-healing upgrade controller. `--autopilot=guard` gates every reboot
  into a release the host has not passed on (kernel fetched, OS up, no failed
  units, Node Ready with workloads healthy inside `--autopilotHealthWindow`),
  retries once, rolls the host back to `lastGood` and holds the fleet there
  when the release is at fault, and gives up to `needs-hands` after
  `--autopilotRetryAfter`. `--autopilot=full` adds a Bluefin canary-serial
  rollout (one host at a time, canaries first), release quarantine and
  skip-to-next. Health reports come from a `POST /health` builtin unit. A
  report stub is kept per blamed release, rendered to
  `data/autopilot/reports/<os>-<version>.md` with redaction (hostnames,
  MACs, IPs, UUIDs, tokens), and `--autopilotIssues=<owner>/<repo>` with
  `--githubToken` posts Bluefin quarantines as deduplicated GitHub issues
  (prefix titles with `--autopilotIssueTitlePrefix` while testing against a
  fork). Endpoints: `GET /autopilot` (bounded, see above),
  `GET /autopilot/reports/<key>.md`,
  `POST /autopilot/{os}/release/{version}/clear`,
  `POST /autopilot/host/{mac}/clear`, all surfaced on the Autopilot page.
- **Power** (#67, #68). Booty tracks each host's power state from the
  signals it already sees plus a TCP probe, and exposes
  `GET /power` and `POST /power/{mac}/{on,reboot,shutdown,cancel}`.
  *Power on* sends Wake-on-LAN magic packets to every broadcast and the
  host's own IP; *Reboot* and *Shutdown* go through the same SSH and API
  actuators the autopilot uses (never kured), with drain, force and reason
  fields. The UI shows a per-host badge with a tooltip, three buttons behind
  an inline confirm, a fleet summary on the Overview and the events in the
  Autopilot timeline.
- **Storage page and `GET /storage`** (#73, #74). Replaces the OCI Cache
  page. Reports the data directory by release with size, mtime, the links
  that name it (`current` / `previous` / `lastGood`), the hosts running or
  pinned to it, and the retention reason (`current`, `previous`, `lastGood`,
  `pinned`, or `-` for "the next sync prunes it"). Pruned autopilot history
  is joined in behind a *Show pruned release history* switch.
- **"No agent yet" badge and fleet targets** (#68). Hosts that have never
  reported (`running`, `lastCheck`, `booted`, `health` all empty -- pre-P1
  boots, or `--builtin=none`) show a muted *no agent yet* badge instead of
  an unknown version, and the Overview counts them. `GET /info.targets`
  reports the hold-aware fleet target per OS so the Hosts table can mark
  every host on-target or behind.
- **Cluster card for external control planes** (#64). The Overview's Cluster
  card reads *connected* / *unreachable* in external mode, with the node
  count and API server shown when known.
- **Release retention by reference** (#40). Pruning keeps exactly the
  releases that `current`, `previous`, `lastGood` or any host's
  `targetVersion` names, and removes every other release directory -- a bad
  release can be rolled back to `lastGood` without a download, at the cost
  of up to three releases on disk per OS.
- **`booty node-reboot`** (#41). New subcommand run by the reboot Pod the
  API actuator schedules: `sync`, then `SIGRTMIN+5` to PID 1 (reboot.target).
  `--poweroff` sends `SIGRTMIN+4` instead.

### Fixed

- **Stability gate cap.** The L2 "node Ready and stable" requirement is
  capped at half of `--autopilotHealthWindow`, so a short window stays
  passable. (#72)
- **Serial-rollout hold immediacy.** The Bluefin fleet target is held at
  `lastGood` the instant a new release lands, not from the controller's next
  tick, so a host whose update timer fires in between still sees the held
  target. (#72)
- **Netboot-version-aware `SHA256SUMS`.** `/bluefin/<mac>/` serves the
  checksum files of the release this host's UKI or kernel was fetched from
  (`netbootVersion`), so an initrd keeps verifying against its own release
  even when the autopilot repoints the host mid-boot. (#72)
- **Blank containerd disk format on Bluefin.** A Bluefin kubeadm worker
  formats `--containerdDisk` ext4 once if and only if `blkid -p` finds the
  device blank (no filesystem, no partition table), refuses its own
  `stateDisk` / `installDisk`, and mounts whatever was already there as-is.
  The old "never format" rule used to fail the mount and with it containerd,
  the kubelet and the join on a fresh disk. (#69)
- **Health gate ignores Booty's own reboot Pod.** The health gate no longer
  counts the privileged `booty-node-reboot-<node>` Pod (which necessarily
  ends `Failed` when the node reboots underneath it) as an unhealthy
  workload. (#71)
- **L0 only from the host's own address.** A kernel or UKI fetch counts as
  a boot (starting the health gate, moving the power tracker) only when it
  comes from the host's recorded IP, so a stray `curl` of
  `/booty.ipxe?mac=…` from a workstation is served as usual but starts no
  gate and changes no power state. (#72)
- **cosign v3 verify.** Provenance verification uses
  `cosign verify-attestation --new-bundle-format=false`, which keeps reading
  the legacy OCI `.att` tag the SLSA generator still emits (cosign v3
  otherwise auto-detects bundles and misses it). (#59)
- **Flaky controller test.** The controller tracks its goroutines so tests
  can wait for them. (#72)
- **Storage page follows the bounded `/autopilot` answer.** The Storage page
  fetches `?releases=all` so the pruned-history join sees the whole release
  history, not just the default window. (#75)
- **Storage tables align across OSes.** Untracked and empty cells read
  consistently between Flatcar, CoreOS and Bluefin. (#74)

### Security

- **SLSA provenance on release images.** Release tags are built by GitHub
  Actions with SLSA level-3 provenance, signed with cosign (keyless), and
  the attestation is verified in CI before the build is considered green.
  Verify locally with:

  ```
  COSIGN_EXPERIMENTAL=1 cosign verify-attestation --new-bundle-format=false \
    --certificate-identity-regexp=".*" --certificate-oidc-issuer-regexp=".*" \
    --type slsaprovenance ghcr.io/jeefy/booty@<digest>
  ```

### Documentation

- README: Secure Boot / UEFI HTTP Boot section with enrolment instructions
  (#37, #38), Bluefin Server section covering releases, boot paths, Ignition,
  NVIDIA and install (#30, #39, #60, #63), cluster bootstrap and managed k0s
  (#32 – #35), autopilot P1–P5 (#40, #41, #42, #43, #57), Power (#67),
  Storage (#73), configuration editor (#31), actuator order (#65), `/cluster`
  connection fields and what `ready` means (#64), Bluefin `core` user (#70),
  no-agent badge and `/info.targets` (#68), bounded `/autopilot` (#75).
- `examples/k8s.yaml` rewritten as a production-shaped Deployment: the
  ServiceAccount, Roles and ClusterRole the autopilot and token minting
  need, a ConfigMap with the site-only Butane, a Secret with the SSH keys,
  `/healthz` probes, `NET_BIND_SERVICE`+`NET_RAW` only, and the
  `POD_NAMESPACE` / `BOOTY_IMAGE` environment variables the API actuator
  reads. (#27, #41)

## [0.3] - 2023-12-21

See the [v0.3 release on GitHub](https://github.com/jeefy/booty/releases/tag/v0.3).
