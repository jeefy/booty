package labenv

import (
	"context"
	"fmt"
	"time"
)

// Eventually calls f every interval until it returns nil or timeout passes.
// On timeout it returns the last error f returned before the deadline,
// wrapped as "timed out after <timeout>: …". If ctx itself ends first, the
// error wraps ctx.Err() and the last error.
func Eventually(ctx context.Context, timeout, interval time.Duration, f func(ctx context.Context) error) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		err := f(ctx)
		if err == nil {
			return nil
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if perr := parent.Err(); perr != nil {
				return fmt.Errorf("%w (last error: %w)", perr, last)
			}
			return fmt.Errorf("timed out after %s: %w", timeout, last)
		case <-timer.C:
		}
	}
}

// EventuallyStable is Eventually for a condition that must hold, not just
// occur once: it succeeds when f has returned nil on every call for at least
// hold, and a failed call starts the hold over. A condition that only
// flickers true, such as an Argo CD Application that reads Healthy for a
// second between two crashes of its DaemonSet's pods, never satisfies it.
// On timeout the error wraps the last failure f returned and, when f
// succeeded since, says for how long; when f never failed it says how long
// it held.
func EventuallyStable(ctx context.Context, timeout, interval, hold time.Duration, f func(ctx context.Context) error) error {
	var since time.Time
	var failed error
	return Eventually(ctx, timeout, interval, func(ctx context.Context) error {
		if err := f(ctx); err != nil {
			since, failed = time.Time{}, err
			return err
		}
		now := time.Now()
		if since.IsZero() {
			since = now
		}
		held := now.Sub(since)
		if held >= hold {
			return nil
		}
		if failed != nil {
			return fmt.Errorf("%w (then OK for %s of the %s it must hold)", failed, held.Truncate(time.Millisecond), hold)
		}
		return fmt.Errorf("OK for %s of the %s it must hold", held.Truncate(time.Millisecond), hold)
	})
}
