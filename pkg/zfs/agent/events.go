package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// EventSink writes Kubernetes Events about the agent's objects.
type EventSink struct {
	Kube      Kube
	Node      string
	Namespace string
	Log       *slog.Logger
	Now       func() time.Time
}

// Emit creates one Event; failures are logged, never returned. A nil sink
// does nothing.
func (s *EventSink) Emit(ctx context.Context, ref objectRef, typ, reason, msg string) {
	if s == nil || s.Kube == nil || ref.Name == "" {
		return
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	ns := s.Namespace
	if ns == "" {
		ns = EventNamespace
	}
	t := metav1.NewTime(now)
	ev := map[string]any{
		"apiVersion": "v1",
		"kind":       "Event",
		"metadata":   map[string]any{"generateName": strings.ToLower(ref.Name) + ".", "namespace": ns},
		"involvedObject": map[string]any{
			"apiVersion": apiVersion, "kind": ref.Kind, "name": ref.Name, "uid": ref.UID,
		},
		"type":               typ,
		"reason":             reason,
		"message":            msg,
		"firstTimestamp":     t,
		"lastTimestamp":      t,
		"count":              1,
		"source":             map[string]any{"component": FieldManager, "host": s.Node},
		"reportingComponent": FieldManager,
		"reportingInstance":  s.Node,
	}
	if err := s.Kube.CreateEvent(ctx, ns, ev); err != nil && s.Log != nil {
		s.Log.Warn("creating event", "object", ref.Name, "reason", reason, "error", err)
	}
}

// zedReason maps a zpool event class to an Event type and reason; ok is
// false for classes not forwarded (history_event, config_sync).
func zedReason(class string) (typ, reason string, ok bool) {
	switch {
	case strings.HasPrefix(class, "ereport.fs.zfs."):
		return "Warning", "ZFS" + camel(strings.TrimPrefix(class, "ereport.fs.zfs.")), true
	case class == "resource.fs.zfs.statechange":
		return "Warning", "VdevStateChange", true
	case strings.HasPrefix(class, "sysevent.fs.zfs."):
		c := strings.TrimPrefix(class, "sysevent.fs.zfs.")
		switch c {
		case "history_event", "config_sync":
			return "", "", false
		}
		return "Normal", camel(c), true
	}
	return "", "", false
}

func camel(s string) string {
	var b strings.Builder
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '.' }) {
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	return b.String()
}

// HandleZEvent forwards one zed event to the pool's object (and, for vdev
// events on a known disk, the disk's object). Events older than since are
// dropped so a restart does not replay history.
func (a *Agent) HandleZEvent(ctx context.Context, ev zexec.ZEvent, since time.Time) error {
	if !ev.Time.IsZero() && ev.Time.Before(since) {
		return nil
	}
	typ, reason, ok := zedReason(ev.Class)
	if !ok {
		return nil
	}
	if ev.Class == "resource.fs.zfs.statechange" && ev.VdevState == "ONLINE" {
		typ = "Normal"
	}
	msg := ev.Class
	if ev.VdevPath != "" {
		msg += " vdev " + ev.VdevPath
	}
	if ev.VdevState != "" {
		msg += fmt.Sprintf(" %s -> %s", ev.VdevLastState, ev.VdevState)
	}
	if ref, ok := a.poolRef(ev.Pool); ok {
		a.Events.Emit(ctx, ref, typ, reason, msg)
	}
	if ev.VdevPath != "" {
		if k, ok := a.Host.DiskOf(ev.VdevPath); ok {
			if ref, ok := a.diskRef(k); ok {
				a.Events.Emit(ctx, ref, typ, reason, msg)
			}
		}
	}
	return nil
}
