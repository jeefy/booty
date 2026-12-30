//go:build lab

package lab_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

const (
	// zfsNS is the agent's namespace: the DaemonSet, key and ssh Secrets,
	// and the default namespace of ZFSJobs, policies and pipelines.
	zfsNS = agent.DefaultNamespace
	// zfsAgentPods selects the agent pods (pkg/platform/zfs.go:178-196).
	zfsAgentPods = "app.kubernetes.io/name=booty-zfs-agent"
	// zfsRemoteDir holds the fixtures, keys and known_hosts files the
	// phases create on node1 (root's home survives reboots).
	zfsRemoteDir = "/root/lab-zfs"
	// zfsHostMount is where the suite mounts tank when a host-side zfs
	// mount at the default /tank fails.
	zfsHostMount = "/var/mnt/tank"
	// zfsK0s is kubectl on node1, for pipelines labenv.Remote.Kubectl
	// cannot express (labenv/ssh.go:16).
	zfsK0s = "/var/lib/booty/bin/k0s kubectl"
	// zfsSecureMarker is written into tank/secure before the reboot and
	// read back after the unlock job.
	zfsSecureMarker = "booty-lab-secure"
	// p3FillMiB of random data make the scrub last minutes under the
	// spares' 20 MiB/s iotune cap.
	p3FillMiB  = 4096
	p3FillFile = "p3-fill.bin"
	// p3ImageSmartctl is smartctl in the ZFS agent image (Alpine's
	// smartmontools, Dockerfile target zfs-agent).
	p3ImageSmartctl = "/usr/sbin/smartctl"
)

// phase3ZFS covers ZFS Z1-Z4 on node1 and node2: discovery, SMART, a
// mirror pool, dataset properties, a scrub with an agent restart, metrics
// and ZFSPoolDegraded, a snapshot policy, a keyed dataset across a reboot,
// and replication to node2.
func phase3ZFS(t *testing.T, l *labtest.Lab) {
	var scrubNS, scrubJob string
	var replFull int64 // bytes of the full send, for the incremental check
	build, buildErr := infra.LoadBuild(l.State)

	l.Item(t, "agent-daemonset", 10*time.Minute, func(c *labtest.C) {
		if buildErr != nil {
			c.Fatalf("%v (run `hack/lab/lab up`)", buildErr)
		}
		// The phases must test the agent of the build the report names
		// (images["booty"]): its ZFS agent image, which ships smartctl. A
		// resume moves the cluster onto it in upgrade-in-place, and Argo CD
		// rolls the DaemonSet out.
		image := platform.ZFSAgentImage(build.Image)
		var ds zfslab.AgentDaemonSet
		zfsWait(c, "agent DaemonSet rolled out with "+image+" and ready on node1 and node2", 9*time.Minute, 10*time.Second, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", zfsNS, "get", "daemonset", "booty-zfs-agent", "-o", "json")
			if err != nil {
				return err
			}
			// A fresh value per poll: the API omits status fields that are
			// zero, and they must not keep the last poll's values.
			ds = zfslab.AgentDaemonSet{}
			if err := json.Unmarshal([]byte(out), &ds); err != nil {
				return err
			}
			if err := ds.RolledOut(image); err != nil {
				if ds.AgentImage() != image {
					return fmt.Errorf("%w (a resume that keeps the #104 SHA keeps the checkpoint's in-cluster image: use `run --fresh`)", err)
				}
				return err
			}
			for _, n := range []string{labenv.Node1.Name, labenv.Node2.Name} {
				if _, ready, err := zfsAgentPod(ctx, l, n); err != nil {
					return err
				} else if !ready {
					return fmt.Errorf("agent pod on %s is not Ready", n)
				}
			}
			return nil
		})
		if ds.Status.Desired != 2 || ds.Status.Ready != 2 {
			c.Errorf("daemonset booty-zfs-agent: desired %d ready %d, want 2 and 2 (node1 and node2 labelled booty.dev/zfs)", ds.Status.Desired, ds.Status.Ready)
		}
		// cmd/booty-zfs-agent logs which smartctl it runs when it starts.
		ok := true
		for _, n := range []string{labenv.Node1.Name, labenv.Node2.Name} {
			pod, _, err := zfsAgentPod(c.Ctx(), l, n)
			if err != nil {
				c.Fatalf("%v", err)
			}
			if logs := zfsKubectl(c, "-n", zfsNS, "logs", pod); !strings.Contains(logs, "smartctl="+p3ImageSmartctl) {
				ok = false
				start := "(no start line)"
				for _, ln := range strings.Split(logs, "\n") {
					if strings.Contains(ln, "starting booty-zfs-agent") {
						start = ln
						break
					}
				}
				c.Errorf("agent pod %s on %s does not run the image's smartctl: no smartctl=%s in its start line: %s", pod, n, p3ImageSmartctl, start)
			}
		}
		if ok {
			c.Logf("the agent pods run %s, with smartctl %s", image, p3ImageSmartctl)
		}
	})

	l.Item(t, "list-devices", 5*time.Minute, func(c *labtest.C) {
		c.Logf("bootyctl zfs list pools:\n%s", zfsCtl(c, "zfs", "list", "pools"))
		for _, m := range []labenv.Machine{labenv.Node1, labenv.Node2} {
			for _, s := range m.Spares {
				d := zfsDevice(c, m.Name, s.Serial, 4*time.Minute)
				if d.Spec.Serial != s.Serial {
					c.Errorf("ZFSBlockDevice %s on %s: serial %q, want %q", d.Name, m.Name, d.Spec.Serial, s.Serial)
				}
				c.Logf("%s: ZFSBlockDevice %s serial %s", m.Name, d.Name, d.Spec.Serial)
			}
		}
	})

	l.Item(t, "smart", 5*time.Minute, func(c *labtest.C) {
		var checked []string // the last poll's values, logged once a poll passes
		// A new agent pod reads SMART on its first pass over each disk, so
		// a pod the rollout just started may not have got there yet.
		zfsWait(c, "SMART data for the spares of node1 and node2", 4*time.Minute, 10*time.Second, func(ctx context.Context) error {
			checked = nil
			devs, err := zfsDevices(ctx, l)
			if err != nil {
				return err
			}
			var errs []error
			for _, m := range []labenv.Machine{labenv.Node1, labenv.Node2} {
				for _, s := range m.Spares {
					d, err := zfsSpareDevice(devs, m.Name, s.Serial)
					if err != nil {
						errs = append(errs, err)
						continue
					}
					if err := zfsCond(d.Status.Conditions, agent.CondSMARTAvailable, "Read"); err != nil {
						errs = append(errs, fmt.Errorf("ZFSBlockDevice %s: %w", d.Name, err))
					}
					if d.Status.SMARTHealth != "PASSED" {
						errs = append(errs, fmt.Errorf("ZFSBlockDevice %s: smartHealth %q, want PASSED", d.Name, d.Status.SMARTHealth))
					}
					if want := int64(s.GiB) << 30; d.Status.CapacityBytes != want {
						errs = append(errs, fmt.Errorf("ZFSBlockDevice %s: capacityBytes %d, want %d", d.Name, d.Status.CapacityBytes, want))
					}
					checked = append(checked, fmt.Sprintf("%s %s: SMARTAvailable Read, smartHealth %s, capacityBytes %d",
						m.Name, d.Name, d.Status.SMARTHealth, d.Status.CapacityBytes))
				}
			}
			return errors.Join(errs...)
		})
		for _, s := range checked {
			c.Logf("%s", s)
		}
	})

	l.Item(t, "pool-preview", 2*time.Minute, func(c *labtest.C) {
		var tank zfsv1.ZFSPool
		if err := zfslab.ReadFixture(zfsFixture("pool-tank.yaml"), &tank); err != nil {
			c.Fatalf("%v", err)
		}
		want, err := zfslab.PoolCreateCLI(tank.Spec)
		if err != nil {
			c.Fatalf("%v", err)
		}
		out := zfsCtl(c, "zfs", "preview", "-f", zfsPush(c, "pool-tank.yaml"))
		c.Artifact("pool-tank-preview.txt", []byte(out))
		p, err := zfslab.ParsePreview(out)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if p.Header != "ZFSPool tank on node1" {
			c.Errorf("preview header %q, want \"ZFSPool tank on node1\"", p.Header)
		}
		if len(p.Commands) != 1 || p.Commands[0] != want {
			c.Errorf("preview commands %q, want [%q]", p.Commands, want)
		}
		if b := p.Blocks(); len(b) > 0 || p.Blocked {
			c.Errorf("preview is blocked: %+v", b)
		}
		if p.ConfirmName != "tank" {
			c.Errorf("preview confirm name %q, want tank", p.ConfirmName)
		}
	})

	l.Item(t, "pool-mirror-apply", 10*time.Minute, func(c *labtest.C) {
		zfsApply(c, "pool-tank.yaml", "tank")
		var leaves []zexec.Vdev
		zfsWait(c, "zpool status tank ONLINE", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			ps, err := zexec.ZpoolStatus(ctx, zfslab.Runner(l.Node1.Run), "tank")
			if err != nil {
				return err
			}
			if len(ps) != 1 || ps[0].State != "ONLINE" {
				return fmt.Errorf("zpool status tank: %+v", ps)
			}
			leaves = ps[0].Root.Leaves()
			return nil
		})
		ps, err := zexec.ZpoolStatus(c.Ctx(), zfslab.Runner(l.Node1.Run), "tank")
		if err != nil || len(ps) != 1 {
			c.Fatalf("zpool status tank: %v %+v", err, ps)
		}
		for _, s := range labenv.Node1.Spares[:2] {
			if v, ok := zfslab.LeafBySerial(ps[0].Root, s.Serial); !ok || v.State != "ONLINE" {
				c.Errorf("tank has no ONLINE leaf for %s: %+v", s.Serial, leaves)
			}
		}
		var pool zfsv1.ZFSPool
		zfsWait(c, "ZFSPool tank Ready", 4*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfspools", "", "tank", &pool); err != nil {
				return err
			}
			if pool.Status.Health != "ONLINE" {
				return fmt.Errorf("health %q", pool.Status.Health)
			}
			return zfsCond(pool.Status.Conditions, agent.CondReady, "Online")
		})
		// Two reconciles after the create: the desired-state check,
		// (*Agent).desiredPool in pkg/zfs/agent/desired.go, must see both
		// disks in the pool.
		err = labenv.Eventually(c.Ctx(), 3*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfspools", "", "tank", &pool); err != nil {
				return err
			}
			return zfsCond(pool.Status.Conditions, agent.CondReconciled, "InSync")
		})
		if err != nil {
			c.Errorf("ZFSPool tank never reconciled InSync: %v", err)
		}
	})

	l.Item(t, "dataset-properties", 10*time.Minute, func(c *labtest.C) {
		zfsApply(c, "dataset-data.yaml", "tank/data")
		var props map[string]zfslab.Prop
		zfsWait(c, "tank/data with zstd, 1M and atime off", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			out, err := l.Node1.Run(ctx, "zfs get -H -o property,value,source compression,recordsize,atime tank/data")
			if err != nil {
				return err
			}
			props, err = zfslab.ParseZFSGet(out)
			return err
		})
		for prop, want := range map[string]string{"compression": "zstd", "recordsize": "1M", "atime": "off"} {
			if got := props[prop]; got.Value != want || got.Source != "local" {
				c.Errorf("tank/data %s = %q (source %q), want %q (local)", prop, got.Value, got.Source, want)
			}
		}
		var ds zfsv1.ZFSDataset
		zfsWait(c, "ZFSDataset tank-data Ready", 4*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsdatasets", "", "tank-data", &ds); err != nil {
				return err
			}
			return zfsCond(ds.Status.Conditions, agent.CondReady, "Exists")
		})
	})

	l.Item(t, "datasets-mounted", 5*time.Minute, func(c *labtest.C) {
		var missing []string
		for _, ds := range []string{"tank", "tank/data"} {
			if zfsHostProp(c, l.Node1, "mounted", ds) != "yes" {
				missing = append(missing, ds)
			}
		}
		if len(missing) == 0 {
			return
		}
		c.Errorf("%s not mounted on node1 after the agent created them (a Z11 regression, and a lab risk: phases 4 and 5 need the mounts): "+
			"the agent must run zfs in the host mount namespace (pkg/platform/zfs.go --host-root, cmd/booty-zfs-agent hostRunner, "+
			"pkg/zfs/exec/runner.go HostRunner with Chroot and Nsenter)", strings.Join(missing, " and "))
		for _, line := range zfsMountOnHost(c, "tank", "tank/data") {
			c.Logf("%s", line)
		}
	})

	l.Item(t, "scrub-job", 20*time.Minute, func(c *labtest.C) {
		fill := path.Join(zfsMountpoint(c, "tank/data"), p3FillFile)
		c.Logf("writing %d MiB to %s", p3FillMiB, fill)
		zfsSh(c, l.Node1, fmt.Sprintf("dd if=/dev/urandom of=%s bs=1M count=%d status=none && sync", labenv.ShellQuote(fill), p3FillMiB))
		ns, name := zfsJobCreate(c, "pool.scrub", "--target", "ZFSPool/tank", "--confirm", "tank")
		scrubNS, scrubJob = ns, name
		var job zfsv1.ZFSJob
		zfsWait(c, "scrub job Running with progress", 5*time.Minute, 2*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsjobs", ns, name, &job); err != nil {
				return err
			}
			if job.Status.Phase != zfsv1.JobRunning || job.Status.ProgressPct == "" {
				return fmt.Errorf("phase %q progress %q message %q", job.Status.Phase, job.Status.ProgressPct, job.Status.Message)
			}
			return nil
		})
		if _, err := strconv.ParseFloat(job.Status.ProgressPct, 64); err != nil {
			c.Errorf("progressPct %q: %v", job.Status.ProgressPct, err)
		}
		if job.Status.RenderedCLI != "zpool scrub tank" {
			c.Errorf("renderedCli %q, want \"zpool scrub tank\"", job.Status.RenderedCLI)
		}
		var viaCLI zfsv1.ZFSJob
		if err := zfslab.DecodeYAML([]byte(zfsCtl(c, "zfs", "get", "jobs", ns, name)), &viaCLI); err != nil {
			c.Errorf("bootyctl zfs get jobs %s %s: %v", ns, name, err)
		} else if viaCLI.Spec.Action != "pool.scrub" || viaCLI.Status.ProgressPct == "" {
			c.Errorf("bootyctl zfs get jobs: action %q progressPct %q", viaCLI.Spec.Action, viaCLI.Status.ProgressPct)
		}
		ps, err := zexec.ZpoolStatus(c.Ctx(), zfslab.Runner(l.Node1.Run), "tank")
		if err != nil || len(ps) != 1 {
			c.Fatalf("zpool status tank: %v %+v", err, ps)
		}
		if s := ps[0].Scan; s == nil || s.Function != "SCRUB" || job.Status.StartTime == nil || (!s.Active() && s.EndTime.V < job.Status.StartTime.Unix()) {
			c.Errorf("zpool status tank shows no scrub since the job started: %+v", s)
		}
		zfsWait(c, "ScrubStart Event for ZFSPool tank", 3*time.Minute, 10*time.Second, func(ctx context.Context) error {
			out, err := l.Node1.Kubectl(ctx, "-n", agent.EventNamespace, "get", "events", "-o", "name",
				"--field-selector", "involvedObject.kind=ZFSPool,involvedObject.name=tank,reason=ScrubStart")
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) == "" {
				return fmt.Errorf("no ScrubStart Event in namespace %s", agent.EventNamespace)
			}
			return nil
		})
	})

	l.Item(t, "scrub-reattach", 45*time.Minute, func(c *labtest.C) {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if mp, err := l.Node1.Run(ctx, "zfs get -H -o value mountpoint tank/data"); err == nil {
				_, _ = l.Node1.Run(ctx, "rm -f "+labenv.ShellQuote(path.Join(strings.TrimSpace(mp), p3FillFile)))
			}
		}()
		if scrubJob == "" {
			c.Fatalf("item scrub-job did not create a scrub job")
		}
		var job zfsv1.ZFSJob
		if err := zfsGet(c.Ctx(), l, "zfsjobs", scrubNS, scrubJob, &job); err != nil {
			c.Fatalf("%v", err)
		}
		if job.Status.Phase != zfsv1.JobRunning {
			c.Fatalf("scrub job %s is %s (%s) before the agent restart; the spares' iotune cap did not slow the scrub enough",
				scrubJob, job.Status.Phase, job.Status.Message)
		}
		before, err := zexec.ZpoolStatus(c.Ctx(), zfslab.Runner(l.Node1.Run), "tank")
		if err != nil || len(before) != 1 || before[0].Scan == nil {
			c.Fatalf("zpool status tank: %v %+v", err, before)
		}
		old, _, err := zfsAgentPod(c.Ctx(), l, labenv.Node1.Name)
		if err != nil {
			c.Fatalf("%v", err)
		}
		zfsKubectl(c, "-n", zfsNS, "delete", "pod", old, "--wait=false")
		zfsWait(c, "a new Ready agent pod on node1", 10*time.Minute, 5*time.Second, func(ctx context.Context) error {
			name, ready, err := zfsAgentPod(ctx, l, labenv.Node1.Name)
			if err != nil {
				return err
			}
			if name == old || !ready {
				return fmt.Errorf("agent pod %s ready=%v", name, ready)
			}
			return nil
		})
		job = zfsJobDone(c, scrubNS, scrubJob, 30*time.Minute)
		if job.Status.Phase != zfsv1.JobSucceeded || job.Status.Message != "completed (re-attached after agent restart)" {
			c.Errorf("scrub job %s: %s %q, want Succeeded \"completed (re-attached after agent restart)\" (pkg/zfs/agent/reattach.go:90)",
				scrubJob, job.Status.Phase, job.Status.Message)
		}
		after, err := zexec.ZpoolStatus(c.Ctx(), zfslab.Runner(l.Node1.Run), "tank")
		if err != nil || len(after) != 1 || after[0].Scan == nil {
			c.Fatalf("zpool status tank: %v %+v", err, after)
		}
		if after[0].Scan.StartTime.V != before[0].Scan.StartTime.V {
			c.Errorf("the scrub restarted: start time %d, was %d", after[0].Scan.StartTime.V, before[0].Scan.StartTime.V)
		}
		if after[0].Scan.Active() || after[0].Scan.Errors.V != 0 {
			c.Errorf("scrub not finished cleanly: %+v", after[0].Scan)
		}
	})

	l.Item(t, "metrics", 10*time.Minute, func(c *labtest.C) {
		zfsWait(c, "booty_zfs metrics in Prometheus", 9*time.Minute, 15*time.Second, func(ctx context.Context) error {
			health, err := l.PromQuery(ctx, `booty_zfs_pool_health{node="node1",pool="tank",state="ONLINE"}`)
			if err != nil {
				return err
			}
			if len(health) != 1 || health[0].Value != 1 {
				return fmt.Errorf("booty_zfs_pool_health ONLINE for tank: %+v", health)
			}
			for _, n := range []string{labenv.Node1.Name, labenv.Node2.Name} {
				disks, err := l.PromQuery(ctx, fmt.Sprintf(`booty_zfs_disk_info{node=%q}`, n))
				if err != nil {
					return err
				}
				if len(disks) == 0 {
					return fmt.Errorf("no booty_zfs_disk_info for %s", n)
				}
			}
			return nil
		})
	})

	l.Item(t, "degraded-alert", 30*time.Minute, func(c *labtest.C) {
		ps, err := zexec.ZpoolStatus(c.Ctx(), zfslab.Runner(l.Node1.Run), "tank")
		if err != nil || len(ps) != 1 {
			c.Fatalf("zpool status tank: %v", err)
		}
		serial := labenv.Node1.Spares[1].Serial
		leaf, ok := zfslab.LeafBySerial(ps[0].Root, serial)
		if !ok {
			c.Fatalf("tank has no leaf for %s", serial)
		}
		guid := zfslab.VdevGUID(leaf)
		online := func(ctx context.Context) error {
			_, err := l.Node1.Run(ctx, "zpool online tank "+guid)
			return err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = online(ctx)
		}()
		zfsSh(c, l.Node1, "zpool offline tank "+guid)
		start := time.Now()
		labels := map[string]string{"node": labenv.Node1.Name, "pool": "tank"}
		zfsWait(c, "ZFSPoolDegraded firing", 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
			alerts, err := l.PromAlerts(ctx)
			if err != nil {
				return err
			}
			if !zfslab.FiringAlert(alerts, "ZFSPoolDegraded", labels) {
				return fmt.Errorf("ZFSPoolDegraded %v not firing", labels)
			}
			return nil
		})
		took := time.Since(start).Round(time.Second)
		c.Logf("ZFSPoolDegraded fired %s after zpool offline", took)
		if took > 8*time.Minute {
			c.Errorf("ZFSPoolDegraded fired after %s, want within 8m (for: 5m plus scrape and evaluation)", took)
		}
		if err := online(c.Ctx()); err != nil {
			c.Fatalf("%v", err)
		}
		zfsWait(c, "tank ONLINE again", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			ps, err := zexec.ZpoolStatus(ctx, zfslab.Runner(l.Node1.Run), "tank")
			if err != nil {
				return err
			}
			if len(ps) != 1 {
				return fmt.Errorf("zpool status tank: %d pools", len(ps))
			}
			if ps[0].State != "ONLINE" || ps[0].Scan.Active() {
				return fmt.Errorf("tank %s, resilvering %v", ps[0].State, ps[0].Scan.Active())
			}
			return nil
		})
		zfsWait(c, "ZFSPoolDegraded resolved", 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
			alerts, err := l.PromAlerts(ctx)
			if err != nil {
				return err
			}
			if zfslab.AlertPresent(alerts, "ZFSPoolDegraded", labels) {
				return fmt.Errorf("ZFSPoolDegraded %v still active", labels)
			}
			return nil
		})
	})

	l.Item(t, "snapshot-policy", 15*time.Minute, func(c *labtest.C) {
		defer zfsDelete(c, "zfssnapshotpolicies", zfsNS, "lab-frequent")
		zfsApply(c, "policy-frequent.yaml", "lab-frequent")
		var pol zfsv1.ZFSSnapshotPolicy
		zfsWait(c, "lab-frequent created 3 and pruned 1", 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfssnapshotpolicies", zfsNS, "lab-frequent", &pol); err != nil {
				return err
			}
			if pol.Status.SnapshotsCreated < 3 || pol.Status.SnapshotsPruned < 1 {
				return fmt.Errorf("created %d pruned %d", pol.Status.SnapshotsCreated, pol.Status.SnapshotsPruned)
			}
			return nil
		})
		owner := zfsNS + "/lab-frequent"
		zfsWait(c, "at most 2 lab-frequent snapshots on tank/data", 2*time.Minute, 10*time.Second, func(ctx context.Context) error {
			snaps, err := zexec.ListSnapshots(ctx, zfslab.Runner(l.Node1.Run), "tank/data", agent.PropPolicy)
			if err != nil {
				return err
			}
			mine := zfslab.PolicySnapshots(snaps, owner)
			if len(mine) < 1 || len(mine) > 2 {
				return fmt.Errorf("%d snapshots owned by %s, want 1 or 2: %+v", len(mine), owner, mine)
			}
			return nil
		})
	})

	l.Item(t, "encryption-setup", 10*time.Minute, func(c *labtest.C) {
		key := path.Join(zfsRemoteDir, "secure.key")
		zfsSh(c, l.Node1, fmt.Sprintf("mkdir -p -m 0700 %[1]s && umask 077 && { test -s %[2]s || od -An -tx1 -N32 /dev/urandom | tr -d ' \\n' > %[2]s; } && "+
			"%[3]s -n %[4]s create secret generic lab-secure-key --from-file=key=%[2]s --dry-run=client -o yaml | %[3]s apply -f -",
			zfsRemoteDir, key, zfsK0s, zfsNS))
		zfsApply(c, "dataset-secure.yaml", "tank/secure")
		var ds zfsv1.ZFSDataset
		zfsWait(c, "ZFSDataset tank-secure keyStatus available", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsdatasets", "", "tank-secure", &ds); err != nil {
				return err
			}
			if ds.Status.KeyStatus != "available" {
				return fmt.Errorf("keyStatus %q", ds.Status.KeyStatus)
			}
			return nil
		})
		if got := zfsHostProp(c, l.Node1, "keystatus", "tank/secure"); got != "available" {
			c.Errorf("tank/secure keystatus %q on node1, want available", got)
		}
		if zfsHostProp(c, l.Node1, "mounted", "tank/secure") != "yes" {
			c.Errorf("tank/secure not mounted on node1 after the agent created it (see item datasets-mounted)")
			for _, line := range zfsMountOnHost(c, "tank/secure") {
				c.Logf("%s", line)
			}
		}
		marker := path.Join(zfsMountpoint(c, "tank/secure"), "marker")
		zfsSh(c, l.Node1, fmt.Sprintf("printf %%s %s > %s && sync", zfsSecureMarker, labenv.ShellQuote(marker)))
	})

	l.Item(t, "reboot-pool-imported", 30*time.Minute, func(c *labtest.C) {
		const bootID = "cat /proc/sys/kernel/random/boot_id"
		old := strings.TrimSpace(zfsSh(c, l.Node1, bootID))
		_, _ = l.Node1.Run(c.Ctx(), "systemctl --no-block reboot")
		zfsWait(c, "node1 back with a new boot id", 15*time.Minute, 10*time.Second, func(ctx context.Context) error {
			id, err := l.Node1.Run(ctx, bootID)
			if err != nil {
				return err
			}
			if strings.TrimSpace(id) == old {
				return fmt.Errorf("boot id still %s", old)
			}
			return nil
		})
		zfsWait(c, "node1 Ready, its agent Ready and Booty answering", 10*time.Minute, 10*time.Second, func(ctx context.Context) error {
			st, err := l.Node1.Kubectl(ctx, "get", "node", labenv.Node1.Name, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
			if err != nil {
				return err
			}
			if st != "True" {
				return fmt.Errorf("node1 Ready=%q", st)
			}
			if _, ready, err := zfsAgentPod(ctx, l, labenv.Node1.Name); err != nil || !ready {
				return fmt.Errorf("agent pod on node1 ready=%v: %v", ready, err)
			}
			_, err = l.Node1.Bootyctl(ctx, "zfs", "list", "pools")
			return err
		})
		if _, err := l.Node1.Run(c.Ctx(), "zpool list -H -o name tank"); err != nil {
			c.Errorf("pool tank was not imported at boot: %v", err)
			zfsSh(c, l.Node1, "zpool import -d "+zfslab.ByIDDir+" tank")
		}
		var pool zfsv1.ZFSPool
		zfsWait(c, "ZFSPool tank ONLINE after the reboot", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfspools", "", "tank", &pool); err != nil {
				return err
			}
			if pool.Status.Health != "ONLINE" {
				return fmt.Errorf("health %q", pool.Status.Health)
			}
			return nil
		})
		for _, line := range zfsMountOnHost(c, "tank", "tank/data") {
			c.Logf("after the reboot: %s", line)
		}
	})

	l.Item(t, "encryption-locked-after-reboot", 10*time.Minute, func(c *labtest.C) {
		if got := zfsHostProp(c, l.Node1, "keystatus", "tank/secure"); got != "unavailable" {
			c.Errorf("tank/secure keystatus %q after the reboot, want unavailable (no auto-unlock, Z1)", got)
		}
		var ds zfsv1.ZFSDataset
		zfsWait(c, "ZFSDataset tank-secure keyStatus unavailable", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsdatasets", "", "tank-secure", &ds); err != nil {
				return err
			}
			if ds.Status.KeyStatus != "unavailable" {
				return fmt.Errorf("keyStatus %q", ds.Status.KeyStatus)
			}
			return nil
		})
	})

	l.Item(t, "encryption-unlock-job", 15*time.Minute, func(c *labtest.C) {
		ns, name := zfsJobCreate(c, "dataset.unlock", "--target", "ZFSDataset/tank-secure", "--confirm", "tank/secure")
		job := zfsJobDone(c, ns, name, 10*time.Minute)
		if job.Status.Phase != zfsv1.JobSucceeded {
			c.Errorf("dataset.unlock job %s: %s %q", name, job.Status.Phase, job.Status.Message)
		}
		if got := zfsHostProp(c, l.Node1, "keystatus", "tank/secure"); got != "available" {
			c.Fatalf("tank/secure keystatus %q after the unlock job, want available", got)
		}
		var ds zfsv1.ZFSDataset
		zfsWait(c, "ZFSDataset tank-secure keyStatus available", 3*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsdatasets", "", "tank-secure", &ds); err != nil {
				return err
			}
			if ds.Status.KeyStatus != "available" {
				return fmt.Errorf("keyStatus %q", ds.Status.KeyStatus)
			}
			return nil
		})
		if zfsHostProp(c, l.Node1, "mounted", "tank/secure") != "yes" {
			c.Errorf("tank/secure not mounted on node1 after the unlock job (it runs zfs mount, pkg/zfs/plan/job.go:430-432)")
			for _, line := range zfsMountOnHost(c, "tank/secure") {
				c.Logf("%s", line)
			}
		}
		marker := path.Join(zfsMountpoint(c, "tank/secure"), "marker")
		if got := zfsSh(c, l.Node1, "cat "+labenv.ShellQuote(marker)); got != zfsSecureMarker {
			c.Errorf("%s holds %q, want %q", marker, got, zfsSecureMarker)
		}
	})

	l.Item(t, "replication-full", 20*time.Minute, func(c *labtest.C) {
		zfsApply(c, "pool-backup.yaml", "backup")
		var backup zfsv1.ZFSPool
		zfsWait(c, "ZFSPool backup ONLINE on node2", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfspools", "", "backup", &backup); err != nil {
				return err
			}
			if backup.Status.Health != "ONLINE" {
				return fmt.Errorf("health %q", backup.Status.Health)
			}
			return nil
		})
		priv := path.Join(zfsRemoteDir, "repl_ed25519")
		zfsSh(c, l.Node1, fmt.Sprintf("test -f %[1]s || ssh-keygen -q -t ed25519 -N '' -C booty-lab-zfs-repl -f %[1]s", priv))
		pub := strings.TrimSpace(zfsSh(c, l.Node1, "cat "+priv+".pub"))
		zfsSh(c, l.Node2, fmt.Sprintf("mkdir -p -m 0700 /root/.ssh && { grep -qxF %[1]s /root/.ssh/authorized_keys 2>/dev/null || printf '%%s\\n' %[1]s >> /root/.ssh/authorized_keys; }",
			labenv.ShellQuote(pub)))
		ip := zfsNodeIP(c, labenv.Node2.Name)
		c.Logf("the agent reaches node2 at its InternalIP %s (pkg/zfs/agent/cluster.go:116-133); docs/zfs.md's replication Secret example runs ssh-keyscan against the host name", ip)
		line, err := zfslab.HostKeyLine(zfsSh(c, l.Node1, "ssh-keyscan -t ed25519 "+ip+" 2>/dev/null"), ip, "ssh-ed25519")
		if err != nil {
			c.Fatalf("%v", err)
		}
		zfsSecretFromFiles(c, "lab-repl-ssh", priv, line, "known_hosts")
		zfsSh(c, l.Node1, fmt.Sprintf("dd if=/dev/urandom of=%s bs=1M count=32 status=none && sync",
			labenv.ShellQuote(path.Join(zfsMountpoint(c, "tank/data"), "p3-repl-1.bin"))))
		zfsApply(c, "pipeline-node2.yaml", "lab-node2")
		p := zfsPipelineRun(c, "lab-node2", 10*time.Minute)
		if p.Status.LastTransferBytes < 32<<20 {
			c.Errorf("full send of tank/data sent %d bytes, want at least 32 MiB", p.Status.LastTransferBytes)
		}
		replFull = p.Status.LastTransferBytes
		snaps, err := zexec.ListSnapshots(c.Ctx(), zfslab.Runner(l.Node2.Run), "backup/tank-data", "")
		if err != nil {
			c.Fatalf("node2: %v", err)
		}
		if len(zfslab.ReplSnapshots(snaps, "lab-node2")) == 0 {
			c.Errorf("backup/tank-data on node2 has no lab-node2 replication snapshot: %+v", snaps)
		}
	})

	l.Item(t, "replication-incremental", 10*time.Minute, func(c *labtest.C) {
		if replFull == 0 {
			c.Fatalf("item replication-full did not record a full send")
		}
		var p zfsv1.ZFSReplicationPipeline
		if err := zfsGet(c.Ctx(), l, "zfsreplicationpipelines", zfsNS, "lab-node2", &p); err != nil {
			c.Fatalf("%v", err)
		}
		zfsSh(c, l.Node1, fmt.Sprintf("dd if=/dev/urandom of=%s bs=1M count=2 status=none && sync",
			labenv.ShellQuote(path.Join(zfsMountpoint(c, "tank/data"), "p3-repl-2.bin"))))
		// Every run after the write is incremental; the first one carries
		// the 2 MiB. Watch each run (the schedule is every minute).
		seen := map[string]int64{}
		prev := p.Status.LastSnapshot
		zfsWait(c, "an incremental run with the new 2 MiB", 6*time.Minute, 5*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsreplicationpipelines", zfsNS, "lab-node2", &p); err != nil {
				return err
			}
			st := p.Status
			if st.State == agent.ReplIdle && st.LastSnapshot != prev {
				seen[st.LastSnapshot] = st.LastTransferBytes
			}
			for _, b := range seen {
				if b >= 1<<20 && b < replFull/2 {
					return nil
				}
			}
			return fmt.Errorf("state %q, runs since the write: %v (want one between 1 MiB and %d bytes)", st.State, seen, replFull/2)
		})
		if err := zfsCond(p.Status.Conditions, agent.CondReady, "Replicated"); err != nil {
			c.Errorf("pipeline lab-node2: %v", err)
		}
		snaps, err := zexec.ListSnapshots(c.Ctx(), zfslab.Runner(l.Node2.Run), "backup/tank-data", "")
		if err != nil {
			c.Fatalf("node2: %v", err)
		}
		if n := len(zfslab.ReplSnapshots(snaps, "lab-node2")); n < 2 {
			c.Errorf("backup/tank-data on node2 has %d lab-node2 snapshots, want 2 (replKeep)", n)
		}
	})

	l.Item(t, "replication-known-hosts-refused", 10*time.Minute, func(c *labtest.C) {
		ip := zfsNodeIP(c, labenv.Node2.Name)
		good := strings.TrimSpace(zfsSh(c, l.Node1, "cat "+path.Join(zfsRemoteDir, "known_hosts")))
		fake := path.Join(zfsRemoteDir, "fake_ed25519")
		zfsSh(c, l.Node1, fmt.Sprintf("test -f %[1]s || ssh-keygen -q -t ed25519 -N '' -C booty-lab-fake-host -f %[1]s", fake))
		bad, err := zfslab.SwapHostKey(good, zfsSh(c, l.Node1, "cat "+fake+".pub"))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !strings.HasPrefix(bad, ip+" ") {
			c.Fatalf("known_hosts line %q is not for %s", bad, ip)
		}
		zfsSecretFromFiles(c, "lab-repl-ssh-bad", path.Join(zfsRemoteDir, "repl_ed25519"), bad, "known_hosts_bad")
		zfsApply(c, "pipeline-node2-bad.yaml", "lab-node2-bad")
		var p zfsv1.ZFSReplicationPipeline
		zfsWait(c, "pipeline lab-node2-bad Failed", 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsreplicationpipelines", zfsNS, "lab-node2-bad", &p); err != nil {
				return err
			}
			if p.Status.State != agent.ReplFailed {
				return fmt.Errorf("state %q", p.Status.State)
			}
			return nil
		})
		cond := meta.FindStatusCondition(p.Status.Conditions, agent.CondReady)
		if cond == nil || cond.Reason != "ReplicationFailed" || !zfslab.HostKeyRefused(cond.Message) {
			c.Errorf("pipeline lab-node2-bad Ready condition %+v, want ReplicationFailed from a refused host key", cond)
		}
		if _, err := l.Node2.Run(c.Ctx(), "zfs list -H -o name backup/tank-data-bad"); err == nil {
			c.Errorf("backup/tank-data-bad exists on node2 although the host key was refused")
		}
	})

	l.Item(t, "replication-cleanup", 5*time.Minute, func(c *labtest.C) {
		zfsDelete(c, "zfsreplicationpipelines", zfsNS, "lab-node2-bad")
		zfsDelete(c, "zfsreplicationpipelines", zfsNS, "lab-node2")
		for _, s := range []string{"lab-repl-ssh-bad", "lab-repl-ssh"} {
			zfsKubectl(c, "-n", zfsNS, "delete", "secret", s, "--ignore-not-found")
		}
		zfsSh(c, l.Node2, "sed -i '/ booty-lab-zfs-repl$/d' /root/.ssh/authorized_keys")
	})

	l.Item(t, "tpm2-tang", time.Minute, func(c *labtest.C) {
		c.Skipf("untested: node1 has no TPM (labenv.Node1.TPM=%v) and the lab runs no Tang server, so the tpm2 and tang-clevis key providers are not exercised", labenv.Node1.TPM)
	})
}

// zfsFixture is a fixture's path; the suite runs in e2e/lab.
func zfsFixture(name string) string { return filepath.Join("testdata", "zfs", name) }

// zfsPush copies a fixture to node1 for bootyctl and returns its path there.
func zfsPush(c *labtest.C, name string) string {
	l := c.Lab()
	zfsSh(c, l.Node1, "mkdir -p -m 0700 "+zfsRemoteDir)
	remote := path.Join(zfsRemoteDir, name)
	if err := l.Node1.CopyTo(c.Ctx(), zfsFixture(name), remote, 0o600); err != nil {
		c.Fatalf("%v", err)
	}
	return remote
}

// zfsCtl runs bootyctl on node1 and ends the item when it fails.
func zfsCtl(c *labtest.C, args ...string) string {
	out, err := c.Lab().Node1.Bootyctl(c.Ctx(), args...)
	if err != nil {
		c.Fatalf("bootyctl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// zfsKubectl runs kubectl on node1 and ends the item when it fails.
func zfsKubectl(c *labtest.C, args ...string) string {
	out, err := c.Lab().Node1.Kubectl(c.Ctx(), args...)
	if err != nil {
		c.Fatalf("kubectl %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// zfsSh runs a script on r and ends the item when it fails.
func zfsSh(c *labtest.C, r labenv.Remote, script string) string {
	out, err := r.Run(c.Ctx(), script)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return out
}

// zfsGet reads one ZFS object as JSON; ns is "" for the cluster-scoped
// kinds (pools, devices, datasets).
func zfsGet(ctx context.Context, l *labtest.Lab, plural, ns, name string, v any) error {
	args := []string{"get", plural + "." + zfsv1.GroupVersion.Group, name, "-o", "json"}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	out, err := l.Node1.Kubectl(ctx, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(out), v)
}

// zfsDelete deletes one namespaced ZFS object, ignoring a missing one.
func zfsDelete(c *labtest.C, plural, ns, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := c.Lab().Node1.Kubectl(ctx, "-n", ns, "delete", plural+"."+zfsv1.GroupVersion.Group, name, "--ignore-not-found"); err != nil {
		c.Errorf("delete %s %s/%s: %v", plural, ns, name, err)
	}
}

// zfsWait polls f and ends the item when it does not succeed in time.
func zfsWait(c *labtest.C, what string, timeout, interval time.Duration, f func(ctx context.Context) error) {
	if err := labenv.Eventually(c.Ctx(), timeout, interval, f); err != nil {
		c.Fatalf("%s: %v", what, err)
	}
}

// zfsCond checks that condition typ is True, with reason unless it is "".
func zfsCond(conds []metav1.Condition, typ, reason string) error {
	cond := meta.FindStatusCondition(conds, typ)
	if cond == nil {
		return fmt.Errorf("no %s condition", typ)
	}
	if cond.Status != metav1.ConditionTrue || (reason != "" && cond.Reason != reason) {
		return fmt.Errorf("%s is %s/%s (%s), want True/%s", typ, cond.Status, cond.Reason, cond.Message, reason)
	}
	return nil
}

// zfsApply pushes a fixture and runs `bootyctl zfs apply -f <fixture>
// --confirm <confirm>`, which must print "applied <Kind> <name>"
// (cmd/bootyctl/zfs.go:271).
func zfsApply(c *labtest.C, fixture, confirm string) {
	data, err := os.ReadFile(zfsFixture(fixture))
	if err != nil {
		c.Fatalf("%v", err)
	}
	var obj metav1.PartialObjectMetadata
	if err := zfslab.DecodeYAML(data, &obj); err != nil {
		c.Fatalf("%s: %v", fixture, err)
	}
	out := zfsCtl(c, "zfs", "apply", "-f", zfsPush(c, fixture), "--confirm", confirm)
	kind, name, err := zfslab.ParseApplied(out)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if kind != obj.Kind || name != obj.Name {
		c.Errorf("bootyctl zfs apply printed %s %s, want %s %s", kind, name, obj.Kind, obj.Name)
	}
}

// zfsJobCreate runs `bootyctl zfs job create args...` and returns the
// job's namespace and name.
func zfsJobCreate(c *labtest.C, args ...string) (ns, name string) {
	out := zfsCtl(c, append([]string{"zfs", "job", "create"}, args...)...)
	c.Logf("bootyctl zfs job create %s:\n%s", strings.Join(args, " "), out)
	ns, name, _, err := zfslab.ParseJobCreated(out)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return ns, name
}

// zfsJobDone waits until a ZFSJob reaches a terminal phase.
func zfsJobDone(c *labtest.C, ns, name string, timeout time.Duration) zfsv1.ZFSJob {
	var job zfsv1.ZFSJob
	zfsWait(c, "ZFSJob "+ns+"/"+name+" finished", timeout, 5*time.Second, func(ctx context.Context) error {
		if err := zfsGet(ctx, c.Lab(), "zfsjobs", ns, name, &job); err != nil {
			return err
		}
		switch job.Status.Phase {
		case zfsv1.JobSucceeded, zfsv1.JobFailed, zfsv1.JobCancelled:
			return nil
		}
		return fmt.Errorf("phase %q message %q", job.Status.Phase, job.Status.Message)
	})
	return job
}

// zfsHostProp reads one zfs property of a dataset on r.
func zfsHostProp(c *labtest.C, r labenv.Remote, prop, ds string) string {
	return strings.TrimSpace(zfsSh(c, r, "zfs get -H -o value "+prop+" "+labenv.ShellQuote(ds)))
}

// zfsMountpoint is a mounted dataset's mountpoint on node1.
func zfsMountpoint(c *labtest.C, ds string) string {
	l := c.Lab()
	if zfsHostProp(c, l.Node1, "mounted", ds) != "yes" {
		c.Fatalf("%s is not mounted on node1", ds)
	}
	return zfsHostProp(c, l.Node1, "mountpoint", ds)
}

// zfsMountOnHost mounts, parent first, the datasets that are not mounted
// on node1, from the host's own mount namespace. When the mount fails it
// moves tank's mountpoint to zfsHostMount and tries again. It returns one
// line per dataset it had to mount.
func zfsMountOnHost(c *labtest.C, datasets ...string) []string {
	l := c.Lab()
	var done []string
	for _, ds := range datasets {
		if zfsHostProp(c, l.Node1, "mounted", ds) == "yes" {
			continue
		}
		q := labenv.ShellQuote(ds)
		_, err := l.Node1.Run(c.Ctx(), "zfs mount "+q)
		if err == nil {
			done = append(done, ds+" was not mounted; zfs mount on the host mounted it")
			continue
		}
		zfsSh(c, l.Node1, "zfs set mountpoint="+zfsHostMount+" tank && { test \"$(zfs get -H -o value mounted "+q+")\" = yes || zfs mount "+q+"; }")
		done = append(done, fmt.Sprintf("%s was not mounted; zfs mount on the host failed (%v); mounted after zfs set mountpoint=%s tank", ds, err, zfsHostMount))
	}
	return done
}

// zfsAgentPod returns the agent pod on node and whether it is Ready.
func zfsAgentPod(ctx context.Context, l *labtest.Lab, node string) (string, bool, error) {
	out, err := l.Node1.Kubectl(ctx, "-n", zfsNS, "get", "pods", "-l", zfsAgentPods, "--field-selector", "spec.nodeName="+node, "-o", "json")
	if err != nil {
		return "", false, err
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name              string       `json:"name"`
				DeletionTimestamp *metav1.Time `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &pods); err != nil {
		return "", false, err
	}
	for _, p := range pods.Items {
		if p.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == "Ready" {
				return p.Metadata.Name, cond.Status == "True", nil
			}
		}
		return p.Metadata.Name, false, nil
	}
	return "", false, fmt.Errorf("no agent pod on %s", node)
}

// zfsDevice waits for the ZFSBlockDevice of a spare, found by node and
// by-id path through `bootyctl zfs list devices --json`.
func zfsDevice(c *labtest.C, node, serial string, timeout time.Duration) zfsv1.ZFSBlockDevice {
	var found zfsv1.ZFSBlockDevice
	zfsWait(c, "ZFSBlockDevice for "+serial+" on "+node, timeout, 10*time.Second, func(ctx context.Context) error {
		devs, err := zfsDevices(ctx, c.Lab())
		if err != nil {
			return err
		}
		found, err = zfsSpareDevice(devs, node, serial)
		return err
	})
	return found
}

// zfsDevices lists the ZFSBlockDevices with `bootyctl zfs list devices --json`.
func zfsDevices(ctx context.Context, l *labtest.Lab) ([]zfsv1.ZFSBlockDevice, error) {
	out, err := l.Node1.Bootyctl(ctx, "zfs", "list", "devices", "--json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []zfsv1.ZFSBlockDevice `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// zfsSpareDevice finds the ZFSBlockDevice of a spare by node and by-id path.
func zfsSpareDevice(devs []zfsv1.ZFSBlockDevice, node, serial string) (zfsv1.ZFSBlockDevice, error) {
	for _, d := range devs {
		if d.Spec.NodeName == node && path.Base(d.Spec.ByIDPath) == zfslab.ByIDName(serial) {
			return d, nil
		}
	}
	return zfsv1.ZFSBlockDevice{}, fmt.Errorf("no device with by-id path %s on %s among %d", zfslab.ByIDPath(serial), node, len(devs))
}

// zfsNodeIP is a node's InternalIP, the address the agent sends to.
func zfsNodeIP(c *labtest.C, node string) string {
	ip := strings.TrimSpace(zfsKubectl(c, "get", "node", node, "-o", `jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`))
	if ip == "" {
		c.Fatalf("node %s has no InternalIP", node)
	}
	return ip
}

// zfsSecretFromFiles writes knownHosts to <zfsRemoteDir>/<hostsFile> on
// node1 and creates or replaces the ssh Secret the agent reads
// (ssh-privatekey and known_hosts, pkg/zfs/agent/replication.go).
func zfsSecretFromFiles(c *labtest.C, secret, privKey, knownHosts, hostsFile string) {
	hosts := path.Join(zfsRemoteDir, hostsFile)
	zfsSh(c, c.Lab().Node1, fmt.Sprintf("umask 077 && printf '%%s\\n' %[1]s > %[2]s && "+
		"%[3]s -n %[4]s create secret generic %[5]s --from-file=ssh-privatekey=%[6]s --from-file=known_hosts=%[2]s --dry-run=client -o yaml | %[3]s apply -f -",
		labenv.ShellQuote(knownHosts), hosts, zfsK0s, zfsNS, secret, privKey))
}

// zfsPipelineRun waits until a pipeline has replicated at least once and
// its last run left it Idle and Ready/Replicated.
func zfsPipelineRun(c *labtest.C, name string, timeout time.Duration) zfsv1.ZFSReplicationPipeline {
	var p zfsv1.ZFSReplicationPipeline
	zfsWait(c, "pipeline "+name+" replicated", timeout, 10*time.Second, func(ctx context.Context) error {
		if err := zfsGet(ctx, c.Lab(), "zfsreplicationpipelines", zfsNS, name, &p); err != nil {
			return err
		}
		if p.Status.State != agent.ReplIdle || p.Status.LastSnapshot == "" {
			msg := ""
			if cond := meta.FindStatusCondition(p.Status.Conditions, agent.CondReady); cond != nil {
				msg = cond.Message
			}
			return fmt.Errorf("state %q last snapshot %q: %s", p.Status.State, p.Status.LastSnapshot, msg)
		}
		return zfsCond(p.Status.Conditions, agent.CondReady, "Replicated")
	})
	return p
}
