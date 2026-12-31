package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/imagecheck"
	"github.com/jeefy/booty/pkg/zfs/service"
)

// Fleets, template versions and rollouts (/api/fleet/fleets/...).
//
// GitOps: a fleet whose metadata.owner is "ResourceSync/<name>" is
// defined in a Git repository that flightctl syncs; flightctl refuses
// spec and label changes to it from the API. Booty never writes such a
// fleet: every mutation answers mode "patch" with the YAML merge patch
// (and the full manifest) to commit to the ResourceSync's repository.

// Write modes.
const (
	fleetModeApplied = "applied"
	fleetModePatch   = "patch"
	fleetModeDeleted = "deleted"
)

// fleetWriteResult says what a mutation did.
type fleetWriteResult struct {
	Mode  string       `json:"mode"`
	Fleet *fleet.Fleet `json:"fleet,omitempty"`
	// GitOps is set in patch mode.
	GitOps *fleetGitOps `json:"gitops,omitempty"`
	// ImageCheck is the check of a changed OS image (also in patch mode).
	ImageCheck *imagecheck.Report `json:"imageCheck,omitempty"`
}

// fleetGitOps tells the user where to commit a change.
type fleetGitOps struct {
	ResourceSync   string `json:"resourceSync"`
	Repository     string `json:"repository,omitempty"`
	RepositoryURL  string `json:"repositoryURL,omitempty"`
	TargetRevision string `json:"targetRevision,omitempty"`
	Path           string `json:"path,omitempty"`
	// Patch is a YAML merge patch from the synced fleet to the change
	// ("" for a delete: remove the fleet from the repository).
	Patch string `json:"patch"`
	// Manifest is the whole fleet after the change.
	Manifest string `json:"manifest,omitempty"`
	Message  string `json:"message"`
}

// fleetDetail is GET /api/fleet/fleets/<name>.
type fleetDetail struct {
	Fleet     fleet.Fleet         `json:"fleet"`
	ManagedBy string              `json:"managedBy,omitempty"`
	Rollout   fleet.RolloutStatus `json:"rollout"`
}

// fleetSummary is one row of GET /api/fleet/fleets.
type fleetSummary struct {
	fleet.Fleet
	ManagedBy string `json:"managedBy,omitempty"`
	OSImage   string `json:"osImage,omitempty"`
}

func fleetsRoute(method string, parts []string) fleetHandler {
	n := len(parts)
	if n == 1 && parts[0] == "gitsources" && method == http.MethodGet {
		return fleetGitSources
	}
	if n == 0 || parts[0] != "fleets" {
		return nil
	}
	switch {
	case n == 1 && method == http.MethodGet:
		return fleetList
	case n == 1 && method == http.MethodPost:
		return fleetCreate
	case n == 2 && method == http.MethodGet:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) { fleetGet(c, w, r, parts[1]) }
	case n == 2 && method == http.MethodPut:
		return func(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetReplace(s, c, w, r, parts[1])
		}
	case n == 2 && method == http.MethodDelete:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetDelete(c, w, r, parts[1])
		}
	case n == 3 && parts[2] == "templateversions" && method == http.MethodGet:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			tvs, err := c.ListTemplateVersions(r.Context(), parts[1])
			fleetReply(w, map[string]any{"items": tvs}, err)
		}
	case n == 4 && parts[2] == "templateversions" && method == http.MethodGet:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			tv, err := c.GetTemplateVersion(r.Context(), parts[1], parts[3])
			fleetReply(w, tv, err)
		}
	case n == 3 && parts[2] == "rollout" && method == http.MethodGet:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			d, _, err := loadFleetDetail(r.Context(), c, parts[1])
			if err != nil {
				fleetError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, d.Rollout)
		}
	case n == 3 && parts[2] == "pause" && method == http.MethodPost:
		return fleetPause
	case n == 3 && parts[2] == "resume" && method == http.MethodPost:
		return func(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetResume(s, c, w, r, parts[1])
		}
	case n == 3 && parts[2] == "rollback" && method == http.MethodPost:
		return func(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetRollback(s, c, w, r, parts[1])
		}
	}
	return nil
}

func fleetList(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	fs, err := c.ListFleets(r.Context())
	if err != nil {
		fleetError(w, err)
		return
	}
	out := make([]fleetSummary, 0, len(fs))
	for _, f := range fs {
		out = append(out, fleetSummary{Fleet: f, ManagedBy: f.ManagedBy(), OSImage: f.Spec.Template.OSImage()})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func loadFleetDetail(ctx context.Context, c *fleet.Client, name string) (*fleetDetail, []fleet.Device, error) {
	f, err := c.GetFleet(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	devs, err := c.ListDevices(ctx, fleet.DeviceQuery{FieldSelector: "metadata.owner=Fleet/" + name})
	if err != nil {
		return nil, nil, err
	}
	return &fleetDetail{Fleet: *f, ManagedBy: f.ManagedBy(), Rollout: fleet.Rollout(*f, devs)}, devs, nil
}

func fleetGet(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	d, _, err := loadFleetDetail(r.Context(), c, name)
	fleetReply(w, d, err)
}

// fleetBody is the body of POST /fleets and PUT /fleets/<name>.
type fleetBody struct {
	Fleet json.RawMessage `json:"fleet"`
	// ImageCheckOverride (the new OS image, typed) lets the write go
	// through whatever the image check's state; audited.
	ImageCheckOverride string `json:"imageCheckOverride,omitempty"`
}

func readFleetBody(w http.ResponseWriter, r *http.Request) (fleet.Fleet, string, error) {
	var b fleetBody
	var f fleet.Fleet
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, 1<<20), &b); err != nil {
		return f, "", err
	}
	if len(b.Fleet) == 0 {
		return f, "", errors.New("fleet is required")
	}
	// The fleet document itself is decoded leniently: a fleet fetched
	// from GET (status, annotations, owner) can be sent back edited.
	if err := json.Unmarshal(b.Fleet, &f); err != nil {
		return f, "", err
	}
	return f, strings.TrimSpace(b.ImageCheckOverride), nil
}

func fleetBadRequest(w http.ResponseWriter, err error) {
	writeError(w, http.StatusBadRequest, err.Error())
}

func fleetCreate(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	f, override, err := readFleetBody(w, r)
	if err == nil {
		err = fleet.ValidateFleet(f)
	}
	if err == nil {
		err = validLabels(f.Metadata.Labels)
	}
	if err != nil {
		fleetBadRequest(w, err)
		return
	}
	g := s.gateImage(r, nil, f, override)
	if g.stop != 0 {
		writeJSON(w, g.stop, map[string]any{"error": g.message, "imageCheck": g.report})
		return
	}
	g.apply(&f)
	out, err := c.CreateFleet(r.Context(), f)
	if err != nil {
		fleetError(w, err)
		return
	}
	s.auditOverride(r, g, f.Metadata.Name)
	writeJSON(w, http.StatusCreated, fleetWriteResult{Mode: fleetModeApplied, Fleet: out, ImageCheck: g.report})
}

func fleetReplace(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	f, override, err := readFleetBody(w, r)
	if err == nil && f.Metadata.Name != name {
		err = fmt.Errorf("metadata.name %q does not match %q", f.Metadata.Name, name)
	}
	if err != nil {
		fleetBadRequest(w, err)
		return
	}
	cur, err := c.GetFleet(r.Context(), name)
	if err != nil {
		fleetError(w, err)
		return
	}
	writeFleetGated(s, r, c, w, *cur, f, override)
}

// writeFleetGated runs the image gate (pinning a checked image to its
// digest), then writes the fleet. Every write that changes the OS image
// goes through here, rollback and resume included. GitOps fleets are
// never blocked (Booty does not write them): the report rides along with
// the patch.
func writeFleetGated(s *Server, r *http.Request, c *fleet.Client, w http.ResponseWriter, cur, desired fleet.Fleet, override string) {
	g := s.gateImage(r, &cur, desired, override)
	if g.stop != 0 && cur.ManagedBy() == "" {
		writeJSON(w, g.stop, map[string]any{"error": g.message, "imageCheck": g.report})
		return
	}
	g.apply(&desired)
	if writeFleetReport(r.Context(), c, w, cur, desired, g.report) == fleetModeApplied {
		s.auditOverride(r, g, desired.Metadata.Name)
	}
}

// writeFleetReport replaces cur with desired, or returns the GitOps
// patch, and returns the mode written ("" on error).
func writeFleetReport(ctx context.Context, c *fleet.Client, w http.ResponseWriter, cur, desired fleet.Fleet, rep *imagecheck.Report) string {
	if err := fleet.ValidateFleet(desired); err != nil {
		fleetBadRequest(w, err)
		return ""
	}
	if err := validLabels(desired.Metadata.Labels); err != nil {
		fleetBadRequest(w, err)
		return ""
	}
	if rs := cur.ManagedBy(); rs != "" {
		g := fleetGitOpsFor(ctx, c, rs)
		g.Patch = service.YAML(service.MergePatch(fleet.Manifest(cur), fleet.Manifest(desired)))
		g.Manifest = service.YAML(fleet.Manifest(desired))
		g.Message = fmt.Sprintf("fleet %s is synced from Git by ResourceSync %s; commit this change there (Booty did not apply it)", cur.Metadata.Name, rs)
		writeJSON(w, http.StatusOK, fleetWriteResult{Mode: fleetModePatch, GitOps: g, ImageCheck: rep})
		return fleetModePatch
	}
	out, err := c.ReplaceFleet(ctx, desired)
	if err != nil {
		fleetError(w, err)
		return ""
	}
	writeJSON(w, http.StatusOK, fleetWriteResult{Mode: fleetModeApplied, Fleet: out, ImageCheck: rep})
	return fleetModeApplied
}

// fleetGitOpsFor locates the ResourceSync's repository (best effort).
func fleetGitOpsFor(ctx context.Context, c *fleet.Client, rsName string) *fleetGitOps {
	g := &fleetGitOps{ResourceSync: rsName}
	rs, err := c.GetResourceSync(ctx, rsName)
	if err != nil {
		return g
	}
	g.Repository, g.TargetRevision, g.Path = rs.Spec.Repository, rs.Spec.TargetRevision, rs.Spec.Path
	if repos, err := c.ListRepositories(ctx); err == nil {
		for _, r := range repos {
			if r.Metadata.Name == rs.Spec.Repository {
				g.RepositoryURL = r.Spec.URL
			}
		}
	}
	return g
}

// confirmBody carries the typed confirmation (the fleet's name).
type confirmBody struct {
	Confirm string `json:"confirm"`
	// TemplateVersion is the rollback target.
	TemplateVersion string `json:"templateVersion,omitempty"`
	// SuccessThreshold is the resume threshold ("" = last batch's).
	SuccessThreshold string `json:"successThreshold,omitempty"`
	// ImageCheckOverride (the new OS image, typed) lets the write go
	// through whatever the image check's state; audited.
	ImageCheckOverride string `json:"imageCheckOverride,omitempty"`
}

func readConfirm(w http.ResponseWriter, r *http.Request, name string) (confirmBody, bool) {
	var b confirmBody
	if err := decodeOptional(w, r, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return b, false
	}
	if b.Confirm != name {
		writeError(w, http.StatusPreconditionFailed, fmt.Sprintf("type the fleet name (%s) as confirm", name))
		return b, false
	}
	return b, true
}

func fleetDelete(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	if r.URL.Query().Get("confirm") != name {
		writeError(w, http.StatusPreconditionFailed, fmt.Sprintf("type the fleet name (%s) as ?confirm=", name))
		return
	}
	ctx := r.Context()
	cur, err := c.GetFleet(ctx, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	if rs := cur.ManagedBy(); rs != "" {
		g := fleetGitOpsFor(ctx, c, rs)
		g.Message = fmt.Sprintf("fleet %s is synced from Git by ResourceSync %s; remove it from the repository (Booty did not delete it)", name, rs)
		writeJSON(w, http.StatusOK, fleetWriteResult{Mode: fleetModePatch, GitOps: g})
		return
	}
	if err := c.DeleteFleet(ctx, name); err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fleetWriteResult{Mode: fleetModeDeleted})
}

// fleetPause: flightctl (v1.4) has no user-facing pause. Batch approval
// lives in controller-owned annotations the API strips from writes, and
// every rollout-policy edit that could hold a batch (selector, limit,
// per-batch threshold) changes the batch-sequence digest and restarts
// the rollout. Booty says so rather than faking a pause.
func fleetPause(_ *Server, _ *fleet.Client, w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotImplemented, "flightctl has no rollout pause: batches advance automatically while each one meets its success threshold. "+
		"To stop new devices from updating, roll back to the previous template version or set a batch sequence before changing the template")
}

func fleetResume(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	b, ok := readConfirm(w, r, name)
	if !ok {
		return
	}
	d, devs, err := loadFleetDetail(r.Context(), c, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	desired, err := fleet.Resume(d.Fleet, devs, b.SuccessThreshold)
	switch {
	case errors.Is(err, fleet.ErrNotResumable):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		fleetBadRequest(w, err)
		return
	}
	writeFleetGated(s, r, c, w, d.Fleet, desired, strings.TrimSpace(b.ImageCheckOverride))
}

func fleetRollback(s *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	b, ok := readConfirm(w, r, name)
	if !ok {
		return
	}
	if b.TemplateVersion == "" {
		writeError(w, http.StatusBadRequest, "templateVersion is required")
		return
	}
	ctx := r.Context()
	cur, err := c.GetFleet(ctx, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	tv, err := c.GetTemplateVersion(ctx, name, b.TemplateVersion)
	if err != nil {
		fleetError(w, err)
		return
	}
	desired, err := fleet.Rollback(*cur, *tv)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeFleetGated(s, r, c, w, *cur, desired, strings.TrimSpace(b.ImageCheckOverride))
}

// fleetGitSources lists ResourceSyncs (with their repository) for the
// GitOps view.
func fleetGitSources(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rss, err := c.ListResourceSyncs(ctx)
	if err != nil {
		fleetError(w, err)
		return
	}
	repos, err := c.ListRepositories(ctx)
	if err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resourceSyncs": rss, "repositories": repos})
}
