# pkg/zfs/exec fixtures

| File | Origin |
| --- | --- |
| `zpool_status.json`, `zpool_list.json`, `zfs_list.json` | Captured with OpenZFS 2.4.3 (`-jp`, same JSON format version 0.1 as 2.3) from a **file-backed** test pool: 2-way mirror + file L2ARC, one filesystem, one 32M zvol, one snapshot, after a finished scrub. Not real disks. |
| `zpool_status_degraded.json` | Same pool with one mirror leg `zpool offline`d. Captured. |
| `zpool_status_scrubbing.json` | Derived by hand from `zpool_status.json`: `scan_stats` edited to an in-progress scrub (`SCANNING`). |
| `zpool_status_draid_special_dedup.json` | Captured with OpenZFS 2.4.3 from a file-backed pool: `draid1:2d:4c:1s` data vdev, mirrored `special` and `dedup` vdevs. |
| `zpool_events.txt` | Captured `zpool events -v` (OpenZFS 2.4.3), one event per class from a file-backed mirror with `zinject` checksum corruption, scrub, offline/online; `history_hostname` scrubbed. |
| `arcstats` | Captured `/proc/spl/kstat/zfs/arcstats` (OpenZFS 2.4.3). |
| `smartctl_nvme.json` | Captured `smartctl -j -a` (smartmontools 7.x) from a real NVMe SSD; serial and timestamp scrubbed, error log dropped. |
| `smartctl_sata_smr.json` | Hand-written from the smartmontools JSON schema (WD Red SMR SATA disk). Not captured from hardware. |
| `smartctl_open_failed.json` | Captured `smartctl -j -a -n standby` (smartmontools 7.5, the agent image's Alpine package) for a by-id path the container cannot see: exit status 1, and the reason only in `messages`. `platform_info` scrubbed. |

The `zfsintegration` build-tag test re-runs the parsers against live output
from file-backed pools in CI.
