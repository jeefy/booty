//go:build lab

package lab_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/fleetlab"
	"github.com/jeefy/booty/e2e/lab/imagelab"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/telemetrylab"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/gitea"
	"github.com/jeefy/booty/pkg/imagecheck"
	"github.com/jeefy/booty/pkg/platform"
)

const (
	// p8Fleet is the Booty-managed fleet phase 6 enrolls ws1 in.
	p8Fleet = "bluefin"
	// p8Dir holds the throwaway public key and the fleet manifests on node1.
	p8Dir = "/root/booty-lab-p8"
)

// p8State is what phase 8's items hand on to later items.
type p8State struct {
	baseline string        // bluefin's OS image before the phase
	keyDir   string        // local 0700 dir with cosign.key and cosign.pub
	password string        // the throwaway key's password
	pub      []byte        // cosign.pub
	refs     imagelab.Refs // the run's images, as tags
	pinned   imagelab.Refs // the same images at their pushed digests
	signed   bool          // sign-images signed refs.Signed and refs.Vuln
	checksOn bool          // enable-image-checks saw the Trivy server with its DB
	critical int           // CRITICAL findings in refs.Vuln
	probe    bool          // apply-override created the probe fleet
}

// p8Run guards p8State: an item abandoned after its timeout may still run.
type p8Run struct {
	mu sync.Mutex
	s  p8State
}

func (r *p8Run) get() p8State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s
}

func (r *p8Run) update(f func(s *p8State)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.s)
}

// phase8ImageChecks pushes a signed, an unsigned and a vulnerable image to
// ttl.sh, turns on image checks with a throwaway cosign key, and checks
// that the scan verdicts gate `fleets apply`, that an override goes
// through and is audited, and that rollback and resume take the override
// from the CLI. It puts image checks off and bluefin on its original
// image, then disables Flight Control (F22).
func phase8ImageChecks(t *testing.T, l *labtest.Lab) {
	r := &p8Run{}
	t.Cleanup(func() {
		if dir := r.get().keyDir; dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				t.Logf("phase 8 cleanup: remove the throwaway key: %v", err)
			}
		}
	})

	l.Item(t, "baseline", 2*time.Minute, func(c *labtest.C) {
		f, ok, err := p8ListFleet(c, p8Fleet)
		switch {
		case err != nil:
			c.Fatalf("%v", err)
		case !ok:
			c.Fatalf("fleet %s does not exist; phase 6 creates it", p8Fleet)
		case f.ManagedBy != "":
			c.Fatalf("fleet %s is synced from Git by ResourceSync %s; phase 8 needs the fleet phase 6 applies through Booty", p8Fleet, f.ManagedBy)
		case f.OSImage == "":
			c.Fatalf("fleet %s has no OS image", p8Fleet)
		}
		r.update(func(s *p8State) { s.baseline = f.OSImage })
		c.Logf("fleet %s rolls out %s", p8Fleet, f.OSImage)
		if err := p8DeleteProbe(c); err != nil {
			c.Fatalf("remove the probe fleet an earlier run left: %v", err)
		}
	})

	l.Item(t, "cosign-key", 10*time.Minute, func(c *labtest.C) {
		dir, err := os.MkdirTemp("", "booty-lab-p8-cosign-")
		if err != nil {
			c.Fatalf("%v", err)
		}
		r.update(func(s *p8State) { s.keyDir = dir })
		password, err := imagelab.RandomID()
		if err != nil {
			c.Fatalf("%v", err)
		}
		cmd := l.Env.Command(c.Ctx(), "podman", imagelab.CosignArgs(dir, l.Versions.Get("COSIGN_IMAGE"), "none", "generate-key-pair")...)
		cmd.Env = append(cmd.Env, "COSIGN_PASSWORD="+password)
		if _, err := labenv.Output(cmd); err != nil {
			c.Fatalf("cosign generate-key-pair: %v", err)
		}
		pub, err := os.ReadFile(filepath.Join(dir, imagelab.CosignPub))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := (imagecheck.Policy{PublicKeys: []string{string(pub)}}).Validate(); err != nil {
			c.Fatalf("Booty would reject the throwaway key: %v", err)
		}
		c.Artifact(imagelab.CosignPub, pub)
		if _, err := l.Node1.Run(c.Ctx(), "install -d -m 0700 "+labenv.ShellQuote(p8Dir)); err != nil {
			c.Fatalf("%v", err)
		}
		if err := l.Node1.CopyTo(c.Ctx(), filepath.Join(dir, imagelab.CosignPub), p8Dir+"/"+imagelab.CosignPub, 0o644); err != nil {
			c.Fatalf("%v", err)
		}
		r.update(func(s *p8State) { s.password, s.pub = password, pub })
		c.Logf("throwaway cosign key %s", imagelab.KeyFingerprint(pub))
	})

	l.Item(t, "push-images", 15*time.Minute, func(c *labtest.C) {
		id, err := imagelab.RandomID()
		if err != nil {
			c.Fatalf("%v", err)
		}
		refs := imagelab.NewRefs(id)
		client := l.HTTP()
		var pinned imagelab.Refs
		for _, im := range []struct {
			kind, ref string
			pin       *string
		}{
			{imagelab.KindSigned, refs.Signed, &pinned.Signed},
			{imagelab.KindUnsigned, refs.Unsigned, &pinned.Unsigned},
		} {
			img, err := imagelab.BuildImage(c.Ctx(), im.kind, id)
			if err != nil {
				c.Fatalf("%v", err)
			}
			dst, err := imagelab.NewRepository(im.ref, client)
			if err != nil {
				c.Fatalf("%v", err)
			}
			err = imagelab.Retry(c.Ctx(), 4, 15*time.Second, func(ctx context.Context) error {
				return imagelab.Copy(ctx, img.Store, img.Ref, dst, imagelab.Tag, img.Manifest.Digest)
			})
			if err != nil {
				c.Skipf("upstream unavailable: push %s: %v", im.ref, err)
			}
			*im.pin = imagelab.Pinned(im.ref, img.Manifest.Digest)
		}
		src, err := imagelab.NewRepository(imagelab.VulnSource, client)
		if err != nil {
			c.Fatalf("%v", err)
		}
		dst, err := imagelab.NewRepository(refs.Vuln, client)
		if err != nil {
			c.Fatalf("%v", err)
		}
		err = imagelab.Retry(c.Ctx(), 4, 15*time.Second, func(ctx context.Context) error {
			return imagelab.Copy(ctx, src, imagelab.VulnSourceDigest.String(), dst, imagelab.Tag, imagelab.VulnSourceDigest)
		})
		if err != nil {
			c.Skipf("upstream unavailable: copy %s@%s to %s: %v", imagelab.VulnSource, imagelab.VulnSourceDigest, refs.Vuln, err)
		}
		pinned.Vuln = imagelab.Pinned(refs.Vuln, imagelab.VulnSourceDigest)
		c.Artifact("images.txt", []byte(pinned.Signed+"\n"+pinned.Unsigned+"\n"+pinned.Vuln+"\n"))
		r.update(func(s *p8State) { s.refs, s.pinned = refs, pinned })
	})

	l.Item(t, "sign-images", 20*time.Minute, func(c *labtest.C) {
		s := r.get()
		if s.refs.Signed == "" {
			c.Skipf("needs the images from push-images")
		}
		if s.pub == nil {
			c.Skipf("needs the key from cosign-key")
		}
		image := l.Versions.Get("COSIGN_IMAGE")
		cosign := func(ctx context.Context, args ...string) (string, error) {
			cmd := l.Env.Command(ctx, "podman", imagelab.CosignArgs(s.keyDir, image, "host", args...)...)
			cmd.Env = append(cmd.Env, "COSIGN_PASSWORD="+s.password)
			return labenv.Output(cmd)
		}
		for _, im := range []struct{ kind, ref string }{{imagelab.KindSigned, s.pinned.Signed}, {imagelab.KindVuln, s.pinned.Vuln}} {
			err := imagelab.Retry(c.Ctx(), 3, 30*time.Second, func(ctx context.Context) error {
				_, err := cosign(ctx, "sign", "--key", imagelab.CosignKey, "--yes", im.ref)
				return err
			})
			if err != nil {
				c.Skipf("upstream unavailable: cosign sign %s (ttl.sh, Rekor or the Sigstore TUF repository): %v", im.ref, err)
			}
			var out string
			err = imagelab.Retry(c.Ctx(), 3, 30*time.Second, func(ctx context.Context) error {
				var err error
				out, err = cosign(ctx, "verify", "--key", imagelab.CosignPub, im.ref)
				return err
			})
			c.Artifact("verify-"+im.kind+".json", []byte(out))
			if err != nil {
				c.Fatalf("cosign verify %s with the throwaway key on the workstation: %v", im.ref, err)
			}
		}
		r.update(func(s *p8State) { s.signed = true })
	})

	l.Item(t, "enable-image-checks", 30*time.Minute, func(c *labtest.C) {
		if r.get().pub == nil {
			c.Skipf("needs the key from cosign-key")
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "fleet", "--image-checks", "--image-severity", imagelab.Severity,
			"--image-public-key", p8Dir+"/"+imagelab.CosignPub)
		if err != nil {
			c.Fatalf("bootyctl platform fleet --image-checks: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Flight Control configuration updated.") {
			c.Errorf("bootyctl platform fleet --image-checks printed %q, want \"Flight Control configuration updated.\"", out)
		}
		p1WaitApps(c, 20*time.Minute, "trivy")
		err = labenv.Eventually(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			n, err := l.Node1.Kubectl(ctx, "-n", imagecheck.Namespace, "get", "statefulset", imagelab.TrivyStatefulSet,
				"-o", "jsonpath={.status.readyReplicas}")
			if err != nil {
				return err
			}
			if n = strings.TrimSpace(n); n == "" || n == "0" {
				return fmt.Errorf("statefulset %s/%s has no ready replica", imagecheck.Namespace, imagelab.TrivyStatefulSet)
			}
			return nil
		})
		if err != nil {
			c.Fatalf("the Trivy server is not Ready: %v", err)
		}
		meta, err := l.Node1.Kubectl(c.Ctx(), "-n", imagecheck.Namespace, "exec", imagelab.TrivyPod, "-c", imagelab.TrivyContainer,
			"--", "cat", imagelab.TrivyDBMetadata)
		if err != nil {
			c.Fatalf("read the Trivy DB metadata: %v", err)
		}
		c.Artifact("trivy-db-metadata.json", []byte(meta))
		db, err := imagelab.ParseTrivyDB(meta)
		if err != nil {
			c.Fatalf("the Trivy server has not downloaded its DB: %v", err)
		}
		c.Logf("Trivy DB v%d updated %s, downloaded %s", db.Version, db.UpdatedAt.Format(time.RFC3339), db.DownloadedAt.Format(time.RFC3339))
		r.update(func(s *p8State) { s.checksOn = true })
		images, err := l.Node1.Kubectl(c.Ctx(), "-n", imagecheck.Namespace, "get", "podtemplate", imagecheck.PodTemplateName,
			"-o", "jsonpath={.template.spec.containers[*].image}")
		if err != nil {
			c.Fatalf("%v", err)
		}
		if got := strings.Fields(images); !slices.Equal(got, []string{imagecheck.DefaultTrivyImage, imagecheck.DefaultCosignImage}) {
			c.Errorf("PodTemplate %s/%s has images %q, want %s and %s", imagecheck.Namespace, imagecheck.PodTemplateName,
				got, imagecheck.DefaultTrivyImage, imagecheck.DefaultCosignImage)
		}
	})

	l.Item(t, "signed-image-passes", 20*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, true)
		rep := p8ImageCheck(c, s.refs.Signed)
		if err := imagelab.CheckSigned(rep, s.refs.Signed, s.pinned.Signed, imagelab.KeyFingerprint(s.pub)); err != nil {
			c.Errorf("image check of the signed image: %v", err)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "image-check", s.refs.Signed, "-w")
		if err != nil {
			c.Fatalf("bootyctl fleet image-check %s -w: %v\n%s", s.refs.Signed, err, out)
		}
		for _, want := range []string{"image check " + s.refs.Signed + ": done\n", "  signature: verified by key[0]"} {
			if !strings.Contains(out, want) {
				c.Errorf("bootyctl fleet image-check %s -w printed\n%s\nwithout %q", s.refs.Signed, out, want)
			}
		}
	})

	l.Item(t, "unsigned-image-fails", 20*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, false)
		rep := p8ImageCheck(c, s.refs.Unsigned)
		if err := imagelab.CheckUnsigned(rep, s.refs.Unsigned, s.pinned.Unsigned, imagelab.KeyFingerprint(s.pub)); err != nil {
			c.Errorf("image check of the unsigned image: %v", err)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "image-check", s.refs.Unsigned, "-w")
		p8WantBlocked(c, s.refs.Unsigned, out, err, "  BLOCKED: "+imagelab.NoSignature)
	})

	l.Item(t, "vuln-image-fails", 20*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, true)
		rep := p8ImageCheck(c, s.refs.Vuln)
		n, err := imagelab.CheckVulnerable(rep, s.refs.Vuln, s.pinned.Vuln, imagelab.KeyFingerprint(s.pub))
		if err != nil {
			c.Errorf("image check of the vulnerable image: %v", err)
		}
		if n > 0 {
			r.update(func(s *p8State) { s.critical = n })
		}
		c.Logf("%s has %d %s findings", s.refs.Vuln, n, imagelab.Severity)
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "image-check", s.refs.Vuln, "-w")
		p8WantBlocked(c, s.refs.Vuln, out, err, "  BLOCKED: "+imagelab.VulnReason(n))
	})

	l.Item(t, "apply-blocked", 20*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, false)
		if s.baseline == "" {
			c.Skipf("needs fleet %s from baseline", p8Fleet)
		}
		f, ok, err := p8ListFleet(c, p8Fleet)
		if err != nil || !ok {
			c.Fatalf("fleet %s: found %v, %v", p8Fleet, ok, err)
		}
		_, err = p8Apply(c, p8WriteManifest(c, f.Fleet, s.refs.Unsigned), "")
		want := "PUT /api/fleet/fleets/" + p8Fleet + " (409): image blocked: " + imagelab.NoSignature
		if err == nil || !strings.Contains(err.Error(), want) {
			c.Errorf("bootyctl fleet fleets apply of %s with %s: %v; want an error containing %q", p8Fleet, s.refs.Unsigned, err, want)
		}
		f, _, err = p8ListFleet(c, p8Fleet)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if f.OSImage != s.baseline {
			c.Errorf("fleet %s now rolls out %s, want %s unchanged (item restore puts it back)", p8Fleet, f.OSImage, s.baseline)
		}
	})

	l.Item(t, "apply-override", 35*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, true)
		if err := p8DeleteProbe(c); err != nil {
			c.Fatalf("%v", err)
		}
		path := p8WriteManifest(c, imagelab.NewProbeFleet(), s.refs.Vuln)
		_, err := p8Apply(c, path, "")
		want := "POST /api/fleet/fleets (409): image blocked: "
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), " vulnerabilities at or above "+imagelab.Severity) {
			c.Fatalf("bootyctl fleet fleets apply of %s with %s: %v; want a 409 that blocks its vulnerabilities", imagelab.ProbeFleet, s.refs.Vuln, err)
		}
		out, err := p8Apply(c, path, s.refs.Vuln)
		if err != nil {
			c.Fatalf("bootyctl fleet fleets apply --override-image-check %s: %v\n%s", s.refs.Vuln, err, out)
		}
		r.update(func(s *p8State) { s.probe = true })
		if last := p8LastLine(out); last != "created "+imagelab.ProbeFleet {
			c.Errorf("bootyctl fleet fleets apply --override-image-check printed %q, want it to end with \"created %s\"", out, imagelab.ProbeFleet)
		}
		f, ok, err := p8ListFleet(c, imagelab.ProbeFleet)
		if err != nil || !ok || f.OSImage != s.pinned.Vuln {
			c.Errorf("fleet %s rolls out %q (found %v, %v), want the pinned %s", imagelab.ProbeFleet, f.OSImage, ok, err, s.pinned.Vuln)
		}
	})

	l.Item(t, "override-audited", 5*time.Minute, func(c *labtest.C) {
		s := r.get()
		if !s.probe {
			c.Skipf("needs the override from apply-override")
		}
		e, ok := imagelab.FindOverride(p8Audit(c), imagelab.ProbeFleet, s.refs.Vuln)
		if !ok {
			c.Fatalf("%s on node1 has no %s entry for fleet/%s image %s", imagelab.AuditFile, imagelab.OverrideEvent, imagelab.ProbeFleet, s.refs.Vuln)
		}
		b, _ := json.MarshalIndent(e, "", "  ")
		c.Artifact("override.json", b)
		if err := imagelab.CheckOverride(e, "POST", "/api/fleet/fleets", s.critical); err != nil {
			c.Errorf("override audit entry: %v", err)
		}
	})

	l.Item(t, "rollback-override", 45*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, true)
		if !s.probe {
			c.Skipf("needs fleet %s from apply-override", imagelab.ProbeFleet)
		}
		out, err := p8Apply(c, p8WriteManifest(c, imagelab.NewProbeFleet(), s.refs.Signed), "")
		if err != nil {
			c.Fatalf("bootyctl fleet fleets apply of %s with %s: %v\n%s", imagelab.ProbeFleet, s.refs.Signed, err, out)
		}
		if last := p8LastLine(out); last != "replaced "+imagelab.ProbeFleet {
			c.Fatalf("bootyctl fleet fleets apply printed %q, want it to end with \"replaced %s\"", out, imagelab.ProbeFleet)
		}
		var tv string
		err = labenv.Eventually(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
			out, err := l.Node1.Bootyctl(ctx, "fleet", "fleets", "versions", imagelab.ProbeFleet)
			if err != nil {
				return err
			}
			vs, err := imagelab.ParseVersions(out)
			if err != nil {
				return err
			}
			if len(vs) == 0 || vs[0].Image != s.pinned.Signed {
				return fmt.Errorf("the newest template version of %s does not have %s:\n%s", imagelab.ProbeFleet, s.pinned.Signed, out)
			}
			for _, v := range vs[1:] {
				if v.Image == s.pinned.Vuln {
					tv = v.Name
					return nil
				}
			}
			return fmt.Errorf("no template version of %s has %s:\n%s", imagelab.ProbeFleet, s.pinned.Vuln, out)
		})
		if err != nil {
			c.Fatalf("%v", err)
		}
		// The rollback writes the pinned vulnerable image. Finish its check
		// first, so that the gate blocks it instead of answering "running".
		if rep := p8ImageCheck(c, s.pinned.Vuln); !rep.Decision.Blocked {
			c.Fatalf("the image check lets %s through; want it blocked", s.pinned.Vuln)
		}
		args := []string{"fleet", "fleets", "rollback", imagelab.ProbeFleet, "--to", tv, "--confirm", imagelab.ProbeFleet}
		_, err = l.Node1.Bootyctl(c.Ctx(), args...)
		want := "POST /api/fleet/fleets/" + imagelab.ProbeFleet + "/rollback (409): image blocked: "
		if err == nil || !strings.Contains(err.Error(), want) {
			c.Fatalf("bootyctl fleet fleets rollback %s --to %s: %v; want an error containing %q", imagelab.ProbeFleet, tv, err, want)
		}
		out, err = l.Node1.Bootyctl(c.Ctx(), append(args, "--override-image-check", s.pinned.Vuln)...)
		if err != nil {
			c.Fatalf("bootyctl fleet fleets rollback %s --override-image-check: %v\n%s", imagelab.ProbeFleet, err, out)
		}
		if last := p8LastLine(out); last != "rolled back "+imagelab.ProbeFleet {
			c.Errorf("bootyctl fleet fleets rollback printed %q, want it to end with \"rolled back %s\"", out, imagelab.ProbeFleet)
		}
		if f, _, err := p8ListFleet(c, imagelab.ProbeFleet); err != nil || f.OSImage != s.pinned.Vuln {
			c.Errorf("fleet %s rolls out %q (%v), want %s", imagelab.ProbeFleet, f.OSImage, err, s.pinned.Vuln)
		}
		e, ok := imagelab.FindOverride(p8Audit(c), imagelab.ProbeFleet, s.pinned.Vuln)
		if !ok {
			c.Fatalf("%s on node1 has no %s entry for the rollback of %s", imagelab.AuditFile, imagelab.OverrideEvent, imagelab.ProbeFleet)
		}
		if err := imagelab.CheckOverride(e, "POST", "/api/fleet/fleets/"+imagelab.ProbeFleet+"/rollback", s.critical); err != nil {
			c.Errorf("rollback override audit entry: %v", err)
		}
	})

	l.Item(t, "resume-override", 5*time.Minute, func(c *labtest.C) {
		if !r.get().probe {
			c.Skipf("needs fleet %s from apply-override", imagelab.ProbeFleet)
		}
		f, ok, err := p8ListFleet(c, imagelab.ProbeFleet)
		if err != nil || !ok {
			c.Fatalf("fleet %s: found %v, %v", imagelab.ProbeFleet, ok, err)
		}
		// The probe fleet has no devices, so its rollout is never suspended:
		// the server decodes the body, override included, and refuses before
		// the image gate. Resume keeps the OS image, so the gate never sees
		// the override; this item checks that the CLI takes the flag, and the
		// bootyctl unit test checks that the body carries it.
		_, err = l.Node1.Bootyctl(c.Ctx(), "fleet", "fleets", "resume", imagelab.ProbeFleet, "--confirm", imagelab.ProbeFleet,
			"--override-image-check", f.OSImage)
		want := "POST /api/fleet/fleets/" + imagelab.ProbeFleet + "/resume (409): rollout cannot be resumed"
		if err == nil || !strings.Contains(err.Error(), want) {
			c.Errorf("bootyctl fleet fleets resume %s --override-image-check: %v; want an error containing %q", imagelab.ProbeFleet, err, want)
		}
	})

	// F12: Booty keeps a failed image check for its error TTL instead of
	// restarting it on the next write, so a write without an override gets
	// 409 "image check failed" and one with the override goes through and
	// is audited with the error. refs.Missing is never pushed, so its check
	// fails.
	l.Item(t, "apply-override-check-error", 15*time.Minute, func(c *labtest.C) {
		s := p8Ready(c, r, false)
		if !s.probe {
			c.Skipf("needs fleet %s from apply-override", imagelab.ProbeFleet)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "image-check", s.refs.Missing, "-w", "--json")
		c.Artifact("image-check-missing.json", []byte(out))
		if err != nil {
			c.Fatalf("bootyctl fleet image-check %s -w --json: %v", s.refs.Missing, err)
		}
		rep, err := imagelab.ParseImageCheck(out)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if rep.State != imagecheck.StateError {
			c.Fatalf("the image check of the unpushed %s ended %q, want %q", s.refs.Missing, rep.State, imagecheck.StateError)
		}
		path := p8WriteManifest(c, imagelab.NewProbeFleet(), s.refs.Missing)
		args := []string{"fleet", "fleets", "apply", "-f", path}
		_, err = l.Node1.Bootyctl(c.Ctx(), args...)
		want := "PUT /api/fleet/fleets/" + imagelab.ProbeFleet + " (409): image check failed ("
		if err == nil || !strings.Contains(err.Error(), want) {
			c.Fatalf("bootyctl fleet fleets apply of %s with %s: %v; want an error containing %q", imagelab.ProbeFleet, s.refs.Missing, err, want)
		}
		out, err = l.Node1.Bootyctl(c.Ctx(), append(args, "--override-image-check", s.refs.Missing)...)
		if err != nil {
			c.Fatalf("bootyctl fleet fleets apply --override-image-check %s: %v\n%s", s.refs.Missing, err, out)
		}
		if last := p8LastLine(out); last != "replaced "+imagelab.ProbeFleet {
			c.Errorf("bootyctl fleet fleets apply --override-image-check %s printed %q, want it to end with \"replaced %s\"", s.refs.Missing, out, imagelab.ProbeFleet)
		}
		e, ok := imagelab.FindOverride(p8Audit(c), imagelab.ProbeFleet, s.refs.Missing)
		if !ok {
			c.Fatalf("%s on node1 has no %s entry for fleet/%s image %s", imagelab.AuditFile, imagelab.OverrideEvent, imagelab.ProbeFleet, s.refs.Missing)
		}
		route := "/api/fleet/fleets/" + imagelab.ProbeFleet
		if e.Method != "PUT" || e.Route != route || e.Status != 200 || e.Result != "ok" || e.User == "" || e.Role < auth.RoleOperator ||
			!strings.HasPrefix(e.Reason, "image check failed: ") {
			b, _ := json.MarshalIndent(e, "", "  ")
			c.Errorf("override audit entry\n%s\nwant PUT %s, 200 ok, by a named operator or admin, reason \"image check failed: ...\"", b, route)
		}
	})

	l.Item(t, "restore", 25*time.Minute, func(c *labtest.C) {
		s := r.get()
		if err := p8DeleteProbe(c); err != nil {
			c.Errorf("%v", err)
		}
		// The throwaway key is deleted with the run and the ttl.sh images
		// expire, so image checks go off again.
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "fleet", "--image-checks=false")
		if err != nil {
			c.Errorf("bootyctl platform fleet --image-checks=false: %v\n%s", err, out)
		}
		if s.baseline != "" {
			f, ok, err := p8ListFleet(c, p8Fleet)
			switch {
			case err != nil:
				c.Errorf("%v", err)
			case !ok:
				c.Errorf("fleet %s is gone", p8Fleet)
			case f.OSImage != s.baseline:
				out, err := p8Apply(c, p8WriteManifest(c, f.Fleet, s.baseline), "")
				if err != nil {
					c.Errorf("restore fleet %s to %s: %v\n%s", p8Fleet, s.baseline, err, out)
				} else {
					l.Note("phase 8 restored fleet %s to %s (it had %s)", p8Fleet, s.baseline, f.OSImage)
				}
			}
		}
		if _, err := l.Node1.Run(c.Ctx(), "rm -rf "+labenv.ShellQuote(p8Dir)); err != nil {
			c.Errorf("remove %s on node1: %v", p8Dir, err)
		}
	})

	// F22: the flightctl chart has a post-delete hook, and Argo CD renders
	// the Application's sources again to run it. Booty keeps flightctl/
	// in Git until the Application is gone, then prunes it. Phase 8 is the
	// last phase, and no run resumes from the checkpoint after it.
	l.Item(t, "fleet-disable", 25*time.Minute, func(c *labtest.C) {
		repo, err := zfslab.BootstrapRepo([]byte(zfsCtl(c, "platform", "status", "--json")))
		if err != nil {
			c.Fatalf("%v", err)
		}
		top, err := p8RepoTop(c.Ctx(), l, repo)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !slices.Contains(top, "flightctl") {
			c.Fatalf("the GitOps repo %s has no flightctl/ before the disable", repo)
		}
		since := time.Now().Add(-2 * time.Minute) // node1's clock may lag
		if out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "fleet", "--disable"); err != nil {
			c.Fatalf("bootyctl platform fleet --disable: %v\n%s", err, out)
		}
		early := false
		deletionErrors := map[string]bool{}
		err = labenv.Eventually(c.Ctx(), 10*time.Minute, 15*time.Second, func(ctx context.Context) error {
			// The repo first: an Application seen afterwards existed then.
			top, err := p8RepoTop(ctx, l, repo)
			if err != nil {
				return err
			}
			inGit := slices.Contains(top, "flightctl")
			raw, err := l.Node1.Kubectl(ctx, "-n", "argocd", "get", "applications.argoproj.io", "flightctl", "--ignore-not-found", "-o", "json")
			if err != nil {
				return err
			}
			if strings.TrimSpace(raw) == "" {
				return nil
			}
			app, err := fleetlab.ParseApp([]byte(raw))
			if err != nil {
				return err
			}
			early = early || !inGit
			if msg, ok := app.Conditions["DeletionError"]; ok {
				deletionErrors[msg] = true
			}
			return fmt.Errorf("argocd application flightctl still exists (%s)", p8AppStatus(app))
		})
		// Errorf, not Fatalf: the item still reports the cleanup Job's
		// events, which may tell why the Application stayed.
		gone := err == nil
		if !gone {
			c.Errorf("after the disable: %v", err)
		}
		if early {
			c.Errorf("flightctl/ left the GitOps repo while the Application still existed (F22)")
		}
		for _, msg := range slices.Sorted(maps.Keys(deletionErrors)) {
			c.Errorf("the Application had DeletionError %q before it was gone", msg)
		}
		ev, err := l.Node1.Kubectl(c.Ctx(), "-n", platform.FleetNamespace, "get", "events",
			"--field-selector", "involvedObject.kind=Job,involvedObject.name="+fleetlab.CleanupJob, "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		switch done, reasons, err := fleetlab.JobCompleted([]byte(ev), fleetlab.CleanupJob, since); {
		case err != nil:
			c.Errorf("%v", err)
		case !done:
			c.Errorf("Job %s/%s has no Completed event since the disable (events %v): the chart's post-delete hook did not run", platform.FleetNamespace, fleetlab.CleanupJob, reasons)
		}
		if !gone {
			return // Booty keeps flightctl/ in Git while the Application exists
		}
		err = labenv.Eventually(c.Ctx(), 3*time.Minute, 15*time.Second, func(ctx context.Context) error {
			top, err := p8RepoTop(ctx, l, repo)
			if err != nil {
				return err
			}
			if slices.Contains(top, "flightctl") {
				return errors.New("flightctl/ is still in the GitOps repo")
			}
			return nil
		})
		if err != nil {
			c.Errorf("after the Application is gone: %v (Booty checks every 15 s)", err)
		}
	})
}

// p8RepoTop returns the names at the top of the GitOps repo. It returns a
// Gitea error, so that a poll retries it.
func p8RepoTop(ctx context.Context, l *labtest.Lab, repo string) ([]string, error) {
	var es []gitea.ContentEntry
	if err := p5GiteaGet(ctx, l, "/api/v1/repos/"+repo+"/contents?ref="+telemetrylab.GiteaBranch, &es); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name)
	}
	return names, nil
}

// p8AppStatus describes the flightctl Application for the fleet-disable
// wait: its state, its last operation and its conditions (type: message),
// sorted by type.
func p8AppStatus(app fleetlab.App) string {
	op := "no operation"
	if app.OpPhase != "" {
		op = fmt.Sprintf("last operation %s: %s", app.OpPhase, app.OpMessage)
	}
	conds := make([]string, 0, len(app.Conditions))
	for _, t := range slices.Sorted(maps.Keys(app.Conditions)) {
		conds = append(conds, t+": "+app.Conditions[t])
	}
	cond := "no conditions"
	if len(conds) > 0 {
		cond = "conditions " + strings.Join(conds, "; ")
	}
	return fmt.Sprintf("deleting: %t, %s, %s, %s", app.Deleting, app.State(), op, cond)
}

// p8Ready returns the phase state. It skips the item unless the images are
// pushed and image checks are on, and with signed, the images are signed.
func p8Ready(c *labtest.C, r *p8Run, signed bool) p8State {
	s := r.get()
	switch {
	case s.refs.Signed == "":
		c.Skipf("needs the images from push-images")
	case !s.checksOn:
		c.Skipf("needs image checks from enable-image-checks")
	case signed && !s.signed:
		c.Skipf("needs the signatures from sign-images")
	}
	return s
}

// p8ListFleet finds fleet name in `bootyctl fleet fleets list --json`.
func p8ListFleet(c *labtest.C, name string) (imagelab.ListedFleet, bool, error) {
	out, err := c.Lab().Node1.Bootyctl(c.Ctx(), "fleet", "fleets", "list", "--json")
	if err != nil {
		return imagelab.ListedFleet{}, false, fmt.Errorf("bootyctl fleet fleets list --json: %w", err)
	}
	return imagelab.FindFleet(out, name)
}

// p8DeleteProbe deletes the probe fleet if it exists.
func p8DeleteProbe(c *labtest.C) error {
	_, ok, err := p8ListFleet(c, imagelab.ProbeFleet)
	if err != nil || !ok {
		return err
	}
	out, err := c.Lab().Node1.Bootyctl(c.Ctx(), "fleet", "fleets", "delete", imagelab.ProbeFleet, "--confirm", imagelab.ProbeFleet)
	if err != nil {
		return fmt.Errorf("bootyctl fleet fleets delete %s: %w", imagelab.ProbeFleet, err)
	}
	if last := p8LastLine(out); last != "deleted "+imagelab.ProbeFleet {
		return fmt.Errorf("bootyctl fleet fleets delete %s printed %q", imagelab.ProbeFleet, out)
	}
	return nil
}

// p8WriteManifest writes f with OS image image to p8Dir/<name>.json on
// node1 and returns the path.
func p8WriteManifest(c *labtest.C, f fleet.Fleet, image string) string {
	b, err := imagelab.FleetManifest(f, image)
	if err != nil {
		c.Fatalf("%v", err)
	}
	path := p8Dir + "/" + f.Metadata.Name + ".json"
	if _, err := c.Lab().Node1.Run(c.Ctx(), "install -d -m 0700 "+labenv.ShellQuote(p8Dir)); err != nil {
		c.Fatalf("%v", err)
	}
	if _, err := c.Lab().Node1.Run(c.Ctx(), labenv.WriteFileScript(path, string(b), 0o644)); err != nil {
		c.Fatalf("write %s on node1: %v", path, err)
	}
	return path
}

// p8Apply runs `bootyctl fleet fleets apply -f path`, with
// --override-image-check override when override is set. While the image
// check that the write starts is running, the server answers 409 "image
// check running"; p8Apply retries until the answer is something else.
func p8Apply(c *labtest.C, path, override string) (string, error) {
	args := []string{"fleet", "fleets", "apply", "-f", path}
	if override != "" {
		args = append(args, "--override-image-check", override)
	}
	var out string
	var err error
	werr := labenv.Eventually(c.Ctx(), 15*time.Minute, 15*time.Second, func(ctx context.Context) error {
		out, err = c.Lab().Node1.Bootyctl(ctx, args...)
		if err != nil && strings.Contains(err.Error(), "image check running for") {
			return err
		}
		return nil
	})
	if werr != nil {
		return out, werr
	}
	return out, err
}

// p8ImageCheck runs `bootyctl fleet image-check <image> -w --json`, keeps
// the output as an artifact and returns the finished report.
func p8ImageCheck(c *labtest.C, image string) imagecheck.Report {
	out, err := c.Lab().Node1.Bootyctl(c.Ctx(), "fleet", "image-check", image, "-w", "--json")
	c.Artifact("image-check.json", []byte(out))
	if err != nil {
		c.Fatalf("bootyctl fleet image-check %s -w --json: %v", image, err)
	}
	rep, err := imagelab.ParseImageCheck(out)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if rep.State == imagecheck.StateError {
		c.Fatalf("the image check of %s failed: %s", image, rep.Error)
	}
	return rep
}

// p8WantBlocked checks that `bootyctl fleet image-check <image> -w` failed
// with "image blocked by policy" after printing want.
func p8WantBlocked(c *labtest.C, image, out string, err error, want string) {
	if err == nil || !strings.Contains(err.Error(), "image blocked by policy") {
		c.Errorf("bootyctl fleet image-check %s -w: %v; want the error \"image blocked by policy\"", image, err)
	}
	if !strings.Contains(out, want) {
		c.Errorf("bootyctl fleet image-check %s -w printed\n%s\nwithout %q", image, out, want)
	}
}

// p8Audit reads the tail of Booty's audit log on node1.
func p8Audit(c *labtest.C) []auth.AuditEntry {
	out, err := c.Lab().Node1.Run(c.Ctx(), "tail -n 2000 "+labenv.ShellQuote(imagelab.AuditFile))
	if err != nil {
		c.Fatalf("read %s on node1: %v", imagelab.AuditFile, err)
	}
	es, err := imagelab.ParseAudit(out)
	if err != nil {
		c.Fatalf("%s on node1: %v", imagelab.AuditFile, err)
	}
	return es
}

// p8LastLine is the last line of out.
func p8LastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return lines[len(lines)-1]
}
