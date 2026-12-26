//go:build lab

// Package lab_test is the homelab validation suite. It drives real VMs, so it
// builds only with -tags=lab and runs only with LAB=1 on a host with
// /dev/kvm. The lab CLI (hack/lab/lab run) is the normal way to start it.
package lab_test

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
)

var (
	stateFlag    = flag.String("lab.state", labenv.DefaultStateRoot(), "lab state directory")
	runDirFlag   = flag.String("lab.run-dir", "", "run directory (default <state>/runs/<UTC timestamp>)")
	fromFlag     = flag.Int("lab.from", 0, "first phase to run, 0..8")
	modeFlag     = flag.String("lab.mode", "fresh", "fresh or resumed")
	xfailFlag    = flag.String("lab.xfail", "", "xfail list (default <repo>/e2e/lab/xfail.yaml)")
	versionsFlag = flag.String("lab.versions", "", "pinned versions (default <repo>/hack/lab/versions.env)")
)

func TestMain(m *testing.M) {
	flag.Parse()
	repo, err := labenv.RepoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *xfailFlag == "" {
		*xfailFlag = filepath.Join(repo, "e2e", "lab", "xfail.yaml")
	}
	if *versionsFlag == "" {
		*versionsFlag = filepath.Join(repo, "hack", "lab", "versions.env")
	}
	os.Exit(m.Run())
}

func TestLab(t *testing.T) {
	if os.Getenv("LAB") != "1" {
		t.Skip("set LAB=1 to run the lab suite; it creates VMs and takes hours")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no KVM: %v", err)
	}
	l, err := labtest.New(labtest.Options{
		State:        labenv.State{Root: *stateFlag},
		RunDir:       *runDirFlag,
		Mode:         *modeFlag,
		From:         *fromFlag,
		XFailPath:    *xfailFlag,
		VersionsPath: *versionsFlag,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("report: %s", filepath.Join(l.Run.Dir, "report.md"))
	l.Hooks.Checkpoint = checkpointHook(l)
	l.RunPhases(t, []labtest.Phase{
		{N: 0, Name: "topology", Run: phase0Topology},
		{N: 1, Name: "bootstrap", Run: phase1Bootstrap},
		{N: 2, Name: "login", Run: phase2Login},
		{N: 3, Name: "zfs", Run: phase3ZFS},
		{N: 4, Name: "csi", Run: phase4CSI},
		{N: 5, Name: "zfs-api", Run: phase5ZFSAPI},
		{N: 6, Name: "fleet", Run: phase6Fleet},
		{N: 7, Name: "telemetry", Run: phase7Telemetry},
		{N: 8, Name: "image-checks", Run: phase8ImageChecks},
	})
}
