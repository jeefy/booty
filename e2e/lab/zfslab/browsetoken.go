package zfslab

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// browseTokenPending is how a snapshot request fails while the agent has no
// browse token yet: the agent's 503 (agent.RequireBrowseToken), passed
// through Booty and printed by bootyctl as "<METHOD> <path> (503): <msg>".
// Booty creates the token Secret on the first proxied snapshot request and
// the kubelet syncs the optional volume into the agent pods within about a
// minute (docs/zfs.md), so until then every snapshot call gets this.
const browseTokenPending = "(503): snapshot browsing is disabled: no browse token provisioned"

// ErrBrowseToken marks a WaitBrowseToken that ran out of time with the
// agents still answering without a browse token.
var ErrBrowseToken = errors.New("ZFS agents never got the snapshot browse token")

// BrowseTokenPending reports whether err is the agents' "no browse token
// provisioned" refusal.
func BrowseTokenPending(err error) bool {
	return err != nil && strings.Contains(err.Error(), browseTokenPending)
}

// WaitBrowseToken calls list until the agents stop refusing it for want of
// a browse token, and returns how many calls that took. Any other result
// ends the wait at once: nil, or another error, which it returns as is for
// the caller's own checks. If the refusal outlasts timeout the error wraps
// ErrBrowseToken.
func WaitBrowseToken(ctx context.Context, timeout, interval time.Duration, list func(context.Context) error) (int, error) {
	tries := 0
	var other error
	err := labenv.Eventually(ctx, timeout, interval, func(ctx context.Context) error {
		tries++
		err := list(ctx)
		if BrowseTokenPending(err) {
			return err
		}
		other = err
		return nil
	})
	if err != nil {
		return tries, fmt.Errorf("%w: %w", ErrBrowseToken, err)
	}
	return tries, other
}
