package zfslab

import (
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ArgoApp is the part of an argoproj.io/v1alpha1 Application the ZFS
// phases read with `kubectl -n argocd get applications.argoproj.io <name> -o json`.
type ArgoApp struct {
	metav1.ObjectMeta `json:"metadata"`
	Status            struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		Health struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"health"`
		OperationState *struct {
			Phase   string `json:"phase"`
			Message string `json:"message"`
		} `json:"operationState"`
	} `json:"status"`
}

// Ready returns nil when the Application is Synced and Healthy. Booty does
// not wait for Argo CD itself, so the lab does (B2).
func (a ArgoApp) Ready() error {
	s := a.Status
	if s.Sync.Status == "Synced" && s.Health.Status == "Healthy" {
		return nil
	}
	msg := fmt.Sprintf("Application %s is %s/%s, want Synced/Healthy", a.Name, orUnknown(s.Sync.Status), orUnknown(s.Health.Status))
	if s.Health.Message != "" {
		msg += "; health: " + s.Health.Message
	}
	if op := s.OperationState; op != nil && op.Message != "" {
		msg += "; last operation " + op.Phase + ": " + op.Message
	}
	return errors.New(msg)
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}
