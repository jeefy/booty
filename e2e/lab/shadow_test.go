//go:build lab

package lab_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/report"
	"github.com/jeefy/booty/e2e/lab/shadow"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
)

var (
	shadowDataFlag  = flag.String("shadow.data", "", "production copy (default <state>/shadow/prod-data)")
	shadowAllowFlag = flag.String("shadow.allow", "", "allow-list (default <repo>/e2e/lab/shadow-allow.yaml)")
)

const (
	shadowHealthTimeout = 2 * time.Minute
	// shadowSettle lets the start-up syncs against the blackholed upstreams
	// fail and log before anything is compared.
	shadowSettle = 10 * time.Second
	shadowStop   = 30 * time.Second
	// recorderWindow covers the notify-token reconcile at start and its
	// first 5-minute repeat (reconcileNotifyToken, notify_token.go), which
	// NewHandler must not start with --platform=off (S2).
	recorderWindow = 6 * time.Minute
	// maxRenderArtifacts bounds the bodies saved for differing renders.
	maxRenderArtifacts = 10
)

// TestShadow runs v1.1.0 and the #104 build on fresh clones of the
// production copy and records the five spec §6.3 checks as shadow/<name>
// report items. `hack/lab/lab shadow run` builds the binaries and starts it.
func TestShadow(t *testing.T) {
	if os.Getenv("LAB_SHADOW") != "1" {
		t.Skip("set LAB_SHADOW=1 (hack/lab/lab shadow run does) to run the production shadow checks")
	}
	s := newShadowSuite(t)
	baseClone, err := s.clone(s.data, "v1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	base := s.runBooty(shadow.Spec{Name: "v1.1.0", Binary: s.relBins[0], DataDir: baseClone}, s.renders)
	s.drop(baseClone)
	prClone, err := s.clone(s.data, "pr")
	if err != nil {
		t.Fatal(err)
	}
	pr := s.runBooty(shadow.Spec{Name: "pr", Binary: s.prBin, DataDir: prClone, PlatformOff: true}, s.renders)
	extra := shadow.Extra(pr.diff, base.diff)
	authChanges, otherChanges := shadow.SplitDir(extra, "auth")

	s.item(t, "clean-start", base.took+pr.took, func(o *shadow.Outcome) {
		o.Artifacts = []string{base.log, pr.log}
		s.requireRuns(o, base, pr)
		for _, r := range s.allow.UnexpectedLogs(pr.logs, base.logs) {
			o.Failf("unexpected %s log: %s", r.Level, r.Msg)
		}
		for _, c := range s.allow.DataDirViolations(otherChanges) {
			o.Failf("data dir: %s (not in shadow-allow.yaml)", c)
		}
		o.Notef("healthy; WARN/ERROR records: %d, all also logged by v1.1.0 or allowed; data-dir changes beyond v1.1.0's outside auth/: %d, all allowed", len(pr.logs), len(otherChanges))
	})
	s.item(t, "no-auth-platform-off", pr.took, func(o *shadow.Outcome) {
		s.requireRuns(o, pr)
		for _, c := range shadow.AuthViolations(authChanges) {
			o.Failf("%s with --platform=off", c)
		}
		o.Notef("nothing under auth/ with --platform=off but the audit log %s, which records audited requests in every mode", shadow.AuthAuditLog)
	})
	s.item(t, "renders-identical", base.took+pr.took, func(o *shadow.Outcome) {
		s.requireRuns(o, base, pr)
		if len(s.macs) == 0 {
			o.Failf("hardware.json has no MAC; the comparison would prove nothing")
		}
		saved := 0
		for i, req := range s.renders {
			b, p := base.resp[req], pr.resp[req]
			if err := errors.Join(base.respErr[req], pr.respErr[req]); err != nil {
				o.Failf("%s: %v", req, err)
				continue
			}
			d := s.allow.CompareRender(req, b, p)
			if d == "" {
				continue
			}
			o.Failf("%s", d)
			if saved < maxRenderArtifacts {
				saved++
				for name, body := range map[string][]byte{"v1.1.0": b.Body, "pr": p.Body} {
					if rel, err := s.ck.Artifact("renders-identical", fmt.Sprintf("%03d-%s.body", i, name), body); err == nil {
						o.Artifacts = append(o.Artifacts, rel)
					}
				}
			}
		}
		slices.Sort(o.Artifacts)
		o.Notef("%d requests for %d MACs answer the same as v1.1.0", len(s.renders), len(s.macs))
	})
	s.item(t, "memory", pr.took, func(o *shadow.Outcome) {
		s.requireRuns(o, pr)
		switch {
		case pr.peakErr != nil:
			o.Failf("peak RSS: %v", pr.peakErr)
		case pr.peak >= shadow.MemoryLimit:
			o.Failf("peak RSS %s reaches the %s limit", mib(pr.peak), mib(shadow.MemoryLimit))
		}
		o.Notef("#104 peak RSS %s (v1.1.0 %s), limit %s", mib(pr.peak), mib(base.peak), mib(shadow.MemoryLimit))
	})
	s.item(t, "no-cluster-writes", 0, func(o *shadow.Outcome) { s.noClusterWrites(o) })
	s.item(t, "no-notify-token-write", 0, func(o *shadow.Outcome) { s.noNotifyTokenWrite(o) })
	for i, rel := range s.rels {
		s.rollback(t, rel, s.relBins[i], pr)
	}
	t.Logf("report: %s", filepath.Join(s.run.Dir, "report.md"))
}

// TestShadowRecorder is the fake API server for check 3. TestShadow starts
// it as its own process inside the shadow namespace, with RecorderEnv set;
// it writes a kubeconfig, records requests until SIGTERM and saves them.
func TestShadowRecorder(t *testing.T) {
	dir := os.Getenv(shadow.RecorderEnv)
	if dir == "" {
		t.Skip("helper process of TestShadow")
	}
	api, _, srv := fake.New(t)
	if err := shadow.WriteKubeconfig(filepath.Join(dir, shadow.RecorderKubeconfig), srv.URL, srv.Certificate(), api.Token); err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	<-ctx.Done()
	if err := shadow.SaveRequests(filepath.Join(dir, shadow.RecorderRequests), shadow.Requests{Seen: api.Seen(), Writes: api.Writes()}); err != nil {
		t.Fatal(err)
	}
}

type shadowSuite struct {
	env     labenv.Env
	allow   *shadow.Allow
	ck      *shadow.Checker
	run     *report.Run
	rels    []shadow.Release
	relBins []string
	prBin   string
	data    string
	work    string
	before  map[string]shadow.Entry
	macs    []string
	renders []string
	reqs    *shadow.Requests // what the recorder of shadow/no-cluster-writes saw
}

// bootyRun is what one Booty run on its own clone left behind.
type bootyRun struct {
	spec    shadow.Spec
	err     error // start or health failure
	resp    map[string]shadow.Response
	respErr map[string]error
	peak    uint64
	peakErr error
	diff    []shadow.Change
	logs    []shadow.LogRecord
	log     string // run-relative
	took    time.Duration
}

func newShadowSuite(t *testing.T) *shadowSuite {
	st := labenv.State{Root: *stateFlag}
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if *shadowAllowFlag == "" {
		*shadowAllowFlag = filepath.Join(repo, "e2e", "lab", "shadow-allow.yaml")
	}
	if *shadowDataFlag == "" {
		*shadowDataFlag = shadow.ProdCopy(st)
	}
	s := &shadowSuite{env: labenv.NewEnv(st), prBin: shadow.PRBinary(st), data: *shadowDataFlag}
	if s.allow, err = shadow.LoadAllow(*shadowAllowFlag); err != nil {
		t.Fatal(err)
	}
	xf, err := report.LoadXFail(*xfailFlag)
	if err != nil {
		t.Fatal(err)
	}
	v, err := labenv.LoadVersions(*versionsFlag)
	if err != nil {
		t.Fatal(err)
	}
	if s.rels, err = shadow.Releases(v); err != nil {
		t.Fatal(err)
	}
	images := map[string]string{}
	for _, rel := range s.rels {
		bin := shadow.ReleaseBinary(st, rel)
		if err := shadow.VerifySHA256(bin, rel.SHA256); err != nil {
			t.Fatalf("%v; hack/lab/lab shadow run extracts it", err)
		}
		s.relBins = append(s.relBins, bin)
		images[rel.Version] = rel.Image
	}
	if _, err := os.Stat(s.prBin); err != nil {
		t.Fatalf("no #104 build: %v; hack/lab/lab shadow run builds it", err)
	}
	hw, err := os.ReadFile(filepath.Join(s.data, "hardware.json"))
	if err != nil {
		t.Fatalf("no production copy: %v; run hack/lab/lab shadow fetch --from-production first", err)
	}
	if s.macs, err = shadow.MACs(hw); err != nil {
		t.Fatal(err)
	}
	s.renders = shadow.RenderRequests(s.macs)
	if s.before, err = shadow.Snapshot(s.data); err != nil {
		t.Fatal(err)
	}
	labSHA, err := labenv.Output(s.env.Command(context.Background(), "git", "-C", repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	labSHA = strings.TrimSpace(labSHA)
	// The PR SHA is the newest #104 commit in the tested tree, as in the
	// lab suite's report, not the lab branch's HEAD.
	prSHA, err := infra.PRSHA(context.Background(), s.env, repo)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	runDir := *runDirFlag
	if runDir == "" {
		runDir = filepath.Join(st.RunsDir(), "shadow-"+stamp)
	}
	s.run, err = report.NewRun(runDir, report.RunInfo{Mode: "shadow", PRSHA: prSHA, LabSHA: labSHA, Versions: v, Images: images})
	if err != nil {
		t.Fatal(err)
	}
	// The logs and the saved render bodies come from production data.
	if err := os.Chmod(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.ck = shadow.NewChecker(s.run, xf)
	t.Cleanup(func() {
		if err := s.run.Write(); err != nil {
			t.Errorf("write report: %v", err)
		}
	})
	if err := os.MkdirAll(filepath.Join(runDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.run.Note("production copy %s: %d MACs, %d paths", s.data, len(s.macs), len(s.before))
	if rec, err := os.ReadFile(shadow.FetchRecordPath(st)); err == nil {
		s.run.Note("fetch record: %s", strings.TrimSpace(string(rec)))
	}
	s.run.Note("#104 binary %s", s.prBin)
	s.work = filepath.Join(shadow.Dir(st), "work-"+stamp)
	if err := os.MkdirAll(s.work, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if os.Getenv("KEEP_SHADOW") == "1" {
			t.Logf("KEEP_SHADOW=1: kept the clones in %s", s.work)
			return
		}
		if err := os.RemoveAll(s.work); err != nil {
			t.Errorf("remove clones: %v", err)
		}
	})
	return s
}

// clone copies src to a new directory in the work dir. cp -a keeps modes
// and mtimes, so Snapshot sees the clone as the copy.
func (s *shadowSuite) clone(src, name string) (string, error) {
	dst := filepath.Join(s.work, name)
	_, err := labenv.Output(s.env.Command(context.Background(), "cp", "-a", "--reflink=auto", "--", src, dst))
	return dst, err
}

// drop deletes a used clone at once, so at most three copies of the data
// exist (shadow.NeedBytes), unless KEEP_SHADOW=1.
func (s *shadowSuite) drop(dir string) {
	if os.Getenv("KEEP_SHADOW") != "1" {
		_ = os.RemoveAll(dir)
	}
}

// item records fn's outcome as shadow/<name>. took is the time the runs it
// judges already spent; fn's own time is added.
func (s *shadowSuite) item(t *testing.T, name string, took time.Duration, fn func(o *shadow.Outcome)) {
	t.Run(name, func(t *testing.T) {
		start := time.Now()
		var o shadow.Outcome
		fn(&o)
		it, err := s.ck.Record(name, took+time.Since(start), o)
		if err != nil {
			t.Fatal(err)
		}
		switch it.Status {
		case report.Fail, report.UnexpectedPass:
			t.Errorf("%s: %s", it.ID, it.Message)
		case report.ExpectedFail:
			t.Logf("%s: expected failure, defect %s: %s", it.ID, it.Defect, it.Message)
		case report.Skip:
			t.Skip(it.Message)
		}
	})
}

// requireRuns fails o for every run that did not start and stay healthy.
func (s *shadowSuite) requireRuns(o *shadow.Outcome, runs ...*bootyRun) {
	for _, r := range runs {
		if r.err != nil {
			o.Failf("%s run: %v", r.spec.Name, r.err)
		}
	}
}

// runBooty starts spec in a fresh namespace, waits for it, fetches renders,
// stops it and records what it did to its clone and its log.
func (s *shadowSuite) runBooty(spec shadow.Spec, renders []string) *bootyRun {
	r := &bootyRun{spec: spec, log: path.Join("logs", spec.Name+".log"),
		resp: map[string]shadow.Response{}, respErr: map[string]error{}}
	logPath := filepath.Join(s.run.Dir, filepath.FromSlash(r.log))
	start := time.Now()
	defer func() {
		r.took = time.Since(start)
		if data, err := os.ReadFile(logPath); err == nil {
			r.logs = shadow.ParseLog(data)
		}
		after, err := shadow.Snapshot(spec.DataDir)
		if err != nil {
			r.err = errors.Join(r.err, err)
		}
		r.diff = shadow.Diff(s.before, after)
	}()
	ctx := context.Background()
	ns, err := shadow.NewNetns(ctx, s.env)
	if err != nil {
		r.err = err
		return r
	}
	defer ns.Close()
	b, err := shadow.StartBooty(s.env, ns, spec, logPath)
	if err != nil {
		r.err = err
		return r
	}
	if err := b.WaitHealthy(ctx, shadowHealthTimeout); err != nil {
		r.err = err
		_ = b.Stop(shadowStop)
		return r
	}
	time.Sleep(shadowSettle)
	for _, req := range renders {
		r.resp[req], r.respErr[req] = b.Get(ctx, req)
	}
	r.peak, r.peakErr = b.PeakRSS()
	r.err = b.Stop(shadowStop)
	return r
}

// rollback is check 5 for one release: start it on a copy of the clone
// #104 used, then probe every file under auth/, platform/ and cluster/, and
// hardware.json, over TFTP and /data/ (shadow.RollbackProbe). Canary files
// make the probe meaningful when #104 left a tree empty. prepErr is a check
// that could not be set up (the clone, its probe list or the netns), and
// startErr a release that did not start or stay up: both fail the check.
func (s *shadowSuite) rollback(t *testing.T, rel shadow.Release, bin string, pr *bootyRun) {
	short := strings.ReplaceAll(strings.TrimPrefix(rel.Version, "v"), ".", "")
	name := "rollback-v" + short
	var (
		prepErr  error
		startErr error
		files    []string
		served   []string
		probeErr []error
	)
	start := time.Now()
	func() {
		clone, err := s.clone(pr.spec.DataDir, name)
		defer s.drop(clone)
		if err != nil {
			prepErr = err
			return
		}
		if files, err = shadow.RollbackProbe(clone); err != nil {
			prepErr = err
			return
		}
		ctx := context.Background()
		ns, err := shadow.NewNetns(ctx, s.env)
		if err != nil {
			prepErr = err
			return
		}
		defer ns.Close()
		b, err := shadow.StartBooty(s.env, ns, shadow.Spec{Name: name, Binary: bin, DataDir: clone}, filepath.Join(s.run.Dir, "logs", name+".log"))
		if err != nil {
			startErr = err
			return
		}
		if startErr = b.WaitHealthy(ctx, shadowHealthTimeout); startErr != nil {
			_ = b.Stop(shadowStop)
			return
		}
		for _, f := range files {
			for proto, probe := range map[string]func(context.Context, string) (bool, error){"TFTP": b.TFTPServed, "/data/": b.DataServed} {
				ok, err := probe(ctx, f)
				switch {
				case err != nil:
					probeErr = append(probeErr, err)
				case ok:
					served = append(served, fmt.Sprintf("%s over %s", f, proto))
				}
			}
		}
		startErr = b.Stop(shadowStop)
	}()
	took := time.Since(start)
	slices.Sort(served)
	logRel := path.Join("logs", name+".log")
	if rel.Version == "v1.1.0" {
		s.item(t, name+"-starts", took, func(o *shadow.Outcome) {
			o.Artifacts = []string{logRel}
			if prepErr != nil {
				o.Failf("could not prepare the rollback check: %v", prepErr)
			}
			if startErr != nil {
				o.Failf("%s on the #104 clone: %v", rel.Version, startErr)
			}
			o.Notef("%s starts and stays healthy on the data dir #104 used", rel.Version)
		})
		s.item(t, name+"-denies", 0, func(o *shadow.Outcome) { denies(o, rel, prepErr, startErr, files, served, probeErr) })
		return
	}
	s.item(t, name, took, func(o *shadow.Outcome) {
		o.Artifacts = []string{logRel}
		denies(o, rel, prepErr, startErr, files, served, probeErr)
	})
}

// denies judges the probes of one rollback run. prepErr and startErr are
// rollback's: a check that could not be set up, and a release that did not
// start or stay up.
func denies(o *shadow.Outcome, rel shadow.Release, prepErr, startErr error, files, served []string, probeErr []error) {
	if prepErr != nil {
		o.Failf("could not prepare the rollback check: %v", prepErr)
	}
	if startErr != nil {
		o.Failf("%s did not start and stay up on the #104 clone: %v", rel.Version, startErr)
	}
	for _, err := range probeErr {
		o.Failf("probe: %v", err)
	}
	for _, s := range served {
		o.Failf("%s serves %s", rel.Version, s)
	}
	o.Notef("%s denies all %d files under auth/, platform/ and cluster/, and hardware.json, over TFTP and /data/", rel.Version, len(files))
}

// noClusterWrites is check 3: #104 with --platform=off and --kubeconfig
// pointed at the fake API recorder must send no mutating request.
func (s *shadowSuite) noClusterWrites(o *shadow.Outcome) {
	ctx := context.Background()
	dir := filepath.Join(s.work, "recorder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		o.Failf("%v", err)
		return
	}
	clone, err := s.clone(s.data, "pr-recorder")
	defer s.drop(clone)
	if err != nil {
		o.Failf("%v", err)
		return
	}
	ns, err := shadow.NewNetns(ctx, s.env)
	if err != nil {
		o.Failf("%v", err)
		return
	}
	defer ns.Close()
	recLog, err := os.OpenFile(filepath.Join(s.run.Dir, "logs", "recorder.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		o.Failf("%v", err)
		return
	}
	defer func() { _ = recLog.Close() }()
	rec := ns.Command(ctx, "env", "-i", shadow.RecorderEnv+"="+dir, os.Args[0],
		"-test.run=^TestShadowRecorder$", "-test.count=1", "-test.timeout=30m", "-test.v")
	rec.Stdout, rec.Stderr = recLog, recLog
	if err := rec.Start(); err != nil {
		o.Failf("recorder: %v", err)
		return
	}
	var recErr error
	recDone := make(chan struct{})
	go func() {
		recErr = rec.Wait()
		close(recDone)
	}()
	stopRecorder := func() error {
		_ = rec.Process.Signal(syscall.SIGTERM)
		select {
		case <-recDone:
			return recErr
		case <-time.After(shadowStop):
			_ = rec.Process.Kill()
			<-recDone
			return fmt.Errorf("recorder ignored SIGTERM: %v", recErr)
		}
	}
	kubeconfig := filepath.Join(dir, shadow.RecorderKubeconfig)
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-recDone:
			cancel()
		case <-waitCtx.Done():
		}
	}()
	if err := labenv.Eventually(waitCtx, time.Minute, 200*time.Millisecond, func(context.Context) error {
		_, err := os.Stat(kubeconfig)
		return err
	}); err != nil {
		o.Failf("recorder wrote no kubeconfig: %v; see logs/recorder.log", errors.Join(err, stopRecorder()))
		return
	}
	spec := shadow.Spec{Name: "pr-recorder", Binary: s.prBin, DataDir: clone, PlatformOff: true, Kubeconfig: kubeconfig}
	o.Artifacts = []string{"logs/pr-recorder.log", "logs/recorder.log"}
	b, err := shadow.StartBooty(s.env, ns, spec, filepath.Join(s.run.Dir, "logs", "pr-recorder.log"))
	if err != nil {
		o.Failf("%v", errors.Join(err, stopRecorder()))
		return
	}
	if err := b.WaitHealthy(ctx, shadowHealthTimeout); err != nil {
		_ = b.Stop(shadowStop)
		o.Failf("%v", errors.Join(err, stopRecorder()))
		return
	}
	time.Sleep(recorderWindow)
	if err := b.Stop(shadowStop); err != nil {
		o.Failf("%v", err)
	}
	if err := stopRecorder(); err != nil {
		o.Failf("recorder: %v; see logs/recorder.log", err)
		return
	}
	reqs, err := shadow.LoadRequests(filepath.Join(dir, shadow.RecorderRequests))
	if err != nil {
		o.Failf("recorder: %v", err)
		return
	}
	s.reqs = &reqs
	other, _ := reqs.SplitWrites()
	for _, w := range other {
		o.Failf("mutating request with --platform=off: %s", w)
	}
	o.Notef("%d requests to the recorder in %s, none mutating apart from shadow/no-notify-token-write's", len(reqs.Seen), recorderWindow)
}

// noNotifyTokenWrite is check 3's S2 part: with --platform=off #104 must
// not send shadow.NotifyTokenWrite, which shadow/no-cluster-writes allows.
func (s *shadowSuite) noNotifyTokenWrite(o *shadow.Outcome) {
	if s.reqs == nil {
		o.Skip = "needs the requests the recorder of shadow/no-cluster-writes saw"
		return
	}
	o.Artifacts = []string{"logs/pr-recorder.log", "logs/recorder.log"}
	if _, notify := s.reqs.SplitWrites(); notify {
		o.Failf("mutating request with --platform=off: %s", shadow.NotifyTokenWrite)
		return
	}
	o.Notef("no %s in %s", shadow.NotifyTokenWrite, recorderWindow)
}

func mib(n uint64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
