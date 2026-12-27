package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	osexec "os/exec"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// TestReconcileSmartctlNotInstalled checks that a host without smartctl is
// reported as such (Z13): SMARTAvailable False with reason NotInstalled on
// every disk, and one warning, not a Debug line per disk and reconcile.
func TestReconcileSmartctlNotInstalled(t *testing.T) {
	a, kube, r := newTestAgent(t)
	// Through the chroot, env reports the missing command; through
	// nsenter, nsenter does. Both exit 127.
	r.Set("smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A", nil, &zexec.ExitError{Cmd: "smartctl", Code: 127, Stderr: "env: 'smartctl': No such file or directory"})
	r.Set("smartctl -j -a -n standby /dev/disk/by-id/usb-Bridge_B-0:0", nil, &zexec.ExitError{Cmd: "smartctl", Code: 127, Stderr: "nsenter: failed to execute smartctl: No such file or directory\n"})
	var logs bytes.Buffer
	a.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	a.SMARTInterval = 0
	if err := a.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, byID := range []string{"/dev/disk/by-id/ata-DISK_A", "/dev/disk/by-id/usb-Bridge_B-0:0"} {
		d := blockDevice(t, kube, byID)
		c := meta.FindStatusCondition(d.Status.Conditions, CondSMARTAvailable)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NotInstalled" || c.Message != "smartctl is not installed on the host" {
			t.Errorf("%s: SMARTAvailable = %+v, want False/NotInstalled %q", byID, c, "smartctl is not installed on the host")
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, logs.String())
	}
}

// TestSmartctlMissing pins which smartctl failures mean "not installed": a
// missing nsenter or env, or a disk that is asleep, is something else.
func TestSmartctlMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"env", &zexec.ExitError{Code: 127, Stderr: "env: 'smartctl': No such file or directory\n"}, true},
		{"nsenter", &zexec.ExitError{Code: 127, Stderr: "nsenter: failed to execute smartctl: No such file or directory\n"}, true},
		{"path lookup", fmt.Errorf("smartctl -j -a /dev/sda: %w", &osexec.Error{Name: "smartctl", Err: osexec.ErrNotFound}), true},
		{"no nsenter on the host", &zexec.ExitError{Code: 127, Stderr: "env: 'nsenter': No such file or directory\n"}, false},
		{"no nsenter in the image", fmt.Errorf("nsenter -t 1 -m -- smartctl: %w", &osexec.Error{Name: "nsenter", Err: osexec.ErrNotFound}), false},
		{"asleep", &zexec.ExitError{Code: 2}, false},
		{"other", errors.New("fake runner: no response"), false},
		{"nil", nil, false},
	} {
		if got := smartctlMissing(tc.err); got != tc.want {
			t.Errorf("%s: smartctlMissing(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
