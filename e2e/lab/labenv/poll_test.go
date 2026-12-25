package labenv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEventuallySucceeds(t *testing.T) {
	calls := 0
	err := Eventually(context.Background(), time.Second, time.Millisecond, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err = %v after %d calls", err, calls)
	}
}

func TestEventuallyTimeoutKeepsLastError(t *testing.T) {
	sentinel := errors.New("pod not ready")
	calls := 0
	err := Eventually(context.Background(), 50*time.Millisecond, 5*time.Millisecond, func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return sentinel
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Fatalf("err = %v, want the last real error wrapped with the timeout", err)
	}
}

func TestEventuallyParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := Eventually(ctx, time.Minute, time.Millisecond, func(context.Context) error { return errors.New("nope") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestEventuallyStableWaitsOutTheHold(t *testing.T) {
	calls := 0
	start := time.Now()
	err := EventuallyStable(context.Background(), time.Second, 2*time.Millisecond, 20*time.Millisecond, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond || calls < 2 {
		t.Fatalf("returned after %s and %d calls, before the 20ms hold", elapsed, calls)
	}
}

// TestEventuallyStableRejectsFlicker is the case that made it: Argo CD
// reported the velero Application Healthy for a second at a time between
// crashes of B16's node-agent pods, and a single Healthy sample let
// phase1/velero pass.
func TestEventuallyStableRejectsFlicker(t *testing.T) {
	sentinel := errors.New("velero: Synced/Progressing")
	calls := 0
	err := EventuallyStable(context.Background(), 100*time.Millisecond, 2*time.Millisecond, 20*time.Millisecond, func(context.Context) error {
		calls++
		if calls%2 == 0 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "timed out after 100ms") {
		t.Fatalf("err = %v after %d calls, want a timeout that wraps the flickering failure", err, calls)
	}
}

func TestEventuallyStableRestartsTheHoldAfterAFailure(t *testing.T) {
	calls := 0
	var firstOK time.Time
	err := EventuallyStable(context.Background(), time.Second, 2*time.Millisecond, 20*time.Millisecond, func(context.Context) error {
		calls++
		switch calls {
		case 1, 3:
			return errors.New("not yet")
		case 4:
			firstOK = time.Now()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if firstOK.IsZero() || time.Since(firstOK) < 20*time.Millisecond {
		t.Fatalf("returned %s after the last failure, before the 20ms hold (calls %d)", time.Since(firstOK), calls)
	}
}

func TestEventuallyStableWithoutHoldIsEventually(t *testing.T) {
	calls := 0
	err := EventuallyStable(context.Background(), time.Second, time.Millisecond, 0, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("err = %v after %d calls, want nil after 1", err, calls)
	}
}

func TestEventuallyStableTimeoutWhileHolding(t *testing.T) {
	err := EventuallyStable(context.Background(), 30*time.Millisecond, 2*time.Millisecond, time.Minute, func(context.Context) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "timed out after 30ms") || !strings.Contains(err.Error(), "OK for") {
		t.Fatalf("err = %v, want a timeout that says how long it held", err)
	}
	sentinel := errors.New("pod not ready")
	calls := 0
	err = EventuallyStable(context.Background(), 30*time.Millisecond, 2*time.Millisecond, time.Minute, func(context.Context) error {
		calls++
		if calls == 1 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "then OK for") {
		t.Fatalf("err = %v, want the last failure and how long it held since", err)
	}
}

func TestEventuallyStableParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := EventuallyStable(ctx, time.Minute, time.Millisecond, time.Second, func(context.Context) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
