// Command lab drives the homelab validation lab. Run it through
// hack/lab/lab: `hack/lab/lab <command> [flags]`.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/preflight"
)

type command struct {
	usage string
	fn    func(ctx context.Context, args []string) error
}

// commands holds every subcommand by name. Each file registers its own
// from init.
var commands = map[string]command{}

// register adds a subcommand. Other files in this package, such as
// shadow.go, call it from init.
func register(name, usage string, fn func(ctx context.Context, args []string) error) {
	if _, dup := commands[name]; dup {
		panic("lab: command registered twice: " + name)
	}
	commands[name] = command{usage: usage, fn: fn}
}

// errUsage reports a command line the CLI cannot run; usage was printed.
var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := dispatch(ctx, os.Args[1:], os.Stderr)
	switch {
	case errors.Is(err, errUsage):
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "lab:", err)
		os.Exit(1)
	}
}

// dispatch runs the subcommand args[0] with the remaining args.
func dispatch(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errUsage
	}
	c, ok := commands[args[0]]
	if !ok {
		if args[0] != "help" && args[0] != "-h" && args[0] != "--help" {
			_, _ = fmt.Fprintf(stderr, "lab: unknown command %q\n", args[0])
		}
		printUsage(stderr)
		return errUsage
	}
	return c.fn(ctx, args[1:])
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: hack/lab/lab <command> [flags]")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		_, _ = fmt.Fprintf(w, "  %-10s %s\n", n, commands[n].usage)
	}
}

// parseFlags parses args into fs and refuses positional arguments.
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%s: %w", fs.Name(), err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %q", fs.Name(), fs.Args())
	}
	return nil
}

// lab is what every command works with: the state dir, the scrubbed
// environment, the repo and the pinned versions.
type lab struct {
	st   labenv.State
	env  labenv.Env
	repo string
	v    labenv.Versions
	out  io.Writer
	// probes replaces preflight.DefaultProbes(env) in tests.
	probes *preflight.Probes
}

func newLab() (*lab, error) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		return nil, err
	}
	v, err := labenv.LoadVersions(filepath.Join(repo, "hack", "lab", "versions.env"))
	if err != nil {
		return nil, err
	}
	st := labenv.State{Root: labenv.DefaultStateRoot()}
	return &lab{st: st, env: labenv.NewEnv(st), repo: repo, v: v, out: os.Stdout}, nil
}

// step prints a progress line.
func (l *lab) step(format string, args ...any) {
	_, _ = fmt.Fprintf(l.out, "==> "+format+"\n", args...)
}

// hostProbes returns the probes that read the host.
func (l *lab) hostProbes() preflight.Probes {
	if l.probes != nil {
		return *l.probes
	}
	return preflight.DefaultProbes(l.env)
}

// preflight runs every host check, prints one line per check and fails
// closed (spec §4.1). The state volume needs
// preflight.DefaultMinDiskBytes free.
func (l *lab) preflight(ctx context.Context) error {
	return l.preflightDisk(ctx, preflight.DefaultMinDiskBytes)
}

// preflightDisk is preflight with minDisk bytes free needed under the
// state root.
func (l *lab) preflightDisk(ctx context.Context, minDisk uint64) error {
	rs := preflight.Run(ctx, l.hostProbes(), preflight.Options{
		State: l.st, Env: l.env, MinDiskBytes: minDisk, CheckSubnetFree: true,
	})
	for _, r := range rs {
		if r.Err != nil {
			_, _ = fmt.Fprintf(l.out, "FAIL %s: %v\n", r.Name, r.Err)
		} else {
			_, _ = fmt.Fprintf(l.out, "ok   %s\n", r.Name)
		}
	}
	if err := preflight.Err(rs); err != nil {
		return fmt.Errorf("preflight refused this host:\n%w", err)
	}
	return nil
}

func init() {
	register("preflight", "check the host and fail closed (runs before up, run and smoke)", func(ctx context.Context, args []string) error {
		if err := parseFlags(flag.NewFlagSet("preflight", flag.ContinueOnError), args); err != nil {
			return err
		}
		l, err := newLab()
		if err != nil {
			return err
		}
		return l.preflight(ctx)
	})
}
