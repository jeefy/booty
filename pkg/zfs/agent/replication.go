package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// PropReplication marks source snapshots a ZFSReplicationPipeline created
// (value namespace/name).
const PropReplication = "storage.bluefin.io:replication"

// ReplicationPrefix starts every replication snapshot name:
// booty-repl_<pipeline>_<20060102T150405Z>.
const ReplicationPrefix = "booty-repl_"

// DefaultReplicationSchedule is used when spec.schedule is empty.
const DefaultReplicationSchedule = "*/15 * * * *"

// DefaultSSHDir is the host directory (tmpfs) where ssh keys are staged
// for the duration of a transfer.
const DefaultSSHDir = "/run/booty-zfs-agent/ssh"

// Secret keys of a replication ssh Secret.
const (
	SecretSSHKey     = "ssh-privatekey"
	SecretKnownHosts = "known_hosts"
)

// Replication states.
const (
	ReplIdle    = "Idle"
	ReplRunning = "Running"
	ReplFailed  = "Failed"
	ReplPaused  = "Paused"
)

// replKeep is how many replication snapshots stay on each side.
const replKeep = 2

func replPrefix(p *zfsv1.ZFSReplicationPipeline) string { return ReplicationPrefix + p.Name + "_" }

// replObs is a pipeline's live state, for metrics.
type replObs struct {
	Namespace, Name     string
	State               string
	LagSeconds          float64
	RPOBreached         bool
	LastBytes           int64
	ThroughputMbps      float64
	ResumeToken         bool
	Failures, Successes int64
	LastSuccess         time.Time
	lastAttempt         time.Time
}

type replState struct {
	mu  sync.Mutex
	obs map[string]*replObs
}

func (s *replState) update(ns, name string, fn func(*replObs)) replObs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.obs == nil {
		s.obs = map[string]*replObs{}
	}
	k := ns + "/" + name
	if s.obs[k] == nil {
		s.obs[k] = &replObs{Namespace: ns, Name: name}
	}
	fn(s.obs[k])
	return *s.obs[k]
}

func (s *replState) snapshot() []replObs {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]replObs, 0, len(s.obs))
	for _, o := range s.obs {
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name })
	return out
}

func replSchedule(p *zfsv1.ZFSReplicationPipeline) (cron.Schedule, error) {
	s := p.Spec.Schedule
	if s == "" {
		s = DefaultReplicationSchedule
	}
	return cron.ParseStandard(s)
}

// ReconcileReplication starts due ZFSReplicationPipelines whose source is
// this node (one transfer per pipeline at a time, in the background) and
// refreshes lag/RPO status of the idle ones.
func (a *Agent) ReconcileReplication(ctx context.Context) error {
	if a.Kube == nil {
		return nil
	}
	var list zfsv1.ZFSReplicationPipelineList
	if err := a.Kube.ListAll(ctx, KindPipeline, &list); err != nil {
		return err
	}
	now := a.now().UTC().Truncate(time.Second)
	var errs []error
	for i := range list.Items {
		p := list.Items[i]
		if p.Spec.Source.NodeName != a.Node {
			continue
		}
		uid := "repl/" + p.Namespace + "/" + p.Name
		if a.jobs.isRunning(uid) {
			continue
		}
		sched, err := replSchedule(&p)
		if err != nil {
			st := p.Status
			st.State = ReplFailed
			meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "InvalidSchedule", Message: err.Error(), ObservedGeneration: p.Generation})
			errs = append(errs, a.applyPipelineStatus(ctx, &p, st))
			continue
		}
		st := a.lagStatus(&p, p.Status, now)
		if p.Spec.Suspend {
			st.State, st.NextRunTime = ReplPaused, nil
			errs = append(errs, a.applyPipelineStatus(ctx, &p, st))
			continue
		}
		obs := a.repl.update(p.Namespace, p.Name, func(*replObs) {})
		last := obs.lastAttempt
		if st.LastSyncTime != nil && st.LastSyncTime.After(last) {
			last = st.LastSyncTime.Time
		}
		next := now
		if !last.IsZero() {
			next = sched.Next(last)
		}
		nt := metav1.NewTime(next)
		st.NextRunTime = &nt
		if next.After(now) {
			errs = append(errs, a.applyPipelineStatus(ctx, &p, st))
			continue
		}
		if !a.jobs.claim(uid, uid) {
			continue
		}
		a.repl.update(p.Namespace, p.Name, func(o *replObs) { o.lastAttempt = now })
		st.NextRunTime = nil
		if n := sched.Next(now); !n.IsZero() {
			nt := metav1.NewTime(n)
			st.NextRunTime = &nt
		}
		go func() {
			defer a.jobs.release(uid, uid)
			a.runPipeline(ctx, &p, st)
		}()
	}
	return errors.Join(errs...)
}

// lagStatus fills lag and RPO fields for now and records them for metrics.
func (a *Agent) lagStatus(p *zfsv1.ZFSReplicationPipeline, st zfsv1.ZFSReplicationPipelineStatus, now time.Time) zfsv1.ZFSReplicationPipelineStatus {
	since := p.CreationTimestamp.Time
	if st.LastSyncTime != nil {
		since = st.LastSyncTime.Time
	}
	st.LagSeconds = 0
	if !since.IsZero() && now.After(since) {
		st.LagSeconds = int64(now.Sub(since) / time.Second)
	}
	st.RPOBreached = p.Spec.RPOTargetSeconds > 0 && st.LagSeconds > p.Spec.RPOTargetSeconds
	a.repl.update(p.Namespace, p.Name, func(o *replObs) {
		o.LagSeconds, o.RPOBreached, o.ResumeToken = float64(st.LagSeconds), st.RPOBreached, st.ResumeTokenPresent
		o.LastBytes = st.LastTransferBytes
		o.ThroughputMbps, _ = strconv.ParseFloat(st.ThroughputMbps, 64)
		if st.State != "" {
			o.State = st.State
		}
	})
	return st
}

func (a *Agent) applyPipelineStatus(ctx context.Context, p *zfsv1.ZFSReplicationPipeline, st zfsv1.ZFSReplicationPipelineStatus) error {
	p.Status = st
	err := a.Kube.ApplyStatusNS(ctx, KindPipeline, p.Namespace, p.Name, nsStatusPatch(KindPipeline, p.Namespace, p.Name, st))
	if err != nil {
		a.logger().Warn("replication status", "pipeline", p.Namespace+"/"+p.Name, "error", err)
	}
	return err
}

var (
	sshHostRe = regexp.MustCompile(`^[A-Za-z0-9_.:\[\]][A-Za-z0-9_.:\[\]-]*$`)
	sshUserRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// sshTarget runs commands on the receiving host.
type sshTarget struct {
	argv    []string // ssh ... -- host
	cleanup func()
}

func (s sshTarget) cmd(remote ...string) []string {
	return append(append([]string(nil), s.argv...), plan.Quote(remote))
}

func (a *Agent) sshDir() string {
	if a.SSHDir != "" {
		return a.SSHDir
	}
	return DefaultSSHDir
}

// openSSH stages the pipeline's key and pinned known_hosts on the host
// and returns the ssh argv prefix.
func (a *Agent) openSSH(ctx context.Context, p *zfsv1.ZFSReplicationPipeline) (sshTarget, error) {
	e := p.Spec.Target.SSH
	if e == nil {
		return sshTarget{}, errors.New("spec.target.ssh is required")
	}
	host := e.Host
	if host == "" {
		if p.Spec.Target.NodeName == "" {
			return sshTarget{}, errors.New("spec.target.ssh.host or spec.target.nodeName is required")
		}
		if a.Cluster == nil {
			return sshTarget{}, errors.New("no Kubernetes API to resolve the target node address")
		}
		addr, err := a.Cluster.NodeAddress(ctx, p.Spec.Target.NodeName)
		if err != nil {
			return sshTarget{}, err
		}
		host = addr
	}
	if !sshHostRe.MatchString(host) {
		return sshTarget{}, fmt.Errorf("invalid ssh host %q", host)
	}
	if e.User != "" && !sshUserRe.MatchString(e.User) {
		return sshTarget{}, fmt.Errorf("invalid ssh user %q", e.User)
	}
	ns := a.Namespace
	if ns == "" {
		ns = DefaultNamespace
	}
	sec, err := a.Kube.GetSecret(ctx, ns, e.SecretName)
	if err != nil {
		return sshTarget{}, fmt.Errorf("ssh Secret %s/%s: %w", ns, e.SecretName, err)
	}
	key, kh := sec[SecretSSHKey], sec[SecretKnownHosts]
	if len(key) == 0 || len(strings.TrimSpace(string(kh))) == 0 {
		return sshTarget{}, fmt.Errorf("ssh Secret %s/%s needs keys %s and %s (host keys are pinned)", ns, e.SecretName, SecretSSHKey, SecretKnownHosts)
	}
	dir := path.Join(a.sshDir(), string(p.UID)+"-"+p.Namespace+"-"+p.Name)
	local := a.Host.p(dir)
	if err := os.MkdirAll(local, 0o700); err != nil {
		return sshTarget{}, err
	}
	cleanup := func() { _ = os.RemoveAll(local) }
	if !strings.HasSuffix(string(key), "\n") {
		key = append(append([]byte(nil), key...), '\n')
	}
	if err := os.WriteFile(path.Join(local, "id"), key, 0o600); err != nil {
		cleanup()
		return sshTarget{}, err
	}
	if err := os.WriteFile(path.Join(local, "known_hosts"), kh, 0o600); err != nil {
		cleanup()
		return sshTarget{}, err
	}
	port, user := int32(22), "root"
	if e.Port > 0 {
		port = e.Port
	}
	if e.User != "" {
		user = e.User
	}
	bin := a.SSHCommand
	if bin == "" {
		bin = "ssh"
	}
	argv := []string{bin,
		"-i", path.Join(dir, "id"),
		"-o", "IdentitiesOnly=yes",
		"-o", "UserKnownHostsFile=" + path.Join(dir, "known_hosts"),
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=4",
		"-p", strconv.Itoa(int(port)),
		"-l", user,
		// "--" must precede the host: everything after the host is the
		// remote command, and a host before "--" could be parsed as an
		// option (getopt permutes).
		"--", host,
	}
	return sshTarget{argv: argv, cleanup: cleanup}, nil
}

func (a *Agent) remote(ctx context.Context, s sshTarget, args ...string) ([]byte, error) {
	argv := s.cmd(args...)
	return a.Runner.Run(ctx, argv[0], argv[1:]...)
}

// resumeToken returns the target's receive_resume_token ("" when none)
// and whether the target dataset exists.
func (a *Agent) resumeToken(ctx context.Context, s sshTarget, target string) (string, bool, error) {
	out, err := a.remote(ctx, s, "zfs", "get", "-H", "-p", "-o", "value", "receive_resume_token", target)
	if err != nil {
		var ee *zexec.ExitError
		if errors.As(err, &ee) && strings.Contains(ee.Stderr, "dataset does not exist") {
			return "", false, nil
		}
		return "", false, err
	}
	tok := strings.TrimSpace(string(out))
	if tok == "-" {
		tok = ""
	}
	return tok, true, nil
}

// transferResult is one zfs send | ssh zfs receive.
type transferResult struct {
	Bytes    int64
	Duration time.Duration
}

// transfer streams `send` on this host into `recv` on the target,
// throttled to the pipeline's bandwidth limit.
func (a *Agent) transfer(ctx context.Context, p *zfsv1.ZFSReplicationPipeline, s sshTarget, send, recv []string) (transferResult, error) {
	streamer, ok1 := a.Runner.(zexec.Streamer)
	rr, ok2 := a.Runner.(zexec.ReaderRunner)
	if !ok1 || !ok2 {
		return transferResult{}, errors.New("runner cannot stream zfs send")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := a.now()
	src, err := streamer.Stream(ctx, send[0], send[1:]...)
	if err != nil {
		return transferResult{}, err
	}
	cr := &countingReader{r: src}
	var in io.Reader = cr
	if mbps := p.Spec.BandwidthLimitMbps; mbps > 0 {
		in = &rateReader{ctx: ctx, r: cr, bps: float64(mbps) * 1e6 / 8, start: time.Now()}
	}
	argv := s.cmd(recv...)
	_, rerr := rr.RunReader(ctx, in, argv[0], argv[1:]...)
	if rerr != nil {
		cancel() // stop zfs send if the receiver died
	}
	serr := src.Close()
	res := transferResult{Bytes: cr.n, Duration: a.now().Sub(start)}
	if rerr != nil {
		return res, fmt.Errorf("receive: %w", rerr)
	}
	if serr != nil {
		return res, fmt.Errorf("send: %w", serr)
	}
	return res, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

// rateReader throttles reads to bps bytes per second on average.
type rateReader struct {
	ctx   context.Context
	r     io.Reader
	bps   float64
	start time.Time
	n     int64
}

func (r *rateReader) Read(b []byte) (int, error) {
	if chunk := int(r.bps / 10); chunk > 0 && len(b) > chunk {
		b = b[:chunk]
	}
	n, err := r.r.Read(b)
	r.n += int64(n)
	want := time.Duration(float64(r.n) / r.bps * float64(time.Second))
	if d := want - time.Since(r.start); d > 0 {
		t := time.NewTimer(d)
		select {
		case <-r.ctx.Done():
			t.Stop()
			return n, r.ctx.Err()
		case <-t.C:
		}
	}
	return n, err
}

// runPipeline performs one replication run: finish an interrupted
// receive from its resume token, then send a new snapshot incrementally
// from the newest snapshot both sides share (full send when the target
// does not exist yet), then prune old replication snapshots.
func (a *Agent) runPipeline(ctx context.Context, p *zfsv1.ZFSReplicationPipeline, st zfsv1.ZFSReplicationPipelineStatus) {
	log := a.logger().With("pipeline", p.Namespace+"/"+p.Name)
	st.State = ReplRunning
	_ = a.applyPipelineStatus(ctx, p, st)

	res, err := a.replicate(ctx, p, &st)
	if ctx.Err() != nil {
		return
	}
	now := a.now().UTC().Truncate(time.Second)
	if err != nil {
		st.State = ReplFailed
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionFalse, Reason: "ReplicationFailed", Message: truncate(err.Error(), 1024), ObservedGeneration: p.Generation})
		a.repl.update(p.Namespace, p.Name, func(o *replObs) { o.Failures++ })
		log.Warn("replication failed", "error", err)
	} else {
		st.State = ReplIdle
		st.LastTransferBytes = res.Bytes
		st.ThroughputMbps = "0.00"
		if secs := res.Duration.Seconds(); secs > 0 {
			st.ThroughputMbps = fmt.Sprintf("%.2f", float64(res.Bytes)*8/1e6/secs)
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: CondReady, Status: metav1.ConditionTrue, Reason: "Replicated", Message: fmt.Sprintf("sent %d bytes", res.Bytes), ObservedGeneration: p.Generation})
		a.repl.update(p.Namespace, p.Name, func(o *replObs) { o.Successes++; o.LastSuccess = now })
		log.Info("replicated", "snapshot", st.LastSnapshot, "bytes", res.Bytes)
	}
	st = a.lagStatus(p, st, now)
	_ = a.applyPipelineStatus(ctx, p, st)
}

func (a *Agent) replicate(ctx context.Context, p *zfsv1.ZFSReplicationPipeline, st *zfsv1.ZFSReplicationPipelineStatus) (transferResult, error) {
	var total transferResult
	src, dst := p.Spec.Source.Dataset, p.Spec.Target.Dataset
	s, err := a.openSSH(ctx, p)
	if err != nil {
		return total, err
	}
	defer s.cleanup()
	recv := func(incremental bool) []string {
		argv := []string{"zfs", "receive"}
		if p.Spec.Resumable {
			argv = append(argv, "-s")
		}
		argv = append(argv, "-u")
		if incremental {
			argv = append(argv, "-F")
		}
		return append(argv, dst)
	}

	tok, exists, err := a.resumeToken(ctx, s, dst)
	if err != nil {
		return total, fmt.Errorf("target state: %w", err)
	}
	st.ResumeTokenPresent = tok != ""
	if tok != "" {
		r, err := a.transfer(ctx, p, s, []string{"zfs", "send", "-t", tok}, recv(false))
		total.Bytes, total.Duration = total.Bytes+r.Bytes, total.Duration+r.Duration
		if err != nil {
			a.refreshResumeToken(ctx, s, dst, st)
			return total, fmt.Errorf("resume: %w", err)
		}
		st.ResumeTokenPresent = false
	}

	// Newest source snapshot the target also has (by guid).
	srcSnaps, err := zexec.ListSnapshots(ctx, a.Runner, src, PropReplication)
	if err != nil {
		return total, err
	}
	var base string
	if exists {
		out, err := a.remote(ctx, s, append([]string{"zfs"}, zexec.SnapshotArgs(dst, "")...)...)
		if err != nil {
			return total, fmt.Errorf("target snapshots: %w", err)
		}
		dstSnaps, err := zexec.ParseSnapshots(out)
		if err != nil {
			return total, err
		}
		guids := map[string]bool{}
		for _, d := range dstSnaps {
			guids[d.GUID] = true
		}
		for i := len(srcSnaps) - 1; i >= 0; i-- {
			if guids[srcSnaps[i].GUID] {
				base = srcSnaps[i].Short()
				break
			}
		}
		if base == "" {
			return total, fmt.Errorf("target %s exists but shares no snapshot with %s; refusing to overwrite it (rename or destroy it, or seed it from a common snapshot)", dst, src)
		}
	}

	now := a.now().UTC()
	snap := replPrefix(p) + now.Format("20060102T150405Z")
	owner := p.Namespace + "/" + p.Name
	if _, err := a.Runner.Run(ctx, "zfs", "snapshot", "-o", PropReplication+"="+owner, src+"@"+snap); err != nil {
		return total, err
	}
	send := []string{"zfs", "send"}
	if p.Spec.RawEncrypted {
		send = append(send, "-w")
	}
	if p.Spec.Compressed {
		send = append(send, "-c")
	}
	if base != "" {
		send = append(send, "-i", "@"+base)
	}
	send = append(send, src+"@"+snap)
	r, err := a.transfer(ctx, p, s, send, recv(base != ""))
	total.Bytes, total.Duration = total.Bytes+r.Bytes, total.Duration+r.Duration
	if err != nil {
		a.refreshResumeToken(ctx, s, dst, st)
		return total, err
	}
	synced := metav1.NewTime(now.Truncate(time.Second))
	st.LastSyncTime, st.LastSnapshot, st.ResumeTokenPresent = &synced, snap, false

	// Prune replication snapshots this pipeline created, keeping the
	// newest replKeep on each side.
	var errs []error
	var mine []string
	for _, sn := range srcSnaps {
		if sn.Prop == owner && strings.HasPrefix(sn.Short(), replPrefix(p)) {
			mine = append(mine, sn.Name)
		}
	}
	mine = append(mine, src+"@"+snap)
	for i := 0; i < len(mine)-replKeep; i++ {
		if _, err := a.Runner.Run(ctx, "zfs", "destroy", mine[i]); err != nil {
			errs = append(errs, err)
		}
	}
	out, err := a.remote(ctx, s, append([]string{"zfs"}, zexec.SnapshotArgs(dst, "")...)...)
	if err == nil {
		dstSnaps, perr := zexec.ParseSnapshots(out)
		err = perr
		var theirs []string
		for _, d := range dstSnaps {
			if strings.HasPrefix(d.Short(), replPrefix(p)) {
				theirs = append(theirs, d.Name)
			}
		}
		for i := 0; i < len(theirs)-replKeep; i++ {
			if _, err := a.remote(ctx, s, "zfs", "destroy", theirs[i]); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		a.logger().Warn("replication prune", "pipeline", owner, "error", errors.Join(errs...))
	}
	return total, nil
}

func (a *Agent) refreshResumeToken(ctx context.Context, s sshTarget, dst string, st *zfsv1.ZFSReplicationPipelineStatus) {
	if tok, _, err := a.resumeToken(ctx, s, dst); err == nil {
		st.ResumeTokenPresent = tok != ""
	}
}
