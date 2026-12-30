package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
)

// Image checks gate fleet rollouts: when a create/replace changes
// spec.template.spec.os.image, Booty needs a finished, passing Trivy +
// Cosign check of the new image. A running check answers 409 with the
// report (retry when done), and a blocked or failed one answers 409. A
// request carrying imageCheckOverride equal to the image goes through
// whatever the check says, running and failed included, and is audited.
// GitOps fleets are never written, so their patch carries the report.

// imageCheckPolicy is the effective policy and whether checks are on.
func (s *Server) imageCheckPolicy() (imagecheck.Policy, bool) {
	if s.imageCheckPolicyOverride != nil {
		return *s.imageCheckPolicyOverride, true
	}
	if s.platformManager == nil {
		return imagecheck.Policy{}, false
	}
	ic := s.platformManager.State().Addons.Fleet.ImageChecks
	return ic.Policy, ic.Enabled
}

// imageCheckService lazily builds the checker on the Kubernetes API.
func (s *Server) imageCheckService() *imagecheck.Service {
	s.imageChecksOnce.Do(func() {
		if s.imageChecks != nil {
			return
		}
		runner := &imagecheck.PodRunner{}
		if c, err := s.k8sClient(); err == nil && c != nil && c.Configured() {
			runner.Do = c.API().Do
		}
		s.imageChecks = &imagecheck.Service{Scanner: runner}
	})
	return s.imageChecks
}

// imageCheckBody is POST /api/fleet/imagechecks.
type imageCheckBody struct {
	Image string `json:"image"`
	Force bool   `json:"force,omitempty"`
}

// imageCheckResult wraps a report for the API.
type imageCheckResult struct {
	Enabled bool               `json:"enabled"`
	Report  *imagecheck.Report `json:"report,omitempty"`
}

func validImageRef(image string) error {
	if image == "" || len(image) > 512 || strings.ContainsAny(image, " \t\r\n\x00") || strings.HasPrefix(image, "-") {
		return fmt.Errorf("invalid image reference %q", image)
	}
	return nil
}

func (s *Server) handleImageChecks(w http.ResponseWriter, r *http.Request) {
	p, on := s.imageCheckPolicy()
	var image string
	force := false
	switch r.Method {
	case http.MethodGet:
		image = strings.TrimSpace(r.URL.Query().Get("image"))
	case http.MethodPost:
		var b imageCheckBody
		if err := decodeOptional(w, r, &b); err != nil {
			writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
			return
		}
		image, force = strings.TrimSpace(b.Image), b.Force
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !on {
		writeJSON(w, http.StatusOK, imageCheckResult{})
		return
	}
	if err := validImageRef(image); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	auth.SetAuditTarget(r, "imagecheck/"+image)
	svc := s.imageCheckService()
	var rep imagecheck.Report
	if r.Method == http.MethodGet {
		got, ok := svc.Get(image, p)
		if !ok {
			writeJSON(w, http.StatusOK, imageCheckResult{Enabled: true})
			return
		}
		rep = got
	} else {
		rep = svc.Start(image, p, force)
	}
	writeJSON(w, http.StatusOK, imageCheckResult{Enabled: true, Report: &rep})
}

// imageGate is the verdict for a write that changes the OS image.
type imageGate struct {
	report *imagecheck.Report
	// stop is the HTTP status to refuse with (0 = proceed).
	stop    int
	message string
	// image is the OS image to write: the digest the check scanned and
	// verified ("" = leave the desired image as is).
	image string
	// overridden: the user typed the image, so the write goes through
	// whatever the check's state (running, failed, blocked, no digest or
	// passed); audit once the write succeeded (auditOverride).
	overridden bool
}

// apply writes the gate's pinned image into f.
func (g imageGate) apply(f *fleet.Fleet) {
	if g.image != "" {
		f.Spec.Template.SetOSImage(g.image)
	}
}

// auditOverride records an accepted override after the write it allowed
// succeeded.
func (s *Server) auditOverride(r *http.Request, g imageGate, fleetName string) {
	if g.overridden && g.report != nil {
		s.auditImageOverride(r, fleetName, *g.report)
	}
}

// gateImage checks desired's OS image when it differs from cur's.
// override is the typed confirmation (must equal the image); it is read
// before the check's state, so it also goes through while the check runs
// (the tag is written unpinned) or after it failed. The check is started
// either way, so later writes find its report. A passing check pins the
// image to the digest it scanned (gate.image), so a tag moved after the
// check never reaches the devices.
func (s *Server) gateImage(_ *http.Request, cur *fleet.Fleet, desired fleet.Fleet, override string) imageGate {
	img := desired.Spec.Template.OSImage()
	if img == "" || (cur != nil && cur.Spec.Template.OSImage() == img) {
		return imageGate{}
	}
	p, on := s.imageCheckPolicy()
	if !on {
		return imageGate{}
	}
	rep := s.imageCheckService().Start(img, p, false)
	g := imageGate{report: &rep, image: rep.PinnedImage}
	switch {
	case override == img:
		g.overridden = true
	case rep.State == imagecheck.StateRunning:
		g.stop, g.message = http.StatusConflict, "image check running for "+img+"; retry when it finishes, or type the image as imageCheckOverride to roll out anyway"
	case rep.Passed() && rep.PinnedImage == "":
		g.stop, g.message = http.StatusConflict, "image check did not resolve a digest for "+img+"; type the image as imageCheckOverride to roll out the tag anyway"
	case rep.Passed():
		return g
	case rep.State == imagecheck.StateError:
		g.stop, g.message = http.StatusConflict, "image check failed ("+rep.Error+"); the result is kept for a few minutes: rerun it with bootyctl fleet image-check --force "+img+", or type the image as imageCheckOverride to roll out anyway"
	default:
		g.stop, g.message = http.StatusConflict, "image blocked: "+strings.Join(rep.Decision.Reasons, "; ")+"; type the image as imageCheckOverride to roll out anyway"
	}
	return g
}

func (s *Server) auditImageOverride(r *http.Request, fleetName string, rep imagecheck.Report) {
	id := auth.FromContext(r.Context())
	if id == nil {
		id = auth.Anonymous()
	}
	e := auth.AuditEntry{
		Time: s.now().UTC(), User: id.Username, Role: id.Role, Method: r.Method, Route: r.URL.Path,
		Target: "fleet/" + fleetName + " image " + rep.Image, Status: http.StatusOK, Result: "ok",
		Remote: r.RemoteAddr, Auth: id.Method, Event: "imagecheck.override", Reason: overrideReason(rep),
	}
	if s.auth != nil && s.auth.Audit != nil {
		s.auth.Audit.Record(e)
	}
}

// overrideReason is the audit reason of an override: what the check said
// when the override was accepted.
func overrideReason(rep imagecheck.Report) string {
	switch {
	case rep.State == imagecheck.StateRunning:
		return "image check still running"
	case rep.State == imagecheck.StateError:
		return "image check failed: " + rep.Error
	case rep.Decision.Blocked:
		return strings.Join(rep.Decision.Reasons, "; ")
	case rep.PinnedImage == "":
		return "image check did not resolve a digest"
	default:
		return "image check passed"
	}
}
