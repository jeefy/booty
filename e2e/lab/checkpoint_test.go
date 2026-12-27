//go:build lab

package lab_test

import (
	"context"
	"maps"
	"time"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/vm"
)

// readyTimeout bounds how long the VMs may take to come back after a
// checkpoint.
const readyTimeout = 15 * time.Minute

// checkpointHook is the suite's labtest.Hooks.Checkpoint. After a passed
// phase it checkpoints the lab (vm.Checkpoint shuts every VM down), starts
// the VMs that were running, waits until they answer SSH, imports the
// nodes' ZFS pools, which nothing imports at boot (Z15), and waits until
// k0s and Booty on node1 are ready again (vm.WaitBooted), so the next phase
// finds the lab as the last one left it.
func checkpointHook(l *labtest.Lab) func(ctx context.Context, phase int) error {
	return func(ctx context.Context, phase int) error {
		stamp, err := infra.WSBaseStamp(l.State)
		if err != nil {
			return err
		}
		images := map[string]string{}
		maps.Copy(images, l.Run.Info.Images)
		images[infra.WSBaseKey] = stamp
		man := vm.Manifest{
			Phase:   phase,
			PRSHA:   l.Run.Info.PRSHA,
			LabSHA:  l.Run.Info.LabSHA,
			Bluefin: l.Versions["BLUEFIN_VERSION"],
			Images:  images,
		}
		if err := vm.Checkpoint(ctx, l.Env, man); err != nil {
			return err
		}
		saved, err := vm.LoadManifest(l.State, phase)
		if err != nil {
			return err
		}
		if err := vm.StartRunning(ctx, l.Env, saved); err != nil {
			return err
		}
		notes, err := vm.WaitBooted(ctx, l.Env, saved, readyTimeout)
		for _, n := range notes {
			l.Note("%s", n)
		}
		return err
	}
}
