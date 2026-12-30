package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

// zfsRoot returns a new directory holding the given directories, relative
// to it.
func zfsRoot(t *testing.T, dirs ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// fakeZFSRoot points zfsHostRoot, for one test, at a new directory holding
// the given directories, relative to it.
func fakeZFSRoot(t *testing.T, dirs ...string) {
	t.Helper()
	root := zfsRoot(t, dirs...)
	old := zfsHostRoot
	t.Cleanup(func() { zfsHostRoot = old })
	zfsHostRoot = root
}

func TestUpJoinHaveZFSFlag(t *testing.T) {
	for name, cmd := range map[string]*cobra.Command{"up": newUpCmd(), "join": newJoinCmd()} {
		f := cmd.Flags().Lookup("zfs")
		if f == nil {
			t.Errorf("bootyctl %s has no --zfs flag", name)
			continue
		}
		if f.Value.Type() != "bool" {
			t.Errorf("bootyctl %s --zfs is a %s flag, want bool", name, f.Value.Type())
		}
		// kubelet applies join's labels only when the node first
		// registers, and join does not patch the Node.
		if name == "join" && !strings.Contains(f.Usage, "changes no label") {
			t.Errorf("bootyctl join --zfs usage %q does not say a registered node keeps its label", f.Usage)
		}
	}
}

func TestDetectZFS(t *testing.T) {
	for _, tc := range []struct {
		name string
		dirs []string
		want bool
	}{
		{"module loaded", []string{"sys/module/zfs"}, true},
		{"device only", []string{"dev/zfs"}, true},
		{"neither", []string{"sys/module/ext4", "dev"}, false},
	} {
		if got := detectZFS(zfsRoot(t, tc.dirs...)); got != tc.want {
			t.Errorf("%s: detectZFS = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestUpDryRunZFSLabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dirs   []string
		args   []string
		line   string
		labels bool
	}{
		{"detected", []string{"sys/module/zfs"}, nil, "ZFS: detected; labelling this node booty.dev/zfs=true\n", true},
		{"not detected", nil, nil, "ZFS: not detected (no /sys/module/zfs or /dev/zfs); pass --zfs to label this node booty.dev/zfs=true\n", false},
		{"--zfs", nil, []string{"--zfs"}, "ZFS: --zfs; labelling this node booty.dev/zfs=true\n", true},
		{"--zfs=false", []string{"dev/zfs"}, []string{"--zfs=false"}, "ZFS: --zfs=false; not labelling this node booty.dev/zfs=true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHostChecks(t, platform.UsrLocal, false, nil)
			fakeZFSRoot(t, tc.dirs...)
			out, err := runCLI(t, "", append([]string{"up", "--dry-run", "--endpoint", "192.168.50.10"}, tc.args...)...)
			if err != nil {
				t.Fatalf("up --dry-run: %v\n%s", err, out)
			}
			if !strings.Contains(out, tc.line) {
				t.Errorf("up --dry-run lacks %q:\n%s", tc.line, out)
			}
			if got := strings.Contains(out, " --labels=booty.dev/zfs=true\n"); got != tc.labels {
				t.Errorf("up --dry-run unit has --labels=booty.dev/zfs=true: %t, want %t:\n%s", got, tc.labels, out)
			}
		})
	}
}

func TestJoinDryRunZFSLabel(t *testing.T) {
	srv, _ := enrollCounter(t)
	stubHostChecks(t, platform.UsrLocal, false, nil)
	fakeZFSRoot(t, "sys/module/zfs")
	out, err := runJoin(t, srv.URL, "--dry-run")
	if err != nil {
		t.Fatalf("join --dry-run: %v\n%s", err, out)
	}
	if want := "ZFS: detected; labelling this node booty.dev/zfs=true\n"; !strings.Contains(out, want) {
		t.Errorf("join --dry-run lacks %q:\n%s", want, out)
	}
}

func TestApplyZFSLabel(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		node    string
		d       zfsDecision
		patches []string
		note    string
	}{
		{"label", "node1", zfsDecision{Label: true}, []string{`{"metadata":{"labels":{"booty.dev/zfs":"true"}}}`}, "Labelled node node1 booty.dev/zfs=true"},
		{"--zfs=false", "node1", zfsDecision{Explicit: true}, []string{`{"metadata":{"labels":{"booty.dev/zfs":null}}}`}, "Removed label booty.dev/zfs from node node1"},
		{"not detected", "node1", zfsDecision{}, nil, ""},
		// With no hostname there is no Node to patch: up prints how to
		// do it by hand instead.
		{"no hostname", "", zfsDecision{Label: true}, nil, "Hostname unknown; label this node booty.dev/zfs=true with kubectl"},
		{"no hostname, --zfs=false", "", zfsDecision{Explicit: true}, nil, "Hostname unknown; remove the label booty.dev/zfs from this node with kubectl"},
		{"no hostname, not detected", "", zfsDecision{}, nil, ""},
	} {
		api, client, _ := fake.New(t)
		note, err := applyZFSLabel(ctx, client, tc.node, tc.d)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := api.Patches["/api/v1/nodes/"+tc.node]; !slices.Equal(got, tc.patches) {
			t.Errorf("%s: patches = %q, want %q", tc.name, got, tc.patches)
		}
		if note != tc.note {
			t.Errorf("%s: note = %q, want %q", tc.name, note, tc.note)
		}
	}

	// A Node that has not registered yet gets the label from k0s --labels,
	// and has no label for --zfs=false to remove.
	for _, tc := range []struct {
		name string
		d    zfsDecision
		note string
	}{
		{"unregistered node", zfsDecision{Label: true}, "Node node1 has not registered yet; k0s labels it booty.dev/zfs=true when it does"},
		{"unregistered node, --zfs=false", zfsDecision{Explicit: true}, ""},
	} {
		api, client, _ := fake.New(t)
		api.Fail = http.StatusNotFound
		note, err := applyZFSLabel(ctx, client, "node1", tc.d)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if note != tc.note {
			t.Errorf("%s: note = %q, want %q", tc.name, note, tc.note)
		}
	}
}
