package server

import (
	"bytes"
	"context"
	"log/slog"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k8s"
)

// NotifyTokenSecret holds the /alerts/notify bearer token for the
// pr-gate and deploy-watchdog jobs (namespace renovate, key token).
const (
	NotifyTokenNamespace = "renovate"
	NotifyTokenSecret    = "booty-notify-token"
)

// ensureNotifyTokenSecret writes token into renovate/booty-notify-token
// when it differs. A cluster without the renovate namespace (platform not
// bootstrapped) is left alone.
func ensureNotifyTokenSecret(ctx context.Context, c *k8s.Client, token string) error {
	if c == nil || token == "" {
		return nil
	}
	sec, err := c.GetSecret(ctx, NotifyTokenNamespace, NotifyTokenSecret)
	if err == nil && bytes.Equal(sec.Data["token"], []byte(token)) {
		return nil
	}
	if err != nil && !k8s.IsNotFound(err) {
		return err
	}
	err = c.UpsertSecret(ctx, k8s.Secret{Namespace: NotifyTokenNamespace, Name: NotifyTokenSecret,
		Data: map[string][]byte{"token": []byte(token)}})
	if k8s.IsNotFound(err) {
		return nil // no renovate namespace yet
	}
	if err == nil {
		slog.Info("Wrote the notify token Secret", "namespace", NotifyTokenNamespace, "name", NotifyTokenSecret)
	}
	return err
}

// reconcileNotifyToken keeps the notify token Secret current, so clusters
// bootstrapped before the token existed (or with a rotated token) heal
// without a re-bootstrap.
func (s *Server) reconcileNotifyToken(every time.Duration) {
	for {
		if c, err := s.k8sClient(); err == nil && c != nil {
			if err := ensureNotifyTokenSecret(s.ctx, c, s.notifyToken); err != nil {
				slog.Warn("Notify token Secret reconcile failed", "error", err)
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
