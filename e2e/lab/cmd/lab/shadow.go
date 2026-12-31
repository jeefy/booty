package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/shadow"
)

const shadowUsage = `usage:
  lab shadow fetch --from-production   copy the production data dir and booty-config
                                       (read-only; asks you to type $LAB_PROD_HOST first)
  lab shadow run                       build #104, extract the pinned releases and run
                                       TestShadow on clones of the copy

shadow fetch reads production from your own environment: LAB_PROD_HOST is the
production host's ssh alias, also its kube context name, and LAB_PROD_DATA is
the absolute path of Booty's data dir there. It refuses to run without both.

KEEP_SHADOW=1 keeps the copy and the clones after the run; otherwise both are deleted.`

func init() {
	register("shadow", "fetch --from-production | run: production shadow run (spec §6)", runShadow)
}

func runShadow(ctx context.Context, args []string) error {
	st := labenv.State{Root: labenv.DefaultStateRoot()}
	switch {
	case len(args) > 0 && args[0] == "fetch":
		return shadowFetch(ctx, st, args[1:])
	case len(args) > 0 && args[0] == "run":
		return shadowRun(ctx, st, args[1:])
	}
	fmt.Fprintln(os.Stderr, shadowUsage)
	return errors.New("lab shadow: want fetch or run")
}

func shadowFetch(ctx context.Context, st labenv.State, args []string) error {
	fs := flag.NewFlagSet("shadow fetch", flag.ContinueOnError)
	fromProd := fs.Bool("from-production", false, "acknowledge that this reads production ($"+shadow.EnvProdHost+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("shadow fetch: unexpected arguments %q", fs.Args())
	}
	if !*fromProd {
		return errors.New("shadow fetch reads production over ssh and kubectl; pass --from-production to go on")
	}
	// The target comes from the user's own environment, which only this
	// command sees; the lab's scrubbed environment never carries it.
	prod, err := shadow.ProdTargetFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("shadow fetch: %w", err)
	}
	rec, err := shadow.NewFetcher(st, prod, os.Stdin, os.Stderr).Fetch(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("copied %d bytes from %s and configmap keys %s into %s\n",
		rec.Bytes, rec.Source, strings.Join(rec.ConfigKeys, ","), shadow.ProdCopy(st))
	return nil
}

func shadowRun(ctx context.Context, st labenv.State, args []string) error {
	fs := flag.NewFlagSet("shadow run", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("shadow run: unexpected arguments %q", fs.Args())
	}
	repo, err := labenv.RepoRoot()
	if err != nil {
		return err
	}
	v, err := labenv.LoadVersions(filepath.Join(repo, "hack", "lab", "versions.env"))
	if err != nil {
		return err
	}
	rels, err := shadow.Releases(v)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(shadow.ProdCopy(st), "hardware.json")); err != nil {
		return fmt.Errorf("no production copy at %s; run `hack/lab/lab shadow fetch --from-production` first", shadow.ProdCopy(st))
	}
	env := labenv.NewEnv(st)
	version, err := shadow.BuildPR(ctx, env, repo, shadow.PRBinary(st))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "built %s (%s)\n", shadow.PRBinary(st), version)
	for _, rel := range rels {
		if err := shadow.PullRelease(ctx, env, rel, shadow.ReleaseBinary(st, rel)); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "extracted %s from %s\n", shadow.ReleaseBinary(st, rel), rel.Image)
	}

	keep := os.Getenv("KEEP_SHADOW") == "1"
	testEnv := labenv.Env{State: st, Extra: map[string]string{"LAB_SHADOW": "1"}}
	if keep {
		testEnv.Extra["KEEP_SHADOW"] = "1"
	}
	cmd := testEnv.Command(ctx, "go", "test", "-tags=lab", "-count=1", "-timeout=60m", "-v",
		"-run", "^TestShadow$", "./e2e/lab", "-args", "-lab.state="+st.Root)
	cmd.Dir = repo
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	testErr := cmd.Run()
	if keep {
		fmt.Fprintf(os.Stderr, "KEEP_SHADOW=1: kept %s\n", shadow.ProdCopy(st))
		return testErr
	}
	if err := os.RemoveAll(shadow.ProdCopy(st)); err != nil {
		return errors.Join(testErr, err)
	}
	fmt.Fprintf(os.Stderr, "deleted %s\n", shadow.ProdCopy(st))
	return testErr
}
