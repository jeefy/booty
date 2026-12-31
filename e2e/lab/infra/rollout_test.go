package infra

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

const (
	rolloutOld    = "10.77.0.1:5000/booty:old"
	rolloutNew    = "10.77.0.1:5000/booty:new"
	rolloutDigest = "10.77.0.1:5000/booty@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	zfsSelector   = "booty.dev/zfs"
	// The ZFS agent images of rolloutOld and rolloutNew
	// (platform.ZFSAgentImage), which the agent DaemonSet runs.
	rolloutOldAgent = rolloutOld + platform.ZFSAgentSuffix
	rolloutNewAgent = rolloutNew + platform.ZFSAgentSuffix
)

// testWorkload is one item of a `kubectl get … -o json` List.
type testWorkload struct {
	kind, ns, name string
	uid            string
	generation     int
	replicas       *int // spec.replicas; nil leaves it out
	initImages     []string
	images         []string
	nodeSelector   map[string]string
	labels         map[string]string // a Node's
	status         map[string]any
	// A Pod's: the DaemonSet that owns it, its node, whether it is
	// terminating; status above holds its conditions.
	ownerUID string
	nodeName string
	deleting bool
}

func (w testWorkload) item() map[string]any {
	containers := func(images []string) []any {
		cs := []any{}
		for i, img := range images {
			cs = append(cs, map[string]any{"name": fmt.Sprintf("c%d", i), "image": img})
		}
		return cs
	}
	md := map[string]any{"name": w.name, "generation": w.generation}
	if w.ns != "" {
		md["namespace"] = w.ns
	}
	if w.uid != "" {
		md["uid"] = w.uid
	}
	if w.labels != nil {
		md["labels"] = w.labels
	}
	it := map[string]any{"apiVersion": "v1", "kind": w.kind, "metadata": md, "status": w.status}
	switch w.kind {
	case "Node":
		return it
	case "Pod":
		if w.ownerUID != "" {
			md["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet", "name": "owner", "uid": w.ownerUID, "controller": true}}
		}
		if w.deleting {
			md["deletionTimestamp"] = "2026-12-27T09:00:00Z"
		}
		spec := map[string]any{"containers": containers(w.images)}
		if len(w.initImages) > 0 {
			spec["initContainers"] = containers(w.initImages)
		}
		if w.nodeName != "" {
			spec["nodeName"] = w.nodeName
		}
		it["spec"] = spec
		return it
	}
	pod := map[string]any{"containers": containers(w.images)}
	if len(w.initImages) > 0 {
		pod["initContainers"] = containers(w.initImages)
	}
	if w.nodeSelector != nil {
		pod["nodeSelector"] = w.nodeSelector
	}
	tmpl := map[string]any{"spec": pod}
	spec := map[string]any{}
	if w.replicas != nil {
		spec["replicas"] = *w.replicas
	}
	if w.kind == "CronJob" {
		spec["jobTemplate"] = map[string]any{"spec": map[string]any{"template": tmpl}}
	} else {
		spec["template"] = tmpl
	}
	it["spec"] = spec
	return it
}

func testList(t *testing.T, ws ...testWorkload) []byte {
	t.Helper()
	items := []any{}
	for _, w := range ws {
		items = append(items, w.item())
	}
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func intp(n int) *int { return &n }

// agentUID is the agent DaemonSet's metadata.uid, which its pods' owner
// references name.
const agentUID = "6f1c1a52-agent"

// zfsAgent is the agent DaemonSet on node1 and node2, rolled out on image
// unless status says otherwise.
func zfsAgent(image string, status map[string]any) testWorkload {
	if status == nil {
		status = map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 2}
	}
	return testWorkload{kind: "DaemonSet", ns: "booty-zfs", name: "booty-zfs-agent", uid: agentUID, generation: 1,
		images: []string{image}, nodeSelector: map[string]string{zfsSelector: "true"}, status: status}
}

// zfsAgentAt is zfsAgent at metadata.generation generation, which Argo
// CD's apply of a new template raises; status says which generation the
// controller has observed.
func zfsAgentAt(generation int, image string, status map[string]any) testWorkload {
	w := zfsAgent(image, status)
	w.generation = generation
	return w
}

// agentPod is a pod of the agent DaemonSet on node, named
// booty-zfs-agent-<suffix>. A pod on a shut-off node is never ready: the
// node controller marks it so once the node stops reporting.
func agentPod(suffix, node, image string, ready, deleting bool) testWorkload {
	cond := "False"
	if ready {
		cond = "True"
	}
	return testWorkload{kind: "Pod", ns: "booty-zfs", name: "booty-zfs-agent-" + suffix, ownerUID: agentUID,
		nodeName: node, deleting: deleting, images: []string{image},
		status: map[string]any{"phase": "Running", "conditions": []any{
			map[string]any{"type": "PodScheduled", "status": "True"},
			map[string]any{"type": "Ready", "status": cond},
		}}}
}

// renovate is the renovate CronJob: Renovate itself, with the soak gate
// as an init container on Booty's image.
func renovate(image string) testWorkload {
	return testWorkload{kind: "CronJob", ns: "renovate", name: "renovate", generation: 1,
		initImages: []string{image}, images: []string{"ghcr.io/renovatebot/renovate:43"},
		status: map[string]any{"lastScheduleTime": "2026-12-27T08:00:00Z"}}
}

func prGate(image string) testWorkload {
	return testWorkload{kind: "CronJob", ns: "renovate", name: "renovate-pr-gate", generation: 3, images: []string{image}}
}

func deployment(image string, replicas *int, status map[string]any) testWorkload {
	return testWorkload{kind: "Deployment", ns: "tools", name: "booty-web", generation: 2, replicas: replicas, images: []string{image}, status: status}
}

func statefulSet(image string, status map[string]any) testWorkload {
	return testWorkload{kind: "StatefulSet", ns: "tools", name: "booty-db", generation: 4, replicas: intp(2), images: []string{image}, status: status}
}

func labNode(name string, labels map[string]string) testWorkload {
	return testWorkload{kind: "Node", name: name, labels: labels, status: map[string]any{}}
}

func TestImageRepository(t *testing.T) {
	for image, want := range map[string]string{
		rolloutNew:             "10.77.0.1:5000/booty",
		"10.77.0.1:5000/booty": "10.77.0.1:5000/booty",
		rolloutDigest:          "10.77.0.1:5000/booty",
		"10.77.0.1:5000/booty:new@sha256:" + strings.Repeat("0", 64): "10.77.0.1:5000/booty",
		platform.BootyImageRepo + ":v1.1.1":                          platform.BootyImageRepo,
		"booty:1":                                                    "booty",
		"booty":                                                      "booty",
	} {
		if got := imageRepository(image); got != want {
			t.Errorf("imageRepository(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestInClusterRollout(t *testing.T) {
	zfs := map[string]string{zfsSelector: "true"}
	rolledOutDeploy := map[string]any{"observedGeneration": 2, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1}
	rolledOutSTS := map[string]any{"observedGeneration": 4, "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2, "currentRevision": "booty-db-2", "updateRevision": "booty-db-2"}
	allNew := []string{
		"cronjob renovate/renovate",
		"cronjob renovate/renovate-pr-gate",
		"daemonset booty-zfs/booty-zfs-agent",
		"deployment tools/booty-web",
		"statefulset tools/booty-db",
	}
	for name, tc := range map[string]struct {
		list          []byte // raw JSON; nil: testList(items)
		items         []testWorkload
		image         string // default rolloutNew
		gone          []string
		wantWorkloads []string // labels, as the success note names them
		wantLagging   []string
		wantDeletes   []string // "<namespace>/<name> on <node>"
		wantErr       string
	}{
		"empty list": {
			list: []byte(`{"apiVersion":"v1","items":[],"kind":"List","metadata":{"resourceVersion":""}}`),
		},
		"malformed JSON": {
			list:    []byte(`{"apiVersion":"v1","items":[`),
			wantErr: "decode",
		},
		"no output": {
			list:    []byte(""),
			wantErr: "decode",
		},
		"unexpected kind": {
			items:   []testWorkload{{kind: "ReplicaSet", ns: "x", name: "y", images: []string{rolloutNew}}},
			wantErr: "ReplicaSet x/y",
		},
		"no Booty image": {
			items:   []testWorkload{zfsAgent(rolloutNew, nil)},
			image:   " ",
			wantErr: "no Booty image",
		},
		"unrelated images": {
			items: []testWorkload{
				{kind: "Deployment", ns: "gitea", name: "gitea", generation: 1, images: []string{"docker.gitea.com/gitea:1.25"}, status: map[string]any{}},
				{kind: "DaemonSet", ns: "x", name: "other-repo", generation: 1, images: []string{"10.77.0.1:5000/booty-zfs:old", "10.77.0.1:5000/bootyctl:new"}},
				{kind: "CronJob", ns: "x", name: "release", images: []string{platform.BootyImageRepo + ":v1.1.1", platform.DefaultBootyContainerImage}},
				labNode("node1", map[string]string{zfsSelector: "true"}),
			},
		},
		"old image everywhere": {
			items:         []testWorkload{zfsAgent(rolloutOld, nil), renovate(rolloutOld), prGate(rolloutOld)},
			wantWorkloads: []string{"cronjob renovate/renovate", "cronjob renovate/renovate-pr-gate", "daemonset booty-zfs/booty-zfs-agent"},
			wantLagging: []string{
				"cronjob renovate/renovate runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
				"cronjob renovate/renovate-pr-gate runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
				"daemonset booty-zfs/booty-zfs-agent runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
			},
		},
		"new image rolled out": {
			items: []testWorkload{
				prGate(rolloutNew), zfsAgent(rolloutNew, nil), renovate(rolloutNew),
				deployment(rolloutNew, nil, rolledOutDeploy), statefulSet(rolloutNew, rolledOutSTS),
				labNode("node1", map[string]string{zfsSelector: "true"}), labNode("node2", map[string]string{zfsSelector: "true"}),
			},
			wantWorkloads: allNew,
		},
		"daemonset: Argo CD applied, controller has not seen it": {
			items: []testWorkload{zfsAgent(rolloutNew, map[string]any{
				"observedGeneration": 0, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 2,
			})},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has generation 1 not yet observed (observed 0)"},
		},
		"daemonset mid-rollout": {
			items: []testWorkload{zfsAgent(rolloutNew, map[string]any{
				"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1,
			})},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2"},
		},
		"daemonset updated, new pod not yet available": {
			items: []testWorkload{zfsAgent(rolloutNew, map[string]any{
				"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 1,
			})},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent available 1 of 2"},
		},
		"deployment mid-rollout, replicas defaulting to 1": {
			items: []testWorkload{deployment(rolloutNew, nil, map[string]any{
				"observedGeneration": 2, "replicas": 2, "updatedReplicas": 1, "availableReplicas": 1,
			})},
			wantWorkloads: []string{"deployment tools/booty-web"},
			wantLagging:   []string{"deployment tools/booty-web has 2 replicas, want 1"},
		},
		"deployment: generation not observed, new pod not available": {
			items: []testWorkload{deployment(rolloutNew, intp(2), map[string]any{
				"observedGeneration": 1, "replicas": 2, "updatedReplicas": 0, "availableReplicas": 2,
			})},
			wantWorkloads: []string{"deployment tools/booty-web"},
			wantLagging:   []string{"deployment tools/booty-web has generation 2 not yet observed (observed 1), updated 0 of 2"},
		},
		"deployment scaled to zero": {
			items:         []testWorkload{deployment(rolloutNew, intp(0), map[string]any{"observedGeneration": 2})},
			wantWorkloads: []string{"deployment tools/booty-web"},
		},
		"deployment without status": {
			items:         []testWorkload{deployment(rolloutNew, nil, nil)},
			wantWorkloads: []string{"deployment tools/booty-web"},
			wantLagging:   []string{"deployment tools/booty-web has generation 2 not yet observed (observed 0), updated 0 of 1, available 0 of 1, has 0 replicas, want 1"},
		},
		"statefulset mid-rollout": {
			items: []testWorkload{statefulSet(rolloutNew, map[string]any{
				"observedGeneration": 4, "replicas": 2, "updatedReplicas": 1, "readyReplicas": 1,
				"currentRevision": "booty-db-1", "updateRevision": "booty-db-2",
			})},
			wantWorkloads: []string{"statefulset tools/booty-db"},
			wantLagging:   []string{"statefulset tools/booty-db updated 1 of 2, ready 1 of 2, at revision booty-db-1, updating to booty-db-2"},
		},
		"statefulset all updated, revision not yet current": {
			items: []testWorkload{statefulSet(rolloutNew, map[string]any{
				"observedGeneration": 4, "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2,
				"currentRevision": "booty-db-1", "updateRevision": "booty-db-2",
			})},
			wantWorkloads: []string{"statefulset tools/booty-db"},
			wantLagging:   []string{"statefulset tools/booty-db at revision booty-db-1, updating to booty-db-2"},
		},
		"statefulset without revisions": {
			items: []testWorkload{statefulSet(rolloutNew, map[string]any{
				"observedGeneration": 4, "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2, "updateRevision": "booty-db-2",
			})},
			wantWorkloads: []string{"statefulset tools/booty-db"},
		},
		"init container on the old image": {
			items:         []testWorkload{renovate(rolloutOld)},
			wantWorkloads: []string{"cronjob renovate/renovate"},
			wantLagging:   []string{"cronjob renovate/renovate runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent"},
		},
		"init container and container on two old images": {
			items: []testWorkload{{kind: "Deployment", ns: "tools", name: "two", generation: 1, replicas: intp(1),
				initImages: []string{"10.77.0.1:5000/booty:b"}, images: []string{"10.77.0.1:5000/booty:a", rolloutNew, "10.77.0.1:5000/booty:a"},
				status: rolledOutDeploy}},
			wantWorkloads: []string{"deployment tools/two"},
			wantLagging:   []string{"deployment tools/two runs 10.77.0.1:5000/booty:a and 10.77.0.1:5000/booty:b, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent"},
		},
		"cronjob: only the template counts": {
			items:         []testWorkload{prGate(rolloutNew)},
			wantWorkloads: []string{"cronjob renovate/renovate-pr-gate"},
		},
		"digest and untagged forms of the repository lag a tag": {
			items: []testWorkload{
				prGate(rolloutDigest),
				{kind: "CronJob", ns: "renovate", name: "deploy-watchdog", images: []string{"10.77.0.1:5000/booty"}},
			},
			wantWorkloads: []string{"cronjob renovate/deploy-watchdog", "cronjob renovate/renovate-pr-gate"},
			wantLagging: []string{
				"cronjob renovate/deploy-watchdog runs 10.77.0.1:5000/booty, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
				"cronjob renovate/renovate-pr-gate runs " + rolloutDigest + ", want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent",
			},
		},
		"wanted image by digest": {
			items:         []testWorkload{zfsAgent(rolloutDigest, nil), prGate(rolloutNew)},
			image:         rolloutDigest,
			wantWorkloads: []string{"cronjob renovate/renovate-pr-gate", "daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"cronjob renovate/renovate-pr-gate runs 10.77.0.1:5000/booty:new, want " + rolloutDigest},
		},
		// The agent DaemonSet runs the Booty image's ZFS agent image, the
		// same repository with platform.ZFSAgentSuffix on the tag. That
		// counts as the Booty image; an older build's agent image does not.
		"zfs agent image rolled out": {
			items:         []testWorkload{zfsAgent(rolloutNewAgent, nil), prGate(rolloutNew)},
			wantWorkloads: []string{"cronjob renovate/renovate-pr-gate", "daemonset booty-zfs/booty-zfs-agent"},
		},
		"zfs agent image mid-rollout": {
			items: []testWorkload{zfsAgent(rolloutNewAgent, map[string]any{
				"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1,
			})},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2"},
		},
		"old zfs agent image": {
			items:         []testWorkload{zfsAgent(rolloutOldAgent, nil)},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent runs 10.77.0.1:5000/booty:old-zfs-agent, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent"},
		},
		// :latest derives no agent image (platform.ZFSAgentImage), so a
		// latest-zfs-agent is not current.
		"wanted :latest, agent on latest-zfs-agent": {
			items:         []testWorkload{zfsAgent("10.77.0.1:5000/booty:latest-zfs-agent", nil)},
			image:         "10.77.0.1:5000/booty:latest",
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent runs 10.77.0.1:5000/booty:latest-zfs-agent, want 10.77.0.1:5000/booty:latest"},
		},
		// Phase 6's wave B shuts node2 off for good but leaves its Node
		// behind until phase 7. With RollingUpdate's default
		// maxUnavailable of 1, node2's pod, which can never become
		// available again, uses up the budget, so the controller never
		// replaces node1's available old pod: the lab deletes it and checks
		// the pods on node1 instead of the DaemonSet's counts.
		"shut-off node2, Argo CD has not applied the commit": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutOld, nil),
				agentPod("n1old", "node1", rolloutOld, true, false),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent runs 10.77.0.1:5000/booty:old, want 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent (node2 is shut off)"},
		},
		"shut-off node2, controller has not seen the new template": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 0, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, true, false),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has generation 1 not yet observed (observed 0) (node2 is shut off)"},
		},
		"shut-off node2, controller stuck at maxUnavailable": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, true, false),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1old on node1 running 10.77.0.1:5000/booty:old (node2 is shut off)"},
			wantDeletes:   []string{"booty-zfs/booty-zfs-agent-n1old on node1"},
		},
		// Defensive cases, which the lab does not run into: the controller
		// only creates a replacement on node2, which stays pending, once
		// node2's old pod has reached a terminal phase, as kubelet's
		// graceful node shutdown (which k0s does not enable by default)
		// would leave it. With node2's kubelet just gone, the deleted old
		// pod keeps a non-terminal phase and the controller creates none.
		// The second case is more defensive still: without surge, the
		// controller does not create n1new while n1old is terminating.
		// The phase of n2old does not matter: daemonSetPods never reads it.
		"defensive: shut-off node2 with a pending replacement, node1 still old": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, true, false),
				agentPod("n2old", "node2", rolloutOld, false, true),
				agentPod("n2new", "node2", rolloutNew, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1old on node1 running 10.77.0.1:5000/booty:old (node2 is shut off)"},
			wantDeletes:   []string{"booty-zfs/booty-zfs-agent-n1old on node1"},
		},
		"defensive: shut-off node2 with a pending replacement, node1's new pod ready next to its terminating old one": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, false, true),
				agentPod("n1new", "node1", rolloutNew, true, false),
				agentPod("n2old", "node2", rolloutOld, false, true),
				agentPod("n2new", "node2", rolloutNew, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
		},
		"shut-off node2, node1's old pod terminating": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, true, true),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has no pod on node1 running 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent (node2 is shut off)"},
		},
		"shut-off node2, node1's new pod not ready": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 0}),
				agentPod("n1new", "node1", rolloutNew, false, false),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1new on node1 not ready (node2 is shut off)"},
		},
		"shut-off node2, node1's new pod ready, node2's pod stale": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
				agentPod("n1new", "node1", rolloutNew, true, false),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
		},
		"shut-off node2, a stale pod next to node1's ready new one": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
				agentPod("n1new", "node1", rolloutNew, true, false),
				agentPod("n1old", "node1", rolloutOld, true, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1old on node1 running 10.77.0.1:5000/booty:old (node2 is shut off)"},
			wantDeletes:   []string{"booty-zfs/booty-zfs-agent-n1old on node1"},
		},
		"shut-off node2, two new pods on node1": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, nil),
				agentPod("n1a", "node1", rolloutNew, true, false),
				agentPod("n1b", "node1", rolloutNew, true, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has 2 pods on node1 running 10.77.0.1:5000/booty:new or 10.77.0.1:5000/booty:new-zfs-agent (node2 is shut off)"},
		},
		"shut-off node2, node1's old zfs agent pod": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNewAgent, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOldAgent, true, false),
				agentPod("n2old", "node2", rolloutOldAgent, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1old on node1 running 10.77.0.1:5000/booty:old-zfs-agent (node2 is shut off)"},
			wantDeletes:   []string{"booty-zfs/booty-zfs-agent-n1old on node1"},
		},
		"shut-off node2, node1's new zfs agent pod ready": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNewAgent, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
				agentPod("n1new", "node1", rolloutNewAgent, true, false),
				agentPod("n2old", "node2", rolloutOldAgent, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
		},
		// Only the DaemonSet's own pods count: owner references name its
		// uid.
		"shut-off node2, other pods on node1": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, nil),
				{kind: "Pod", ns: "booty-zfs", name: "debug", nodeName: "node1", images: []string{rolloutOld}, status: map[string]any{}},
				{kind: "Pod", ns: "booty-zfs", name: "other-ds-x", ownerUID: "other", nodeName: "node1", images: []string{rolloutOld}, status: map[string]any{}},
				agentPod("n1new", "node1", rolloutNew, true, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
		},
		"shut-off node2, a node1 pod without the Booty image": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, nil),
				{kind: "Pod", ns: "booty-zfs", name: "booty-zfs-agent-n1other", ownerUID: agentUID, nodeName: "node1", images: []string{"busybox:1"}, status: map[string]any{}},
				agentPod("n1new", "node1", rolloutNew, true, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (up to date on node1; node2 is shut off)"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent has pod booty-zfs-agent-n1other on node1 not on 10.77.0.1:5000/booty (node2 is shut off)"},
			wantDeletes:   []string{"booty-zfs/booty-zfs-agent-n1other on node1"},
		},
		"shut-off node2, node1 not labelled for the agent": {
			items: []testWorkload{
				labNode("node1", nil), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 1, "updatedNumberScheduled": 0, "numberAvailable": 0}),
				agentPod("n2old", "node2", rolloutOld, false, false),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (node2 is shut off)"},
		},
		"both nodes shut off": {
			items: []testWorkload{
				labNode("node1", zfs), labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 0, "numberAvailable": 0}),
			},
			gone:          []string{"node1", "node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent (node1, node2 are shut off)"},
		},
		"shut-off node the daemonset does not select": {
			items: []testWorkload{
				labNode("node2", map[string]string{"other": "true"}),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2"},
		},
		"shut-off node whose Node is gone": {
			items: []testWorkload{
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 1, "updatedNumberScheduled": 1, "numberAvailable": 1}),
			},
			gone:          []string{"node2"},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
		},
		"running node is never excused": {
			items: []testWorkload{
				labNode("node2", zfs),
				zfsAgent(rolloutNew, map[string]any{"observedGeneration": 1, "desiredNumberScheduled": 2, "updatedNumberScheduled": 1, "numberAvailable": 1}),
				agentPod("n1old", "node1", rolloutOld, true, false),
			},
			wantWorkloads: []string{"daemonset booty-zfs/booty-zfs-agent"},
			wantLagging:   []string{"daemonset booty-zfs/booty-zfs-agent updated 1 of 2, available 1 of 2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			list := tc.list
			if list == nil {
				list = testList(t, tc.items...)
			}
			image := tc.image
			if image == "" {
				image = rolloutNew
			}
			r, err := inClusterRollout(list, image, tc.gone)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one naming %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var workloads, deletes []string
			for _, w := range r.workloads {
				workloads = append(workloads, w.label(nil))
			}
			for _, p := range r.deletes {
				deletes = append(deletes, p.String())
			}
			if !reflect.DeepEqual(workloads, tc.wantWorkloads) {
				t.Errorf("workloads = %q, want %q", workloads, tc.wantWorkloads)
			}
			if lagging := r.lagging(); !reflect.DeepEqual(lagging, tc.wantLagging) {
				t.Errorf("lagging = %q, want %q", lagging, tc.wantLagging)
			}
			if !reflect.DeepEqual(deletes, tc.wantDeletes) {
				t.Errorf("deletes = %q, want %q", deletes, tc.wantDeletes)
			}
		})
	}
}
