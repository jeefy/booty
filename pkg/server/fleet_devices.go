package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/jeefy/booty/pkg/fleet"
)

// Device actions and the rendered-spec drift view
// (/api/fleet/devices/<name>/{resume,decommission,rendered}).

func fleetDeviceRoute(method string, name, action string) fleetHandler {
	switch {
	case action == "resume" && method == http.MethodPost:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetResumeDevice(c, w, r, name)
		}
	case action == "decommission" && method == http.MethodPost:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) {
			fleetDecommissionDevice(c, w, r, name)
		}
	case action == "rendered" && method == http.MethodGet:
		return func(_ *Server, c *fleet.Client, w http.ResponseWriter, r *http.Request) { fleetRendered(c, w, r, name) }
	}
	return nil
}

// fleetResumeDevice resumes a device flightctl paused after a spec
// conflict. resumed is 0 when the device was not paused.
func fleetResumeDevice(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	n, err := c.ResumeDevice(r.Context(), name)
	if err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"device": name, "resumed": n})
}

// fleetDecommissionDevice is POST {target, confirm}: target Unenroll
// (default) or FactoryReset; confirm must be the device name.
func fleetDecommissionDevice(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	var b struct {
		Target  string `json:"target"`
		Confirm string `json:"confirm"`
	}
	if err := decodeOptional(w, r, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if b.Target == "" {
		b.Target = fleet.DecommissionUnenroll
	}
	if !fleet.ValidDecommissionTarget(b.Target) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("target must be %s or %s", fleet.DecommissionUnenroll, fleet.DecommissionFactoryReset))
		return
	}
	if b.Confirm != name {
		writeError(w, http.StatusPreconditionFailed, fmt.Sprintf("type the device name (%s) as confirm", name))
		return
	}
	d, err := c.DecommissionDevice(r.Context(), name, b.Target)
	if err != nil {
		fleetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"device": d, "target": b.Target})
}

// fleetRenderedView is GET /api/fleet/devices/<name>/rendered.
type fleetRenderedView struct {
	Device string `json:"device"`
	// Fleet owns the device ("" when it is managed on its own).
	Fleet string `json:"fleet,omitempty"`
	// Base names what the rendered spec is compared with:
	// "templateVersion" (the fleet template the device was rendered from)
	// or "deviceSpec" (a device without a fleet).
	Base string `json:"base"`
	// TemplateVersion the rendered spec came from; FleetTemplateVersion is
	// the fleet's newest. Outdated is true when they differ.
	TemplateVersion      string `json:"templateVersion,omitempty"`
	FleetTemplateVersion string `json:"fleetTemplateVersion,omitempty"`
	Outdated             bool   `json:"outdated"`
	RenderedVersion      string `json:"renderedVersion,omitempty"`
	ConflictPaused       bool   `json:"conflictPaused"`
	// Template and Rendered are the two specs; Diff lists the differences.
	Template any                `json:"template"`
	Rendered json.RawMessage    `json:"rendered"`
	Diff     []fleet.SpecChange `json:"diff"`
}

func fleetRendered(c *fleet.Client, w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	d, err := c.GetDevice(ctx, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	rd, err := c.RenderedDevice(ctx, name)
	if err != nil {
		fleetError(w, err)
		return
	}
	ann := d.Metadata.Annotations
	v := fleetRenderedView{
		Device: name, Base: "deviceSpec", RenderedVersion: ann[fleet.AnnotationRenderedVersion],
		ConflictPaused: ann[fleet.AnnotationConflictPaused] == "true", Rendered: rd.Spec,
	}
	if len(v.Rendered) == 0 {
		v.Rendered = json.RawMessage("{}")
	}
	var base any = map[string]any{}
	if len(d.Spec) > 0 {
		_ = json.Unmarshal(d.Spec, &base)
	}
	if kind, fname, ok := strings.Cut(d.Metadata.Owner, "/"); ok && kind == "Fleet" {
		v.Fleet = fname
		v.TemplateVersion = ann[fleet.AnnotationRenderedTemplateVersion]
		if v.TemplateVersion == "" {
			v.TemplateVersion = ann[fleet.AnnotationTemplateVersion]
		}
		if f, err := c.GetFleet(ctx, fname); err == nil {
			v.FleetTemplateVersion = f.Metadata.Annotations[fleet.AnnotationTemplateVersion]
			if v.TemplateVersion == "" {
				base, v.Base = f.Spec.Template.Spec, "fleetTemplate"
			}
		} else if !fleet.IsNotFound(err) {
			fleetError(w, err)
			return
		}
		if v.TemplateVersion != "" {
			tv, err := c.GetTemplateVersion(ctx, fname, v.TemplateVersion)
			switch {
			case err == nil:
				base, v.Base = tv.DeviceSpec(), "templateVersion"
			case !fleet.IsNotFound(err):
				fleetError(w, err)
				return
			}
		}
		v.Outdated = v.FleetTemplateVersion != "" && v.TemplateVersion != "" && v.FleetTemplateVersion != v.TemplateVersion
	}
	var rendered any
	_ = json.Unmarshal(v.Rendered, &rendered)
	v.Template = base
	v.Diff = fleet.DiffSpecs(base, rendered)
	writeJSON(w, http.StatusOK, v)
}
