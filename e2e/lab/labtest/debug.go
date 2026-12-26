package labtest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// debugStepTimeout bounds each piece of the debug bundle.
var debugStepTimeout = 2 * time.Minute

// DebugBundle collects what spec §5.5 lists into dir: the lab Booty journal,
// node1's booty and k0scontroller journals, cluster events, every Argo CD
// Application, `bootyctl platform status --json`, `virsh dumpxml` of each
// VM, and the paths of Playwright traces in the run. Journals start at the
// run's start. A piece that fails is noted in errors.txt and the rest is
// still collected; the joined errors are returned.
func (l *Lab) DebugBundle(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	since := fmt.Sprintf("@%d", l.Run.Info.StartedAt.Unix())
	var errs []error
	collect := func(file string, get func(ctx context.Context) (string, error)) {
		ctx, cancel := context.WithTimeout(ctx, debugStepTimeout)
		defer cancel()
		out, err := get(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", file, err))
		}
		if out != "" || err == nil {
			if werr := os.WriteFile(filepath.Join(dir, file), []byte(out), 0o600); werr != nil {
				errs = append(errs, werr)
			}
		}
	}
	local := func(name string, args ...string) func(ctx context.Context) (string, error) {
		return func(ctx context.Context) (string, error) { return labenv.Output(l.Env.Command(ctx, name, args...)) }
	}

	collect("lab-booty-journal.txt", local("journalctl", "-u", labenv.LabBootyUnit, "--no-pager", "-o", "short-iso", "--since", since))
	collect("node1-journal.txt", func(ctx context.Context) (string, error) {
		return l.Node1.Run(ctx, labenv.ShellQuote("journalctl", "-u", "booty", "-u", "k0scontroller", "--no-pager", "-o", "short-iso", "--since", since))
	})
	collect("events.txt", func(ctx context.Context) (string, error) {
		return l.Node1.Kubectl(ctx, "get", "events", "-A", "--sort-by", ".lastTimestamp")
	})
	collect("argocd-applications.json", func(ctx context.Context) (string, error) {
		return l.Node1.Kubectl(ctx, "get", "applications.argoproj.io", "-A", "-o", "json")
	})
	collect("platform-status.json", func(ctx context.Context) (string, error) {
		return l.Node1.Bootyctl(ctx, "platform", "status", "--json")
	})
	for _, m := range labenv.Machines() {
		collect("virsh-"+m.Name+".xml", local("virsh", "-c", "qemu:///system", "dumpxml", m.Domain()))
	}
	collect("playwright-traces.txt", l.playwrightTraces)

	if len(errs) > 0 {
		var b strings.Builder
		for _, err := range errs {
			b.WriteString(err.Error() + "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "errors.txt"), []byte(b.String()), 0o600); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// playwrightTraces lists the run-relative paths of trace.zip files that
// Playwright kept for failed tests.
func (l *Lab) playwrightTraces(context.Context) (string, error) {
	var b strings.Builder
	root := filepath.Join(l.Run.Dir, "playwright")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "trace.zip" {
			rel, err := filepath.Rel(l.Run.Dir, p)
			if err != nil {
				return err
			}
			b.WriteString(filepath.ToSlash(rel) + "\n")
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return b.String(), err
}
