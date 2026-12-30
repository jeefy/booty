//go:build lab

package lab_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/zfs/agent"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/guard"
	"github.com/jeefy/booty/pkg/zfs/service"
)

const (
	// p5Dataset is phase 3's tank/data (dataset-data.yaml) and p5Object
	// its ZFSDataset.
	p5Dataset = "tank/data"
	p5Object  = "tank-data"
	// p5SnapA and p5SnapB are the snapshots item setup takes of p5Dir.
	p5SnapA = "lab-p5-a"
	p5SnapB = "lab-p5-b"
	p5Dir   = "p5"
	// p5RandBytes of random data are downloaded and checksummed.
	p5RandBytes = 1 << 20
	// p5BigBytes is a sparse file above the agent's download limit,
	// agent.DefaultMaxFileBytes (64 MiB, pkg/zfs/agent/browse.go:25).
	p5BigBytes = 80 << 20
	// p5WrongConfirm is a typed confirmation that does not match tank/data.
	p5WrongConfirm = "tank/wrong"
	// p5GitOps* is the ZFSDataset `bootyctl zfs apply --gitops` commits.
	p5GitOpsFixture = "dataset-gitops.yaml"
	p5GitOpsName    = "tank-gitops"
	p5GitOpsPath    = "tank/gitops"
	// p5GitOpsChange is tank-gitops with one more label, applied without
	// --gitops once Argo CD manages the object.
	p5GitOpsChange = "dataset-gitops-change.yaml"
	// p5JobFixture is a rollback ZFSJob with p5WrongConfirm that kubectl
	// creates behind the server's back, for the agent's own check.
	p5JobFixture = "job-rollback-wrong-confirm.yaml"
	p5JobName    = "lab-p5-wrong-confirm"
	// p5Spec holds the web UI tests; LAB_ZFS_UI selects one per item.
	p5Spec = "specs/zfs.spec.ts"
)

// phase5ZFSAPI covers Z6 on node1's tank/data: the snapshot API through
// bootyctl, a rollback dry run, the typed confirmation on the server and
// on the agent, a GitOps commit that Argo CD applies, and the web UI's
// ZFS page. It leaves node2 alone: phase 6 drains it (spec §4.7).
func phase5ZFSAPI(t *testing.T, l *labtest.Lab) {
	var mp string // tank/data's mountpoint on node1, set by setup
	// jobNS/jobName is the scrub ZFSJob item job-progress-pct creates.
	var jobNS, jobName string
	needJob := func(c *labtest.C) {
		if jobName == "" {
			c.Fatalf("item job-progress-pct did not create a scrub job")
		}
	}
	need := func(c *labtest.C) {
		if mp == "" {
			c.Fatalf("item setup did not finish")
		}
	}

	l.Item(t, "setup", 10*time.Minute, func(c *labtest.C) {
		for _, line := range zfsMountOnHost(c, "tank", p5Dataset) {
			c.Logf("%s", line)
		}
		m := zfsMountpoint(c, p5Dataset)
		ds, dir := labenv.ShellQuote(p5Dataset), labenv.ShellQuote(path.Join(m, p5Dir))
		zfsSh(c, l.Node1, fmt.Sprintf(`set -euo pipefail
for s in %[3]s %[4]s; do
  if zfs list -H -o name %[1]s@$s >/dev/null 2>&1; then zfs destroy %[1]s@$s; fi
done
rm -rf %[2]s
mkdir -p %[2]s/sub
printf 'a\n' >%[2]s/hello.txt
printf 'removed\n' >%[2]s/removed.txt
head -c %[5]d /dev/urandom >%[2]s/rand.bin
sync
zfs snapshot %[1]s@%[3]s
printf 'b\n' >>%[2]s/hello.txt
printf 'new\n' >%[2]s/new.txt
rm %[2]s/removed.txt
truncate -s %[6]d %[2]s/big.bin
sync
zfs snapshot %[1]s@%[4]s
printf 'live\n' >%[2]s/live.txt
sync
`, ds, dir, p5SnapA, p5SnapB, p5RandBytes, p5BigBytes))
		mp = m
		// The first snapshot request makes Booty create the agents' browse
		// token Secret; the agents answer 503 until the kubelet syncs it in.
		tries, err := zfslab.WaitBrowseToken(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			_, err := l.Node1.Bootyctl(ctx, "zfs", "snapshots", "list", p5Dataset)
			return err
		})
		switch {
		case errors.Is(err, zfslab.ErrBrowseToken):
			c.Fatalf("%v", err)
		case err != nil:
			c.Logf("browse token in place after %d tries; snapshots list: %v", tries, err)
		default:
			c.Logf("browse token in place after %d tries", tries)
		}
	})

	l.Item(t, "snapshots-list", 5*time.Minute, func(c *labtest.C) {
		need(c)
		var got zfslab.SnapshotList
		p5YAML(c, &got, "zfs", "snapshots", "list", p5Dataset)
		host, err := zexec.ListSnapshots(c.Ctx(), zfslab.Runner(l.Node1.Run), p5Dataset, "")
		if err != nil {
			c.Fatalf("zfs list snapshots on node1: %v", err)
		}
		if want := zfslab.SnapshotKeys(host); got.Dataset != p5Dataset || !slices.Equal(got.Keys(), want) {
			c.Errorf("bootyctl zfs snapshots list %s = %s %q, want %s %q (zfs list on node1)", p5Dataset, got.Dataset, got.Keys(), p5Dataset, want)
		}
		names := make([]string, 0, len(got.Snapshots))
		for _, s := range got.Snapshots {
			names = append(names, s.Name)
		}
		if a, b := slices.Index(names, p5SnapA), slices.Index(names, p5SnapB); a < 0 || b < a {
			c.Errorf("snapshots %v lack %s before %s", names, p5SnapA, p5SnapB)
		}
	})

	l.Item(t, "snapshots-browse", 5*time.Minute, func(c *labtest.C) {
		need(c)
		rand, big := fmt.Sprintf("file %d", p5RandBytes), fmt.Sprintf("file %d", p5BigBytes)
		for _, tc := range []struct {
			snap string
			want map[string]string
		}{
			{p5SnapA, map[string]string{"hello.txt": "file 2", "removed.txt": "file 8", "rand.bin": rand, "sub": "dir"}},
			{p5SnapB, map[string]string{"hello.txt": "file 4", "new.txt": "file 4", "rand.bin": rand, "big.bin": big, "sub": "dir"}},
		} {
			var got zfslab.Listing
			p5YAML(c, &got, "zfs", "snapshots", "browse", p5Dataset, tc.snap, p5Dir)
			if got.Path != "/"+p5Dir || got.Truncated || !maps.Equal(got.Summary(), tc.want) {
				c.Errorf("browse %s@%s %s = path %q, truncated %t, entries %v; want path %q, not truncated, entries %v",
					p5Dataset, tc.snap, p5Dir, got.Path, got.Truncated, got.Summary(), "/"+p5Dir, tc.want)
			}
		}
	})

	l.Item(t, "snapshots-download", 5*time.Minute, func(c *labtest.C) {
		need(c)
		if got := zfsCtl(c, "zfs", "snapshots", "download", p5Dataset, p5SnapA, p5Dir+"/hello.txt", "-o", "-"); got != "a\n" {
			c.Errorf("download %s@%s %s/hello.txt -o - printed %q, want %q", p5Dataset, p5SnapA, p5Dir, got, "a\n")
		}
		out := path.Join(zfsRemoteDir, "p5-rand.bin")
		zfsSh(c, l.Node1, "mkdir -p -m 0700 "+zfsRemoteDir+" && rm -f "+labenv.ShellQuote(out))
		zfsCtl(c, "zfs", "snapshots", "download", p5Dataset, p5SnapA, p5Dir+"/rand.bin", "-o", out)
		sums, err := zfslab.Digests(zfsSh(c, l.Node1, fmt.Sprintf("set -euo pipefail\ntrap 'rm -f %[1]s' EXIT\nsha256sum -- %[1]s %[2]s",
			labenv.ShellQuote(out), labenv.ShellQuote(path.Join(mp, p5Dir, "rand.bin")))))
		if err != nil || len(sums) != 2 || sums[0] != sums[1] {
			c.Errorf("sha256 of the downloaded rand.bin and the live one: %v (%v), want two equal sums", sums, err)
		}
	})

	l.Item(t, "snapshots-download-413", 5*time.Minute, func(c *labtest.C) {
		need(c)
		out := labenv.ShellQuote(path.Join(zfsRemoteDir, "p5-big.bin"))
		zfsSh(c, l.Node1, "mkdir -p -m 0700 "+zfsRemoteDir+" && rm -f "+out)
		_, err := l.Node1.Bootyctl(c.Ctx(), "zfs", "snapshots", "download", p5Dataset, p5SnapB, p5Dir+"/big.bin", "-o", path.Join(zfsRemoteDir, "p5-big.bin"))
		want := fmt.Sprintf("(413): %s/big.bin is %d bytes; the download limit is %d", p5Dir, p5BigBytes, agent.DefaultMaxFileBytes)
		switch {
		case err == nil:
			c.Errorf("downloading the %d-byte big.bin succeeded, want 413", p5BigBytes)
		case !strings.Contains(err.Error(), want):
			c.Errorf("download error %q lacks %q", err, want)
		}
		if left := zfsSh(c, l.Node1, "if test -e "+out+"; then echo present; rm -f "+out+"; fi"); strings.TrimSpace(left) != "" {
			c.Errorf("the refused download left %s on node1", out)
		}
	})

	l.Item(t, "snapshots-diff", 5*time.Minute, func(c *labtest.C) {
		need(c)
		p := func(name string) string { return path.Join(p5Dir, name) }
		for _, tc := range []struct {
			from, to string
			want     map[string]string
			absent   []string
		}{
			{p5SnapA, p5SnapB,
				map[string]string{p5Dir: "M/", p("hello.txt"): "MF", p("removed.txt"): "-F", p("new.txt"): "+F", p("big.bin"): "+F"},
				[]string{p("rand.bin"), p("sub"), p("live.txt")}},
			{p5SnapB, "",
				map[string]string{p("live.txt"): "+F"},
				[]string{p("hello.txt"), p("new.txt"), p("big.bin"), p("rand.bin")}},
		} {
			args := []string{"zfs", "snapshots", "diff", p5Dataset, tc.from}
			if tc.to != "" {
				args = append(args, tc.to)
			}
			var d zfslab.Diff
			p5YAML(c, &d, args...)
			got := d.Changes(mp)
			what := fmt.Sprintf("diff %s@%s..%s", p5Dataset, tc.from, cmp.Or(tc.to, "live"))
			c.Logf("%s: %v", what, got)
			if d.Truncated {
				c.Errorf("%s is truncated", what)
			}
			for _, k := range slices.Sorted(maps.Keys(tc.want)) {
				if got[k] != tc.want[k] {
					c.Errorf("%s: %s is %q, want %q", what, k, got[k], tc.want[k])
				}
			}
			for _, k := range tc.absent {
				if v, ok := got[k]; ok {
					c.Errorf("%s: %s is %q, want no entry", what, k, v)
				}
			}
		}
	})

	l.Item(t, "rollback-dry-run", 10*time.Minute, func(c *labtest.C) {
		need(c)
		before := p5State(c, mp)
		ns, name := zfsJobCreate(c, "dataset.rollback", "--target", "ZFSDataset/"+p5Object,
			"--param", "snapshot="+p5SnapA, "--confirm", p5Dataset, "--dry-run")
		job := zfsJobDone(c, ns, name, 5*time.Minute)
		st := job.Status
		if st.Phase != zfsv1.JobSucceeded || !strings.HasPrefix(st.Message, "dry run: rendered, not executed") {
			c.Errorf("dry-run ZFSJob %s/%s is %s %q, want Succeeded \"dry run: rendered, not executed\"", ns, name, st.Phase, st.Message)
		}
		// plan dataset.rollback, pkg/zfs/plan/job.go:478-495.
		if first, _, _ := strings.Cut(st.RenderedCLI, "\n"); first != "zfs rollback "+p5Dataset+"@"+p5SnapA {
			c.Errorf("renderedCli = %q, want %q first", st.RenderedCLI, "zfs rollback "+p5Dataset+"@"+p5SnapA)
		}
		if after := p5State(c, mp); after != before {
			c.Errorf("the dry run changed %s:\nbefore:\n%s\nafter:\n%s", p5Dataset, before, after)
		}
	})

	l.Item(t, "confirm-mismatch-server", 5*time.Minute, func(c *labtest.C) {
		need(c)
		jobs, before := p5Jobs(c, "dataset.rollback"), p5State(c, mp)
		out, err := l.Node1.Bootyctl(c.Ctx(), "zfs", "job", "create", "dataset.rollback", "--target", "ZFSDataset/"+p5Object,
			"--param", "snapshot="+p5SnapA, "--confirm", p5WrongConfirm)
		// service.PreviewError (pkg/zfs/service/mutate.go:23-24) as a 422
		// (pkg/server/zfs.go:359), printed by cmd/bootyctl/client.go:107.
		want := fmt.Sprintf("(422): %s: type %q to confirm", service.ErrConfirmation, p5Dataset)
		switch {
		case err == nil:
			c.Errorf("Booty accepted --confirm %s for a rollback of %s:\n%s", p5WrongConfirm, p5Dataset, out)
		case !strings.Contains(err.Error(), want):
			c.Errorf("bootyctl error %q lacks %q", err, want)
		}
		if got := p5Jobs(c, "dataset.rollback"); !slices.Equal(got, jobs) {
			c.Errorf("rollback ZFSJobs went from %v to %v", jobs, got)
		}
		if after := p5State(c, mp); after != before {
			c.Errorf("the refused rollback changed %s:\nbefore:\n%s\nafter:\n%s", p5Dataset, before, after)
		}
	})

	l.Item(t, "confirm-mismatch-agent", 10*time.Minute, func(c *labtest.C) {
		need(c)
		before := p5State(c, mp)
		zfsDelete(c, "zfsjobs", zfsNS, p5JobName)
		zfsKubectl(c, "create", "-f", zfsPush(c, p5JobFixture))
		defer zfsDelete(c, "zfsjobs", zfsNS, p5JobName)
		job := zfsJobDone(c, zfsNS, p5JobName, 5*time.Minute)
		// runJob fails a blocked job with "guardrails: <Block findings>"
		// (pkg/zfs/agent/jobs.go:204-208, guard.Confirm at guard.go:228-233).
		want := "guardrails: " + guard.Confirm(true, p5WrongConfirm, p5Dataset).String()
		if job.Status.Phase != zfsv1.JobFailed || job.Status.Message != want {
			c.Errorf("ZFSJob %s/%s is %s %q, want Failed %q", zfsNS, p5JobName, job.Status.Phase, job.Status.Message, want)
		}
		cond := meta.FindStatusCondition(job.Status.Conditions, agent.CondGuardrails)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "Blocked" {
			c.Errorf("condition %s = %+v, want False/Blocked", agent.CondGuardrails, cond)
		}
		if after := p5State(c, mp); after != before {
			c.Errorf("the refused rollback changed %s:\nbefore:\n%s\nafter:\n%s", p5Dataset, before, after)
		}
	})

	l.Item(t, "gitops-commit", 10*time.Minute, func(c *labtest.C) {
		var live zfsv1.ZFSDataset
		if err := zfsGet(c.Ctx(), l, "zfsdatasets", "", p5GitOpsName, &live); err == nil {
			c.Skipf("ZFSDataset %s exists from an earlier run; --gitops commits only new objects", p5GitOpsName)
		}
		out := zfsCtl(c, "zfs", "apply", "-f", zfsPush(c, p5GitOpsFixture), "--confirm", p5GitOpsPath, "--gitops")
		c.Logf("bootyctl zfs apply --gitops:\n%s", out)
		file, sha, err := zfslab.ParseCommitted(out)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if want := zfslab.GitOpsPath(p5GitOpsName); file != want {
			c.Errorf("committed %s, want %s", file, want)
		}
		repo, err := zfslab.BootstrapRepo([]byte(zfsCtl(c, "platform", "status", "--json")))
		if err != nil {
			c.Fatalf("%v", err)
		}
		var ci gitea.CommitInfo
		p5Gitea(c, zfslab.GiteaCommitPath(repo, sha), &ci)
		// Service.Apply's commit message (pkg/zfs/service/mutate.go).
		if err := zfslab.CheckCommit(ci, "feat(zfs): add ZFSDataset "+p5GitOpsName, file); err != nil {
			c.Errorf("%v", err)
		}
		var fc gitea.ContentEntry
		p5Gitea(c, zfslab.GiteaFilePath(repo, file, sha), &fc)
		data, err := fc.Decoded()
		if err != nil {
			c.Fatalf("%s at %s: %v", file, sha, err)
		}
		var ds zfsv1.ZFSDataset
		if err := zfslab.DecodeYAML(data, &ds); err != nil {
			c.Fatalf("%s at %s: %v\n%s", file, sha, err, data)
		}
		if ds.Kind != "ZFSDataset" || ds.Name != p5GitOpsName || ds.Spec.Path != p5GitOpsPath || ds.Spec.NodeName != labenv.Node1.Name {
			c.Errorf("%s at %s is %s %s %+v, want ZFSDataset %s at %s on %s", file, sha, ds.Kind, ds.Name, ds.Spec, p5GitOpsName, p5GitOpsPath, labenv.Node1.Name)
		}
	})

	l.Item(t, "gitops-argo-applied", 15*time.Minute, func(c *labtest.C) {
		var ds zfsv1.ZFSDataset
		zfsWait(c, "ZFSDataset "+p5GitOpsName+" applied by Argo CD and Ready", 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsdatasets", "", p5GitOpsName, &ds); err != nil {
				return err
			}
			return zfsCond(ds.Status.Conditions, agent.CondReady, "Exists")
		})
		c.Logf("ZFSDataset %s: labels %v, annotations %v", p5GitOpsName, ds.Labels, ds.Annotations)
		for _, mf := range ds.ManagedFields {
			if mf.Manager == service.FieldManager && mf.Subresource == "" {
				c.Errorf("Booty (field manager %q) applied %s itself; with --gitops only Argo CD may", service.FieldManager, p5GitOpsName)
			}
		}
		zfsArgoReady(c, 5*time.Minute, platform.ZFSAppName)
		zfsSh(c, l.Node1, "zfs list -H -o name "+labenv.ShellQuote(p5GitOpsPath))
	})

	l.Item(t, "gitops-tracked", 5*time.Minute, func(c *labtest.C) {
		var ds zfsv1.ZFSDataset
		if err := zfsGet(c.Ctx(), l, "zfsdatasets", "", p5GitOpsName, &ds); err != nil {
			c.Fatalf("ZFSDataset %s: %v", p5GitOpsName, err)
		}
		out := zfsCtl(c, "zfs", "preview", "-f", zfsPush(c, p5GitOpsFixture))
		want := zfslab.GitOpsPath(p5GitOpsName)
		if inst, file, ok := zfslab.ParseGitOps(out); !ok || inst != platform.ZFSAppName || file != want {
			c.Errorf("the preview of %s, which Argo CD applied, shows GitOps owner %q and file %q (GitOps line: %t), want %s and %s. "+
				"Booty finds the owner by the %s annotation, else the %s label (argoOwner, pkg/zfs/service/preview.go); %s carries labels %v and annotations %v. Preview:\n%s",
				p5GitOpsName, inst, file, ok, platform.ZFSAppName, want, service.ArgoTrackingID, service.ArgoInstance, p5GitOpsName, ds.Labels, ds.Annotations, out)
		}
	})

	l.Item(t, "gitops-apply-not-direct", 5*time.Minute, func(c *labtest.C) {
		// Z8: once Argo CD applied tank-gitops, Booty must commit a change
		// to it (mode committed) or return a patch, never apply it itself.
		out := zfsCtl(c, "zfs", "apply", "-f", zfsPush(c, p5GitOpsChange), "--confirm", p5GitOpsPath)
		c.Logf("bootyctl zfs apply (no --gitops):\n%s", out)
		if _, _, err := zfslab.ParseCommitted(out); err != nil && !strings.Contains(out, "nothing changed") {
			c.Errorf("bootyctl zfs apply of the Argo CD-managed %s answered %q, want a commit or a patch (mode committed or patch); "+
				"Booty finds the owner by the %s annotation, else the %s label (argoOwner, pkg/zfs/service/preview.go)", p5GitOpsName, strings.TrimSpace(out), service.ArgoTrackingID, service.ArgoInstance)
		}
		var ds zfsv1.ZFSDataset
		if err := zfsGet(c.Ctx(), l, "zfsdatasets", "", p5GitOpsName, &ds); err != nil {
			c.Fatalf("ZFSDataset %s: %v", p5GitOpsName, err)
		}
		for _, mf := range ds.ManagedFields {
			if mf.Manager == service.FieldManager && mf.Subresource == "" {
				c.Errorf("Booty (field manager %q) applied %s itself, behind Argo CD's back", service.FieldManager, p5GitOpsName)
			}
		}
	})

	l.Item(t, "ui-pools", 5*time.Minute, func(c *labtest.C) {
		pool := p5Pool(c)
		p5UI(c, "pools", map[string]string{
			"LAB_ZFS_POOL": pool.Spec.PoolName,
			"LAB_ZFS_NODE": pool.Spec.NodeName,
		})
	})

	l.Item(t, "ui-pool-vdevs", 5*time.Minute, func(c *labtest.C) {
		pool := p5Pool(c)
		p5UI(c, "pool-vdevs", map[string]string{
			"LAB_ZFS_POOL":  pool.Spec.PoolName,
			"LAB_ZFS_VDEVS": p5JSON(c, zfslab.VdevLines(pool.Spec.Vdevs)),
		})
	})

	l.Item(t, "ui-disks", 5*time.Minute, func(c *labtest.C) {
		var devs zfsv1.ZFSBlockDeviceList
		if err := zfsKubeJSON(c.Ctx(), l, &devs, "get", "zfsblockdevices."+zfsv1.GroupVersion.Group, "-o", "json"); err != nil {
			c.Fatalf("%v", err)
		}
		paths := make([]string, 0, len(devs.Items))
		for _, d := range devs.Items {
			paths = append(paths, d.Spec.ByIDPath)
		}
		if len(paths) == 0 {
			c.Fatalf("no ZFSBlockDevices to look for")
		}
		p5UI(c, "disks", map[string]string{"LAB_ZFS_DEVICES": p5JSON(c, paths)})
	})

	l.Item(t, "ui-snapshots", 5*time.Minute, func(c *labtest.C) {
		need(c)
		p5UI(c, "snapshots", map[string]string{
			"LAB_ZFS_DATASET": p5Dataset,
			"LAB_ZFS_SNAP_A":  p5SnapA,
			"LAB_ZFS_SNAP_B":  p5SnapB,
		})
	})

	l.Item(t, "ui-snapshots-browse", 5*time.Minute, func(c *labtest.C) {
		need(c)
		p5UI(c, "snapshots-browse", map[string]string{
			"LAB_ZFS_DATASET": p5Dataset,
			"LAB_ZFS_SNAP_A":  p5SnapA,
			"LAB_ZFS_SNAP_B":  p5SnapB,
			"LAB_ZFS_DIR":     p5Dir,
		})
	})

	l.Item(t, "ui-destructive-confirm", 5*time.Minute, func(c *labtest.C) {
		need(c)
		jobs, before := p5Jobs(c, "dataset.rollback"), p5State(c, mp)
		p5UI(c, "destructive-confirm", map[string]string{
			"LAB_ZFS_DATASET":        p5Dataset,
			"LAB_ZFS_DATASET_OBJECT": p5Object,
			"LAB_ZFS_SNAP_A":         p5SnapA,
			"LAB_ZFS_WRONG_CONFIRM":  p5WrongConfirm,
		})
		if got := p5Jobs(c, "dataset.rollback"); !slices.Equal(got, jobs) {
			c.Errorf("rollback ZFSJobs went from %v to %v", jobs, got)
		}
		if after := p5State(c, mp); after != before {
			c.Errorf("the cancelled rollback changed %s:\nbefore:\n%s\nafter:\n%s", p5Dataset, before, after)
		}
	})

	l.Item(t, "job-progress-pct", 10*time.Minute, func(c *labtest.C) {
		ns, name := zfsJobCreate(c, "pool.scrub", "--target", "ZFSPool/tank", "--confirm", "tank")
		jobNS, jobName = ns, name
		var job zfsv1.ZFSJob
		zfsWait(c, "ZFSJob "+ns+"/"+name+" reports progress", 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
			if err := zfsGet(ctx, l, "zfsjobs", ns, name, &job); err != nil {
				return err
			}
			if job.Status.ProgressPct == "" {
				return fmt.Errorf("phase %q, no progressPct yet", job.Status.Phase)
			}
			return nil
		})
		c.Logf("ZFSJob %s/%s is %s at %s%%", ns, name, job.Status.Phase, job.Status.ProgressPct)
	})

	l.Item(t, "ui-job-progress", 5*time.Minute, func(c *labtest.C) {
		needJob(c)
		p5UI(c, "job-progress", map[string]string{"LAB_ZFS_JOB": jobName})
	})

	l.Item(t, "cli-job-progress", 5*time.Minute, func(c *labtest.C) {
		needJob(c)
		out := zfsCtl(c, "zfs", "list", "jobs", "-n", jobNS)
		for _, line := range strings.Split(out, "\n") {
			// NAMESPACE NAME NODE STATUS, where STATUS is "<phase> <progress>".
			if f := strings.Fields(line); len(f) >= 4 && f[1] == jobName {
				if status := strings.Join(f[3:], " "); !strings.ContainsAny(status, "0123456789") {
					c.Errorf("bootyctl zfs list jobs shows %s/%s as %q, without its progress; zfsStatus "+
						"(cmd/bootyctl/zfs.go) appends status.progressPct", jobNS, jobName, status)
				}
				return
			}
		}
		c.Errorf("bootyctl zfs list jobs -n %s has no row for %s:\n%s", jobNS, jobName, out)
	})

	l.Item(t, "job-progress-done", 30*time.Minute, func(c *labtest.C) {
		needJob(c)
		// Let the scrub finish, so no later phase meets a busy pool.
		if done := zfsJobDone(c, jobNS, jobName, 25*time.Minute); done.Status.Phase != zfsv1.JobSucceeded {
			c.Errorf("scrub ZFSJob %s/%s ended %s: %s", jobNS, jobName, done.Status.Phase, done.Status.Message)
		}
	})
}

// p5Pool reads phase 3's ZFSPool tank.
func p5Pool(c *labtest.C) zfsv1.ZFSPool {
	var pool zfsv1.ZFSPool
	if err := zfsGet(c.Ctx(), c.Lab(), "zfspools", "", "tank", &pool); err != nil {
		c.Fatalf("ZFSPool tank: %v", err)
	}
	return pool
}

// p5YAML runs bootyctl on node1 and decodes its YAML output into v.
func p5YAML(c *labtest.C, v any, args ...string) {
	out := zfsCtl(c, args...)
	if err := zfslab.DecodeYAML([]byte(out), v); err != nil {
		c.Fatalf("bootyctl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// p5State fingerprints tank/data for the checks that must change nothing:
// type, size and mtime of everything under p5Dir, then the dataset's
// snapshots with their GUIDs.
func p5State(c *labtest.C, mp string) string {
	return zfsSh(c, c.Lab().Node1, zfslab.TreeStateScript(path.Join(mp, p5Dir))+
		"zfs list -H -t snapshot -d 1 -s createtxg -o name,guid "+labenv.ShellQuote(p5Dataset))
}

// p5Jobs lists namespace/name of every ZFSJob with action, sorted.
func p5Jobs(c *labtest.C, action zfsv1.JobAction) []string {
	var jobs zfsv1.ZFSJobList
	if err := zfsKubeJSON(c.Ctx(), c.Lab(), &jobs, "get", "zfsjobs."+zfsv1.GroupVersion.Group, "-A", "-o", "json"); err != nil {
		c.Fatalf("%v", err)
	}
	var out []string
	for _, j := range jobs.Items {
		if j.Spec.Action == action {
			out = append(out, j.Namespace+"/"+j.Name)
		}
	}
	slices.Sort(out)
	return out
}

// p5Gitea GETs a Gitea API path on node1, where Gitea's NodePort answers
// at platform.DefaultGiteaHostURL, as the gitea/gitea-admin user
// (pkg/platform/bootstrap.go ensureGiteaAdminSecret). The credentials
// reach curl on stdin, never in an argv.
func p5Gitea(c *labtest.C, apiPath string, v any) {
	if err := p5GiteaGet(c.Ctx(), c.Lab(), apiPath, v); err != nil {
		c.Fatalf("%v", err)
	}
}

// p5GiteaGet is p5Gitea for a poll: it returns the error, so that one
// transient Gitea error does not end the item.
func p5GiteaGet(ctx context.Context, l *labtest.Lab, apiPath string, v any) error {
	script := `set -euo pipefail
s() { ` + zfsK0s + ` -n gitea get secret gitea-admin -o "jsonpath={.data.$1}" | base64 -d; }
u=$(s username)
p=$(s password)
printf 'user = "%s:%s"\n' "$u" "$p" | curl -fsS --max-time 30 -K - -H 'Accept: application/json' ` +
		labenv.ShellQuote(platform.DefaultGiteaHostURL+apiPath)
	if err := l.Node1.RunJSON(ctx, script, v); err != nil {
		return fmt.Errorf("Gitea GET %s: %w", apiPath, err)
	}
	return nil
}

// p5JSON encodes v for a Playwright env variable.
func p5JSON(c *labtest.C, v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return string(b)
}

// p5UI runs the one test of zfs.spec.ts that LAB_ZFS_UI selects, signed in
// as phase 2's Dex admin, with extra as more env.
func p5UI(c *labtest.C, test string, extra map[string]string) {
	l := c.Lab()
	email, okEmail := l.Get("dexAdminEmail")
	password, okPassword := l.Get("dexAdminPassword")
	if !okEmail || !okPassword {
		c.Fatalf("the Dex admin login from phase 2 (dexAdminEmail, dexAdminPassword) is not recorded")
	}
	env := map[string]string{
		"LAB_BOOTY_URL":    labenv.Node1Booty,
		"LAB_DEX_EMAIL":    email,
		"LAB_DEX_PASSWORD": password,
		"LAB_ZFS_UI":       test,
	}
	maps.Copy(env, extra)
	res := c.Playwright(p5Spec, env)
	if err := zfslab.RanOne(res.Tests, test); err != nil {
		c.Errorf("%s: %v", p5Spec, err)
	}
}
