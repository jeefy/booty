package fleetlab

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// --- Argo CD and F13 ----------------------------------------------------
//
// F13: Booty deploys the flightctl chart through Argo CD, which runs the
// chart's Helm hooks on every sync, the first one too. The pre-upgrade
// database migration dry run (a PreSync hook) needs the ServiceAccount and
// the database that the Sync phase after it creates, so the first sync
// waits for it forever. Its other half: the CA bundle the API, the remote
// console and the telemetry gateway mount only comes from a
// post-install hook (PostSync), which Argo CD runs once those Deployments
// are healthy, which they never are without it. Phase 6 records F13 and
// gets past it, so the rest of the phase can run.

const (
	// SyncUser starts the lab's own Argo CD syncs.
	SyncUser = "booty-lab"
	// MigrationSA is the ServiceAccount of the chart's migration Jobs, a
	// Sync-phase resource.
	MigrationSA = "flightctl-db-migration"
	// CABundleSecret, CASecret and SignerSecret: the chart's PostSync hook
	// Job flightctl-ca-bundle-creator joins cert-manager's two CA
	// certificates into CABundleSecret
	// (templates/certs/flightctl-certs-from-certmanager.yaml).
	CABundleSecret = "flightctl-ca-bundle"
	CASecret       = "flightctl-ca"
	SignerSecret   = "flightctl-client-signer-ca"
	// TerminatePatch ends the Application's running operation, as
	// `argocd app terminate-op` does.
	TerminatePatch = `{"status":{"operationState":{"phase":"Terminating"}}}`
)

// App is what phase 6 reads of an Argo CD Application.
type App struct {
	Sync, Health string
	// OpPhase, OpMessage, OpUser, OpStrategy and OpStarted are the last
	// or running operation (.status.operationState). OpUser is "" for an
	// automated sync; OpStrategy is "apply", "hook" or "" (Argo CD's
	// default, hook).
	OpPhase, OpMessage, OpUser, OpStrategy string
	OpStarted                              time.Time
	// Requested is true while .operation is set: from the moment a sync
	// is asked for until Argo CD finishes it.
	Requested bool
	Resources []AppResource
}

// AppResource is one entry of .status.resources.
type AppResource struct {
	Kind, Namespace, Name, Status string
	Hook                          bool
}

// ParseApp decodes `kubectl get applications.argoproj.io <name> -o json`.
func ParseApp(raw []byte) (App, error) {
	var a struct {
		Operation json.RawMessage `json:"operation"`
		Status    struct {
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
					Sync *struct {
						SyncStrategy map[string]json.RawMessage `json:"syncStrategy"`
					} `json:"sync"`
				} `json:"operation"`
			} `json:"operationState"`
			Resources []struct {
				Kind      string `json:"kind"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
				Status    string `json:"status"`
				Hook      bool   `json:"hook"`
			} `json:"resources"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return App{}, fmt.Errorf("argo cd application: %w", err)
	}
	app := App{
		Sync:      a.Status.Sync.Status,
		Health:    a.Status.Health.Status,
		Requested: len(a.Operation) > 0 && string(a.Operation) != "null",
	}
	if op := a.Status.OperationState; op != nil {
		app.OpPhase, app.OpMessage, app.OpStarted = op.Phase, op.Message, op.StartedAt
		app.OpUser = op.Operation.InitiatedBy.Username
		if s := op.Operation.Sync; s != nil {
			for _, k := range []string{"apply", "hook"} {
				if _, ok := s.SyncStrategy[k]; ok {
					app.OpStrategy = k
				}
			}
		}
	}
	for _, r := range a.Status.Resources {
		app.Resources = append(app.Resources, AppResource{Kind: r.Kind, Namespace: r.Namespace, Name: r.Name, Status: r.Status, Hook: r.Hook})
	}
	return app, nil
}

// State is "<sync>/<health>", as the phase compares it.
func (a App) State() string { return a.Sync + "/" + a.Health }

// Busy is true while an operation is asked for, running or terminating.
func (a App) Busy() bool {
	return a.Requested || a.OpPhase == "Running" || a.OpPhase == "Terminating"
}

// Ran is true once a lab sync with strategy that started after after has
// finished, whatever its result.
func (a App) Ran(strategy string, after time.Time) bool {
	return !a.Busy() && a.OpUser == SyncUser && a.OpStrategy == strategy && a.OpStarted.After(after)
}

// SyncPatch is the merge patch that starts a lab sync of the Application
// with strategy "apply" (manifests only, no hooks) or "hook", pruning and
// with the sync options Booty gives its Applications.
func SyncPatch(strategy string) (string, error) {
	if strategy != "apply" && strategy != "hook" {
		return "", fmt.Errorf("sync strategy %q: want apply or hook", strategy)
	}
	return `{"operation":{"initiatedBy":{"username":"` + SyncUser + `"},"sync":{"prune":true,"syncStrategy":{"` + strategy +
		`":{}},"syncOptions":["CreateNamespace=true","ServerSideApply=true"]}}}`, nil
}

// dryRunHookRe is Argo CD's message while a sync waits for the chart's
// pre-upgrade migration dry run (templates/db/_db-migration-job.tpl).
var dryRunHookRe = regexp.MustCompile(`waiting for completion of hook batch/Job/(flightctl-db-migration-\d+-dryrun)\b`)

// HookDeadlock describes the first half of F13 when the Application shows
// it: a running sync waits for the dry-run hook Job while the Job's
// ServiceAccount is still to be created. It returns "" otherwise.
func HookDeadlock(a App) string {
	if a.OpPhase != "Running" {
		return ""
	}
	m := dryRunHookRe.FindStringSubmatch(a.OpMessage)
	if m == nil {
		return ""
	}
	for _, r := range a.Resources {
		if r.Kind == "ServiceAccount" && r.Name == MigrationSA && !r.Hook && r.Status == "OutOfSync" {
			return fmt.Sprintf("the first sync of the flightctl Application waits for PreSync hook Job %s (the chart's pre-upgrade "+
				"migration dry run), which cannot start: its ServiceAccount %s and the database come from the Sync phase after it", m[1], MigrationSA)
		}
	}
	return ""
}

// CABundle is the Secret the chart's PostSync hook makes, built from the
// base64 tls.crt of CASecret and SignerSecret as `kubectl get -o
// jsonpath` prints them: ca-bundle.crt is the two certificates joined by a
// newline, each without its last newline (the hook's printf "%s\n%s" of
// two command substitutions). The hook applies its own copy over it once
// it runs.
func CABundle(namespace, caCrt, signerCrt string) ([]byte, error) {
	var certs []string
	for _, c := range []struct{ name, b64 string }{{CASecret, caCrt}, {SignerSecret, signerCrt}} {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.b64))
		if err != nil {
			return nil, fmt.Errorf("%s tls.crt: %w", c.name, err)
		}
		b, _ := pem.Decode(raw)
		if b == nil || b.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%s tls.crt is not a PEM certificate", c.name)
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return nil, fmt.Errorf("%s tls.crt: %w", c.name, err)
		}
		certs = append(certs, strings.TrimRight(string(raw), "\n"))
	}
	s := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      CABundleSecret,
			"namespace": namespace,
			"annotations": map[string]string{
				"lab.booty.test/made-by": "booty lab phase 6: F13 workaround, in place of the chart's PostSync hook flightctl-ca-bundle-creator",
			},
		},
		"data": map[string]string{
			"ca-bundle.crt": base64.StdEncoding.EncodeToString([]byte(certs[0] + "\n" + certs[1])),
		},
	}
	return json.Marshal(s)
}
