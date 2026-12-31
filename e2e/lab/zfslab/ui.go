package zfslab

import (
	"fmt"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labtest"
	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// RanOne checks a run of hack/lab/playwright/specs/zfs.spec.ts: the spec
// skips every test but the one LAB_ZFS_UI names, and each title starts
// with "<name>: ". labtest.C.Playwright reports failed tests itself; this
// catches a run where the gate and the item disagree.
func RanOne(tests []labtest.PlaywrightTest, name string) error {
	var ran []string
	for _, t := range tests {
		if t.Status != "skipped" {
			ran = append(ran, t.Title)
		}
	}
	switch {
	case len(ran) != 1:
		return fmt.Errorf("%d of %d tests ran (%q), want only the %s test", len(ran), len(tests), ran, name)
	case !strings.HasPrefix(ran[0], name+": "):
		return fmt.Errorf("ran %q, not the %s test", ran[0], name)
	}
	return nil
}

// VdevLines are the lines the web UI's pool card should list for vdevs
// (vdevLine, web/src/views/ZFSView.vue): "<layout>: <device>, <device>"
// for a data vdev, "<class> <layout>: <device>, ..." for the other
// classes. An empty class or layout is the CRD default, data or stripe
// (v1alpha1/types.go:129-132).
func VdevLines(vdevs []zfsv1.Vdev) []string {
	out := make([]string, 0, len(vdevs))
	for _, v := range vdevs {
		head := string(v.Layout)
		if head == "" {
			head = "stripe"
		}
		if v.Class != "" && v.Class != "data" {
			head = string(v.Class) + " " + head
		}
		out = append(out, head+": "+strings.Join(v.Devices, ", "))
	}
	return out
}
