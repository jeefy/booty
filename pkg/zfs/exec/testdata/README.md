# pkg/zfs/exec fixtures

| File | Origin |
| --- | --- |
| `zpool_status.json`, `zpool_list.json`, `zfs_list.json` | Captured with OpenZFS 2.4.3 (`-jp`, same JSON format version 0.1 as 2.3) from a **file-backed** test pool: 2-way mirror + file L2ARC, one filesystem, one 32M zvol, one snapshot, after a finished scrub. Not real disks. |
| `zpool_status_degraded.json` | Same pool with one mirror leg `zpool offline`d. Captured. |
| `zpool_status_scrubbing.json` | Derived by hand from `zpool_status.json`: `scan_stats` edited to an in-progress scrub (`SCANNING`). |
| `smartctl_nvme.json` | Captured `smartctl -j -a` (smartmontools 7.x) from a real NVMe SSD; serial and timestamp scrubbed, error log dropped. |
| `smartctl_sata_smr.json` | Hand-written from the smartmontools JSON schema (WD Red SMR SATA disk). Not captured from hardware. |

The `zfsintegration` build-tag test re-runs the parsers against live output
from file-backed pools in CI.
