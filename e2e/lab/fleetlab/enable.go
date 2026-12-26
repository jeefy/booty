package fleetlab

// DBStorageClass is the StorageClass phase 6 gives the Flight Control
// database. Phase 4 makes zfs-dataset the cluster default, and the
// database does not fit there: the lab's tank (9.5 GiB) cannot hold the
// chart's 10Gi default volume, and on a zfs-dataset volume PostgreSQL
// cannot create its data directory, because Booty leaves the chart's
// db.builtin.fsGroup empty (F14). local-path is the class `bootyctl up`
// installs (rancher/local-path-provisioner, /var/lib/booty/local-path).
const DBStorageClass = "local-path"

// EnableArgs are the bootyctl arguments that turn Flight Control on at
// domain, with the database on DBStorageClass.
func EnableArgs(domain string) []string {
	return []string{"platform", "fleet", "--enable", "--domain", domain, "--storage-class", DBStorageClass}
}
