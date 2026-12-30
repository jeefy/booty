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
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// TestReconcileSmartctlNotInstalled checks that a host without smartctl is
// reported as such (Z13): SMARTAvailable False with reason NotInstalled on
// every disk, and one warning, not a Debug line per disk and reconcile.
// Within SMARTInterval, the second reconcile reuses the NotInstalled error
// without running smartctl again, and still reports it.
func TestReconcileSmartctlNotInstalled(t *testing.T) {
	const notInstalled = "smartctl is not installed on the host"
	disks := []string{"/dev/disk/by-id/ata-DISK_A", "/dev/disk/by-id/usb-Bridge_B-0:0"}
	for _, tc := range []struct {
		name     string
		interval time.Duration // SMARTInterval of the second reconcile
		runs     int           // smartctl runs per disk in the two reconciles
	}{
		{"interval passed", 0, 2},
		{"cached", time.Hour, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, kube, r := newTestAgent(t)
			// Through the chroot, env reports the missing command; through
			// nsenter, nsenter does. Both exit 127.
			r.Set("smartctl -j -a -n standby "+disks[0], nil, &zexec.ExitError{Cmd: "smartctl", Code: 127, Stderr: "env: 'smartctl': No such file or directory"})
			r.Set("smartctl -j -a -n standby "+disks[1], nil, &zexec.ExitError{Cmd: "smartctl", Code: 127, Stderr: "nsenter: failed to execute smartctl: No such file or directory\n"})
			var logs bytes.Buffer
			a.Log = slog.New(slog.NewTextHandler(&logs, nil))
			ctx := context.Background()
			if err := a.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			a.SMARTInterval = tc.interval
			if err := a.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			calls := r.CallsSnapshot()
			for _, byID := range disks {
				runs := 0
				for _, c := range calls {
					if c == "smartctl -j -a -n standby "+byID {
						runs++
					}
				}
				if runs != tc.runs {
					t.Errorf("%s: %d smartctl runs in two reconciles, want %d", byID, runs, tc.runs)
				}
				d := blockDevice(t, kube, byID)
				c := meta.FindStatusCondition(d.Status.Conditions, CondSMARTAvailable)
				if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NotInstalled" || c.Message != notInstalled {
					t.Errorf("%s: SMARTAvailable = %+v, want False/NotInstalled %q", byID, c, notInstalled)
				}
			}
			warns := 0
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, notInstalled) {
					warns++
				}
			}
			if warns != 1 {
				t.Errorf("%d smartctl not installed warnings, want 1:\n%s", warns, logs.String())
			}
		})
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

// TestRefreshSMARTLogsFailureOnce checks that a smartctl failure other than
// a missing smartctl is logged once per device at Info, with the reason
// smartctl gave, and at Debug after that, so a failing smartctl says why
// without a line every SMARTInterval. The Info line says what the disk
// reports meanwhile: its last good reading if it had one, else no SMART
// data.
func TestRefreshSMARTLogsFailureOnce(t *testing.T) {
	const cmd = "smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A"
	for _, tc := range []struct {
		name     string
		goodRead bool // one good read before smartctl starts failing
		want     string
	}{
		{"no reading", false, "the disk reports no SMART data"},
		{"kept reading", true, "the disk keeps its last SMART reading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, r := newTestAgent(t)
			var logs bytes.Buffer
			a.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			d := Disk{ByID: "/dev/disk/by-id/ata-DISK_A"}
			at := a.Now()
			runs := 2
			if tc.goodRead {
				if info, err := a.refreshSMART(context.Background(), d, at); err != nil || info == nil {
					t.Fatalf("good read: info %v, error %v", info, err)
				}
				at = at.Add(a.SMARTInterval)
				runs++
			}
			r.Set(cmd, nil, &zexec.ExitError{Cmd: "smartctl", Code: 2, Stdout: []byte(`{"smartctl":{"messages":[{"string":"Unable to detect device type","severity":"error"}]}}`)})
			for i := range 2 {
				info, err := a.refreshSMART(context.Background(), d, at.Add(time.Duration(i)*a.SMARTInterval))
				if err == nil || !strings.Contains(err.Error(), "Unable to detect device type") {
					t.Fatalf("failing read #%d: error %v, want smartctl's reason", i+1, err)
				}
				if (info != nil) != tc.goodRead {
					t.Fatalf("failing read #%d: info %v, want the kept reading: %v", i+1, info, tc.goodRead)
				}
			}
			calls := 0
			for _, c := range r.CallsSnapshot() {
				if c == cmd {
					calls++
				}
			}
			if calls != runs {
				t.Fatalf("%d smartctl runs, want %d (one per SMARTInterval)", calls, runs)
			}
			var infos, debugs []string
			for line := range strings.Lines(logs.String()) {
				switch {
				case strings.Contains(line, "level=INFO"):
					infos = append(infos, line)
				case strings.Contains(line, "level=DEBUG"):
					debugs = append(debugs, line)
				}
			}
			if len(infos) != 1 || len(debugs) != 1 {
				t.Fatalf("%d INFO and %d DEBUG lines, want 1 and 1:\n%s", len(infos), len(debugs), logs.String())
			}
			for _, want := range []string{"smartctl failed", tc.want, "device=/dev/disk/by-id/ata-DISK_A", "Unable to detect device type"} {
				if !strings.Contains(infos[0], want) {
					t.Errorf("INFO line %q does not contain %q", infos[0], want)
				}
			}
		})
	}
}
