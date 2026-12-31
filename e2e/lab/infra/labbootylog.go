package infra

import (
	"context"
	"strconv"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// LabBootyLog returns what the lab Booty logged from since on, one message
// per line (journalctl -o cat prints Booty's own key=value lines).
func LabBootyLog(ctx context.Context, env labenv.Env, since time.Time) (string, error) {
	return labenv.Output(env.Command(ctx, "journalctl", "-u", labenv.LabBootyUnit, "--no-pager", "-o", "cat", "--since", "@"+strconv.FormatInt(since.Unix(), 10)))
}
