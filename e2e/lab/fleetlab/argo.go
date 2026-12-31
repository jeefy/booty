package fleetlab

import (
	"encoding/json"
	"fmt"
	"time"
)

// --- Argo CD ----------------------------------------------------------

// App is what the lab reads of an Argo CD Application (phase 4's
// p4Resync, phase 6's fleet-enable wait and phase 8's fleet-disable).
type App struct {
	Sync, Health string
	// OpPhase, OpMessage, OpUser and OpStarted are the last or running
	// operation (.status.operationState). OpUser is "" for an automated
	// sync.
	OpPhase, OpMessage, OpUser string
	OpStarted                  time.Time
	// Requested is true while .operation is set: from the moment a sync
	// is asked for until Argo CD finishes it.
	Requested bool
	// Deleting is true once .metadata.deletionTimestamp is set.
	Deleting bool
	// Conditions maps the types of .status.conditions (DeletionError,
	// ComparisonError, ...) to their messages.
	Conditions map[string]string
}

// ParseApp decodes `kubectl get applications.argoproj.io <name> -o json`.
func ParseApp(raw []byte) (App, error) {
	var a struct {
		Metadata struct {
			DeletionTimestamp *time.Time `json:"deletionTimestamp"`
		} `json:"metadata"`
		Operation json.RawMessage `json:"operation"`
		Status    struct {
			Conditions []struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"conditions"`
			Sync struct {
				Status string `json:"status"`
			} `json:"sync"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
			OperationState *struct {
				Phase     string    `json:"phase"`
				Message   string    `json:"message"`
				StartedAt time.Time `json:"startedAt"`
				Operation struct {
					InitiatedBy struct {
						Username string `json:"username"`
					} `json:"initiatedBy"`
				} `json:"operation"`
			} `json:"operationState"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return App{}, fmt.Errorf("argo cd application: %w", err)
	}
	app := App{
		Sync:      a.Status.Sync.Status,
		Health:    a.Status.Health.Status,
		Requested: len(a.Operation) > 0 && string(a.Operation) != "null",
		Deleting:  a.Metadata.DeletionTimestamp != nil,
	}
	for _, c := range a.Status.Conditions {
		if app.Conditions == nil {
			app.Conditions = map[string]string{}
		}
		app.Conditions[c.Type] = c.Message
	}
	if op := a.Status.OperationState; op != nil {
		app.OpPhase, app.OpMessage, app.OpStarted = op.Phase, op.Message, op.StartedAt
		app.OpUser = op.Operation.InitiatedBy.Username
	}
	return app, nil
}

// State is "<sync>/<health>", as the phase compares it.
func (a App) State() string { return a.Sync + "/" + a.Health }
