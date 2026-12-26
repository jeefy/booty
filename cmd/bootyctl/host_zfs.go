package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/platform"
)

// zfsNodeLabel is the node label --zfs asks for.
const zfsNodeLabel = platform.ZFSNodeLabel + "=true"

// zfsSignals are the paths, relative to the host root, that show a host
// can run ZFS: the loaded kernel module and its control device.
var zfsSignals = []string{"sys/module/zfs", "dev/zfs"}

// detectZFS reports whether any of zfsSignals exists under root.
func detectZFS(root string) bool {
	for _, p := range zfsSignals {
		if _, err := os.Stat(filepath.Join(root, p)); err == nil {
			return true
		}
	}
	return false
}

// zfsDecision is what up and join do about platform.ZFSNodeLabel.
type zfsDecision struct {
	// Label gives the node booty.dev/zfs=true.
	Label bool
	// Explicit is set when --zfs was passed. Then up also removes the
	// label from a node that should not have it; without the flag, a
	// host where no ZFS was detected keeps any label it has.
	Explicit bool
	// Line is what up and join print about it.
	Line string
}

// decideZFS follows --zfs when it was passed (passed reports that, zfs is
// its value), and otherwise detectZFS on root.
func decideZFS(passed, zfs bool, root string) zfsDecision {
	switch {
	case passed && zfs:
		return zfsDecision{Label: true, Explicit: true, Line: "ZFS: --zfs; labelling this node " + zfsNodeLabel}
	case passed:
		return zfsDecision{Explicit: true, Line: "ZFS: --zfs=false; not labelling this node " + zfsNodeLabel}
	case detectZFS(root):
		return zfsDecision{Label: true, Line: "ZFS: detected; labelling this node " + zfsNodeLabel}
	default:
		return zfsDecision{Line: "ZFS: not detected (no /sys/module/zfs or /dev/zfs); pass --zfs to label this node " + zfsNodeLabel}
	}
}

// Labels are the node labels the k0s unit registers the node with.
func (d zfsDecision) Labels() []string {
	if d.Label {
		return []string{zfsNodeLabel}
	}
	return nil
}

// applyZFSLabel brings the label on node in line with d. kubelet applies
// the unit's --labels only when the node first registers, so a re-run of
// up patches the Node itself. It returns the line up prints, "" when it
// changed nothing. A node that has not registered yet is no error: k0s
// labels it when it does.
func applyZFSLabel(ctx context.Context, c *k8s.Client, node string, d zfsDecision) (string, error) {
	if !d.Label && !d.Explicit {
		return "", nil
	}
	var value *string
	if d.Label {
		v := "true"
		value = &v
	}
	err := c.SetNodeLabel(ctx, node, platform.ZFSNodeLabel, value)
	switch {
	case k8s.IsNotFound(err) && d.Label:
		return fmt.Sprintf("Node %s has not registered yet; k0s labels it %s when it does", node, zfsNodeLabel), nil
	case k8s.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", err
	case d.Label:
		return fmt.Sprintf("Labelled node %s %s", node, zfsNodeLabel), nil
	default:
		return fmt.Sprintf("Removed label %s from node %s", platform.ZFSNodeLabel, node), nil
	}
}

// zfsUsage is the help of up's and join's --zfs flag.
const zfsUsage = "Label this node " + zfsNodeLabel + " so the ZFS agent runs on it (default: when /sys/module/zfs or /dev/zfs exists); --zfs=false turns it off"
