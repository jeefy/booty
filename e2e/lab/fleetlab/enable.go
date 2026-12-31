package fleetlab

// DBSize is the size phase 6 gives the Flight Control database. The
// database goes on the cluster default, phase 4's zfs-dataset, and the
// lab's tank (9.5 GiB) cannot hold Booty's 10Gi default
// (platform.FleetDefaultDBSize; the chart's own default is 60Gi). On
// zfs-dataset PostgreSQL needs the chart's db.builtin.fsGroup, which the
// F14 fix sets.
const DBSize = "2Gi"

// EnableArgs are the bootyctl arguments that turn Flight Control on at
// domain, with a DBSize database.
func EnableArgs(domain string) []string {
	return []string{"platform", "fleet", "--enable", "--domain", domain, "--db-size", DBSize}
}
