package labenv

import (
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// Lab nodes run Bluefin Server, whose /usr is read-only, so bootyctl
// installs into pkg/platform's VarLib layout there.
func TestRemotePathsMatchPlatform(t *testing.T) {
	if remoteK0s != platform.VarLib.K0sBin() || RemoteBootyctl != platform.VarLib.BootyctlBin() {
		t.Errorf("remote paths %q %q, pkg/platform VarLib says %q %q",
			remoteK0s, RemoteBootyctl, platform.VarLib.K0sBin(), platform.VarLib.BootyctlBin())
	}
}
