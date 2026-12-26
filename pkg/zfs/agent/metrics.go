package agent

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// MetricsHandler serves the last snapshot plus live ARC stats in the
// Prometheus text exposition format. arcPath "" means exec.ARCStatsPath.
func (a *Agent) MetricsHandler(arcPath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		arc, err := zexec.ReadARCStats(arcPath)
		WriteMetrics(w, a.Node, a.Snapshot(), arc, err == nil)
		a.writeProtectionMetrics(w)
	})
}

type mw struct {
	w    io.Writer
	seen map[string]bool
}

func (m *mw) g(name, help string, v float64, labels ...string) {
	if !m.seen[name] {
		m.seen[name] = true
		_, _ = fmt.Fprintf(m.w, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	var b strings.Builder
	for i := 0; i+1 < len(labels); i += 2 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%q", labels[i], labels[i+1])
	}
	if b.Len() > 0 {
		_, _ = fmt.Fprintf(m.w, "%s{%s} %g\n", name, b.String(), v)
	} else {
		_, _ = fmt.Fprintf(m.w, "%s %g\n", name, v)
	}
}

var poolStates = []string{"ONLINE", "DEGRADED", "FAULTED", "OFFLINE", "UNAVAIL", "REMOVED", "SUSPENDED"}

// WriteMetrics renders snap (and arc when arcOK).
func WriteMetrics(w io.Writer, node string, snap Snapshot, arc zexec.ARCStats, arcOK bool) {
	m := &mw{w: w, seen: map[string]bool{}}
	ok := 0.0
	if snap.OK {
		ok = 1
	}
	m.g("booty_zfs_reconcile_success", "1 when the last reconcile had no errors", ok, "node", node)
	if !snap.At.IsZero() {
		m.g("booty_zfs_reconcile_timestamp_seconds", "Unix time of the last reconcile", float64(snap.At.Unix()), "node", node)
	}
	stages := make([]string, 0, len(snap.Errors))
	for s := range snap.Errors {
		stages = append(stages, s)
	}
	sort.Strings(stages)
	for _, s := range stages {
		m.g("booty_zfs_reconcile_errors", "Errors per stage in the last reconcile", float64(snap.Errors[s]), "node", node, "stage", s)
	}
	for _, p := range snap.Pools {
		pl := []string{"node", node, "pool", p.Status.Name}
		health := p.List.Health()
		if health == "" {
			health = p.Status.State
		}
		for _, s := range poolStates {
			v := 0.0
			if s == health {
				v = 1
			}
			m.g("booty_zfs_pool_health", "1 for the pool's current health state", v, append(pl, "state", s)...)
		}
		props := p.List.Properties
		for _, k := range []struct{ prop, name, help string }{
			{"size", "booty_zfs_pool_size_bytes", "Pool size"},
			{"allocated", "booty_zfs_pool_allocated_bytes", "Pool allocated bytes"},
			{"free", "booty_zfs_pool_free_bytes", "Pool free bytes"},
			{"fragmentation", "booty_zfs_pool_fragmentation_percent", "Pool free-space fragmentation"},
			{"capacity", "booty_zfs_pool_capacity_percent", "Pool used capacity"},
		} {
			if v, ok := props.Int(k.prop); ok {
				m.g(k.name, k.help, float64(v), pl...)
			}
		}
		m.g("booty_zfs_pool_data_errors", "Pool data error count", float64(p.Status.ErrorCount.V), pl...)
		if s := p.Status.Scan; s != nil {
			fn := strings.ToLower(s.Function)
			active := 0.0
			if s.Active() {
				active = 1
			}
			m.g("booty_zfs_pool_scan_active", "1 while a scrub/resilver runs", active, append(pl, "function", fn)...)
			m.g("booty_zfs_pool_scan_progress_percent", "Scan progress", s.Pct(), append(pl, "function", fn)...)
			if s.EndTime.V > 0 {
				m.g("booty_zfs_pool_scan_end_timestamp_seconds", "Unix time the last scan finished", float64(s.EndTime.V), append(pl, "function", fn)...)
			}
			m.g("booty_zfs_pool_scan_errors", "Errors found by the last scan", float64(s.Errors.V), append(pl, "function", fn)...)
		}
		for _, v := range vdevStatuses(p.Status) {
			vl := append(append([]string{}, pl...), "vdev", v.Name, "class", v.Class, "type", v.Type)
			m.g("booty_zfs_vdev_read_errors", "Vdev read errors", float64(v.Read), vl...)
			m.g("booty_zfs_vdev_write_errors", "Vdev write errors", float64(v.Write), vl...)
			m.g("booty_zfs_vdev_checksum_errors", "Vdev checksum errors", float64(v.Cksum), vl...)
			on := 0.0
			if v.State == "ONLINE" || v.State == "AVAIL" || v.State == "INUSE" {
				on = 1
			}
			m.g("booty_zfs_vdev_online", "1 when the vdev is ONLINE (or an available spare)", on, append(vl, "state", v.State)...)
		}
	}
	for _, d := range snap.Disks {
		dl := []string{"node", node, "device", d.Disk.ByID, "bus", d.Bus, "pool", d.Pool}
		m.g("booty_zfs_disk_info", "Disk discovered on the node", 1, dl...)
		s := d.SMART
		if s == nil {
			m.g("booty_zfs_disk_smart_available", "1 when SMART data was read", 0, dl...)
			continue
		}
		m.g("booty_zfs_disk_smart_available", "1 when SMART data was read", 1, dl...)
		if s.Passed != nil {
			v := 0.0
			if *s.Passed {
				v = 1
			}
			m.g("booty_zfs_disk_smart_passed", "1 when the SMART overall assessment passed", v, dl...)
		}
		if s.TempC != nil {
			m.g("booty_zfs_disk_temperature_celsius", "Disk temperature", float64(*s.TempC), dl...)
		}
		if s.NVMeWearPct != nil {
			m.g("booty_zfs_disk_nvme_percentage_used", "NVMe endurance used", float64(*s.NVMeWearPct), dl...)
		}
		smr := 0.0
		if s.SMR {
			smr = 1
		}
		m.g("booty_zfs_disk_smr", "1 for shingled (SMR) drives", smr, dl...)
	}
	for _, d := range snap.Datasets {
		dl := []string{"node", node, "pool", d.Pool, "dataset", d.Name}
		if v, ok := d.Properties.Int("used"); ok {
			m.g("booty_zfs_dataset_used_bytes", "Dataset used bytes", float64(v), dl...)
		}
		if v, ok := d.Properties.Int("referenced"); ok {
			m.g("booty_zfs_dataset_referenced_bytes", "Dataset referenced bytes", float64(v), dl...)
		}
	}
	if arcOK {
		for _, k := range []struct{ key, name, help string }{
			{"size", "booty_zfs_arc_size_bytes", "ARC size"},
			{"c", "booty_zfs_arc_target_bytes", "ARC target size"},
			{"c_min", "booty_zfs_arc_min_bytes", "ARC minimum"},
			{"c_max", "booty_zfs_arc_max_bytes", "ARC maximum"},
			{"hits", "booty_zfs_arc_hits_total", "ARC hits"},
			{"misses", "booty_zfs_arc_misses_total", "ARC misses"},
			{"l2_hits", "booty_zfs_l2arc_hits_total", "L2ARC hits"},
			{"l2_misses", "booty_zfs_l2arc_misses_total", "L2ARC misses"},
			{"l2_size", "booty_zfs_l2arc_size_bytes", "L2ARC size"},
		} {
			if v, ok := arc[k.key]; ok {
				m.g(k.name, k.help, float64(v), "node", node)
			}
		}
	}
}

// writeProtectionMetrics renders snapshot policy and replication state.
func (a *Agent) writeProtectionMetrics(w io.Writer) {
	m := &mw{w: w, seen: map[string]bool{}}
	b := func(v bool) float64 {
		if v {
			return 1
		}
		return 0
	}
	for _, o := range a.policies.snapshot() {
		l := []string{"node", a.Node, "namespace", o.Namespace, "policy", o.Name}
		m.g("booty_zfs_snapshot_policy_success", "1 when the last policy run had no errors", b(o.OK), l...)
		m.g("booty_zfs_snapshot_policy_failures_total", "Failed policy runs since agent start", float64(o.Failures), l...)
		m.g("booty_zfs_snapshot_policy_created_total", "Snapshots created since agent start", float64(o.Created), l...)
		m.g("booty_zfs_snapshot_policy_pruned_total", "Snapshots pruned since agent start", float64(o.Pruned), l...)
		m.g("booty_zfs_snapshot_policy_datasets", "Datasets selected by the policy", float64(o.Datasets), l...)
		if !o.LastRun.IsZero() {
			m.g("booty_zfs_snapshot_policy_last_run_timestamp_seconds", "Unix time of the last policy run", float64(o.LastRun.Unix()), l...)
		}
	}
	for _, o := range a.repl.snapshot() {
		l := []string{"node", a.Node, "namespace", o.Namespace, "pipeline", o.Name}
		m.g("booty_zfs_replication_lag_seconds", "Seconds since the last successful replication", o.LagSeconds, l...)
		m.g("booty_zfs_replication_rpo_breached", "1 when lag exceeds the RPO target", b(o.RPOBreached), l...)
		m.g("booty_zfs_replication_resume_token_present", "1 when an interrupted receive can be resumed", b(o.ResumeToken), l...)
		m.g("booty_zfs_replication_last_transfer_bytes", "Bytes sent by the last successful run", float64(o.LastBytes), l...)
		m.g("booty_zfs_replication_throughput_mbps", "Throughput of the last successful run", o.ThroughputMbps, l...)
		m.g("booty_zfs_replication_failures_total", "Failed runs since agent start", float64(o.Failures), l...)
		m.g("booty_zfs_replication_successes_total", "Successful runs since agent start", float64(o.Successes), l...)
	}
}
