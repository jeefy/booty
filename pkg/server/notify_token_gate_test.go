package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/autopilot"
	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

// notifySecretPath is the Secret ensureNotifyTokenSecret writes.
const notifySecretPath = "/api/v1/namespaces/" + NotifyTokenNamespace + "/secrets/" + NotifyTokenSecret

// TestNotifyTokenLoopNeedsPlatform covers S2 (#139): with --platform=off,
// or no platform manager, NewHandler must not start the loop that writes
// renovate/booty-notify-token, even with a token and a reachable cluster.
func TestNotifyTokenLoopNeedsPlatform(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  platform.Mode // "" means no platform manager
		token string
		write bool
	}{
		{"platform off", platform.ModeOff, "nt", false},
		{"no platform manager", "", "nt", false},
		{"solo without token", platform.ModeSolo, "", false},
		{"solo with token", platform.ModeSolo, "nt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, client, _ := fake.New(t)
			var pm *platform.Manager
			if tc.mode != "" {
				var err error
				if pm, err = platform.Open(filepath.Join(t.TempDir(), "platform"), tc.mode, ""); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			NewHandler(Options{Context: ctx, NotifyToken: tc.token, Platform: pm, Autopilot: &autopilot.Autopilot{Client: client}})
			wrote := func() bool {
				return slices.ContainsFunc(api.Writes(), func(w string) bool { return strings.HasSuffix(w, " "+notifySecretPath) })
			}
			// A write is polled for up to 5 s, so a slow -race run does not
			// miss it. A case that must not write waits 1 s for a stray one.
			wait := time.Second
			if tc.write {
				wait = 5 * time.Second
			}
			for deadline := time.Now().Add(wait); !wrote() && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			if got := wrote(); got != tc.write {
				t.Errorf("notify token Secret written = %v, want %v (writes %q)", got, tc.write, api.Writes())
			}
		})
	}
}
