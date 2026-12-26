package main

import (
	"context"
	"flag"
	"time"

	"github.com/jeefy/booty/e2e/lab/vm"
)

// defaultKeep is how many checkpoints prune keeps (spec §4.8).
const defaultKeep = 3

func init() {
	register("prune", "delete all but the newest checkpoints (--keep N, default 3)", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("prune", flag.ContinueOnError)
		keep := fs.Int("keep", defaultKeep, "")
		if err := parseFlags(fs, args); err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		if err := vm.Prune(l.st, *keep); err != nil {
			return err
		}
		mans, err := vm.ListCheckpoints(l.st)
		if err != nil {
			return err
		}
		for _, m := range mans {
			l.step("kept checkpoint phase %d (%s, PR %s)", m.Phase, m.CreatedAt.Format(time.RFC3339), m.PRSHA)
		}
		return nil
	})
}
