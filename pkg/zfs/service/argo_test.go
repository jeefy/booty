package service

import (
	"context"
	"strings"
	"testing"
)

// argoTracked is a live ZFSDataset as Argo CD v3 leaves it: only the
// tracking-id annotation, whose namespace part is the Application's
// destination namespace (ZFSDataset is cluster-scoped).
func argoTracked(name, path, trackingID string) Object {
	return Object{"apiVersion": APIVersion, "kind": "ZFSDataset",
		"metadata": map[string]any{"name": name, "resourceVersion": "7",
			"annotations": map[string]any{ArgoTrackingID: trackingID}},
		"spec": map[string]any{"nodeName": "n1", "path": path}}
}

func TestPreviewFindsArgoOwnerByTrackingID(t *testing.T) {
	s, k, g := fixture()
	ctx := context.Background()
	k.add(argoTracked("tank-gitops", "tank/gitops", "booty-zfs:storage.bluefin.io/ZFSDataset:booty-zfs/tank-gitops"))
	change := func() Object {
		return Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-gitops"},
			"spec": map[string]any{"nodeName": "n1", "path": "tank/gitops", "properties": map[string]any{"compression": "zstd"}}}
	}
	p, err := s.Preview(ctx, PreviewRequest{Object: change()})
	if err != nil {
		t.Fatal(err)
	}
	if p.GitOps == nil || p.GitOps.Instance != "booty-zfs" {
		t.Fatalf("GitOps = %+v, want owner booty-zfs from %s", p.GitOps, ArgoTrackingID)
	}
	res, err := s.Apply(ctx, ApplyRequest{Object: change(), Confirm: "tank/gitops"}, "bob")
	if err != nil || res.Mode != ModePatch {
		t.Fatalf("Apply without the Git file: res=%+v err=%v, want mode %s", res, err, ModePatch)
	}
	g.files["zfs/resources/zfsdatasets/tank-gitops.yaml"] = true
	res, err = s.Apply(ctx, ApplyRequest{Object: change(), Confirm: "tank/gitops"}, "bob")
	if err != nil || res.Mode != ModeCommitted || len(g.commits) != 1 {
		t.Fatalf("Apply with the Git file: res=%+v err=%v commits=%v, want mode %s", res, err, g.commits, ModeCommitted)
	}
	if len(k.applied) != 0 {
		t.Errorf("Booty applied the Argo CD-managed object itself: %v", k.applied)
	}
}

func TestPreviewIgnoresForeignTrackingID(t *testing.T) {
	for _, id := range []string{
		"booty-zfs:storage.bluefin.io/ZFSPool:booty-zfs/tank-other",   // kind
		"booty-zfs:storage.bluefin.io/ZFSDataset:booty-zfs/tank-copy", // name
		"booty-zfs:example.com/ZFSDataset:booty-zfs/tank-other",       // group
		"booty-zfs", // malformed
		":storage.bluefin.io/ZFSDataset:booty-zfs/tank-other", // no app
	} {
		s, k, _ := fixture()
		k.add(argoTracked("tank-other", "tank/other", id))
		ds := Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-other"},
			"spec": map[string]any{"nodeName": "n1", "path": "tank/other"}}
		res, err := s.Apply(context.Background(), ApplyRequest{Object: ds, Confirm: "tank/other"}, "")
		if err != nil || res.Mode != ModeApplied || res.Preview.GitOps != nil {
			t.Errorf("tracking-id %q: res=%+v err=%v, want mode %s and no GitOps owner", id, res, err, ModeApplied)
		}
	}
}

func TestArgoOwner(t *testing.T) {
	ds, pol := mustKind("ZFSDataset"), mustKind("ZFSSnapshotPolicy")
	obj := func(ns, name string, labels, annotations map[string]any) Object {
		md := map[string]any{"name": name}
		if ns != "" {
			md["namespace"] = ns
		}
		if labels != nil {
			md["labels"] = labels
		}
		if annotations != nil {
			md["annotations"] = annotations
		}
		return Object{"metadata": md}
	}
	for _, tc := range []struct {
		what string
		k    KindInfo
		o    Object
		want string
	}{
		{"cluster-scoped, any namespace", ds, obj("", "tank-data", nil, map[string]any{ArgoTrackingID: "apps:storage.bluefin.io/ZFSDataset:argocd/tank-data"}), "apps"},
		{"namespaced, same namespace", pol, obj("booty-zfs", "daily", nil, map[string]any{ArgoTrackingID: "booty-zfs:storage.bluefin.io/ZFSSnapshotPolicy:booty-zfs/daily"}), "booty-zfs"},
		{"namespaced, other namespace", pol, obj("booty-zfs", "daily", nil, map[string]any{ArgoTrackingID: "booty-zfs:storage.bluefin.io/ZFSSnapshotPolicy:other/daily"}), ""},
		{"legacy label", ds, obj("", "tank-data", map[string]any{ArgoInstance: "legacy"}, nil), "legacy"},
		{"legacy annotation", ds, obj("", "tank-data", nil, map[string]any{ArgoInstance: "legacy"}), "legacy"},
		{"tracking-id wins over the legacy label", ds, obj("", "tank-data", map[string]any{ArgoInstance: "legacy"},
			map[string]any{ArgoTrackingID: "apps:storage.bluefin.io/ZFSDataset:argocd/tank-data"}), "apps"},
		{"Helm's instance label is not an owner", ds, obj("", "tank-data", map[string]any{"app.kubernetes.io/instance": "release"}, nil), ""},
		{"no metadata", ds, Object{}, ""},
		{"nil object", ds, nil, ""},
	} {
		if got := argoOwner(tc.k, tc.o); got != tc.want {
			t.Errorf("%s: argoOwner() = %q, want %q", tc.what, got, tc.want)
		}
	}
}

func TestGitOpsPatchKeepsArgoTracking(t *testing.T) {
	s, k, _ := fixture()
	const id = "booty-zfs:storage.bluefin.io/ZFSDataset:booty-zfs/tank-data"
	live, ok := k.objs[key(mustKind("ZFSDataset"), "", "tank-data")]
	if !ok {
		t.Fatal("the fixture has no ZFSDataset tank-data")
	}
	meta(live)["annotations"] = map[string]any{ArgoTrackingID: id}
	spec := func() map[string]any {
		return map[string]any{"nodeName": "n1", "path": "tank/data", "properties": map[string]any{"compression": "zstd"}}
	}
	// The change as a user writes it: no tracking metadata.
	ds := Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-data"}, "spec": spec()}
	p, err := s.Preview(context.Background(), PreviewRequest{Object: ds})
	if err != nil || p.GitOps == nil {
		t.Fatalf("preview=%+v err=%v", p, err)
	}
	if strings.Contains(p.GitOps.Patch, "annotations") || strings.Contains(p.GitOps.Patch, "labels") {
		t.Errorf("the patch would strip Argo CD's tracking metadata:\n%s", p.GitOps.Patch)
	}
	if !strings.Contains(p.GitOps.Patch, "compression: zstd") {
		t.Errorf("the patch lacks the change:\n%s", p.GitOps.Patch)
	}
	// The change edited from the live object: the manifest Booty commits
	// keeps the user's annotation and drops the tracking metadata.
	edited := Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-data",
		"labels":      map[string]any{ArgoInstance: "booty-zfs"},
		"annotations": map[string]any{ArgoTrackingID: id, "example.com/note": "keep"}}, "spec": spec()}
	p, err = s.Preview(context.Background(), PreviewRequest{Object: edited})
	if err != nil || p.GitOps == nil {
		t.Fatalf("preview=%+v err=%v", p, err)
	}
	if strings.Contains(p.Manifest, ArgoTrackingID) || strings.Contains(p.Manifest, ArgoInstance) || !strings.Contains(p.Manifest, "example.com/note: keep") {
		t.Errorf("manifest, want example.com/note and no Argo CD tracking metadata:\n%s", p.Manifest)
	}
}

func TestGitOpsPatchKeepsArgoInstallationID(t *testing.T) {
	s, k, _ := fixture()
	live, ok := k.objs[key(mustKind("ZFSDataset"), "", "tank-data")]
	if !ok {
		t.Fatal("the fixture has no ZFSDataset tank-data")
	}
	meta(live)["annotations"] = map[string]any{
		ArgoTrackingID:     "booty-zfs:storage.bluefin.io/ZFSDataset:booty-zfs/tank-data",
		ArgoInstallationID: "booty",
	}
	// The change as a user writes it: no labels or annotations.
	ds := Object{"kind": "ZFSDataset", "metadata": map[string]any{"name": "tank-data"},
		"spec": map[string]any{"nodeName": "n1", "path": "tank/data", "properties": map[string]any{"compression": "zstd"}}}
	p, err := s.Preview(context.Background(), PreviewRequest{Object: ds})
	if err != nil || p.GitOps == nil {
		t.Fatalf("preview=%+v err=%v", p, err)
	}
	if strings.Contains(p.GitOps.Patch, "annotations") {
		t.Errorf("the patch would strip Argo CD's installation-id:\n%s", p.GitOps.Patch)
	}
	if got := YAML(Clean(mustKind("ZFSDataset"), live)); strings.Contains(got, ArgoInstallationID) {
		t.Errorf("Clean kept %s:\n%s", ArgoInstallationID, got)
	}
}
