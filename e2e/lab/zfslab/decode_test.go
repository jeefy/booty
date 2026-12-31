package zfslab

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

func TestDecodeStrictRejectsUnknownFields(t *testing.T) {
	in := "spec:\n  nodeName: node1\n  poolName: tank\n  mountpoint: /tank\n"
	var p zfsv1.ZFSPool
	err := DecodeStrict([]byte(in), &p)
	if err == nil || !strings.Contains(err.Error(), "mountpoint") {
		t.Fatalf("DecodeStrict = %v, want an unknown field error naming mountpoint", err)
	}
	if err := DecodeYAML([]byte(in), &p); err != nil {
		t.Fatalf("DecodeYAML: %v", err)
	}
	if p.Spec.PoolName != "tank" {
		t.Fatalf("poolName = %q, want tank", p.Spec.PoolName)
	}
}

func TestDecodeRejectsEmptyAndMultiDocuments(t *testing.T) {
	var p zfsv1.ZFSPool
	for _, in := range []string{"", "# only a comment\n", "null\n"} {
		if err := DecodeStrict([]byte(in), &p); err == nil || err.Error() != "empty document" {
			t.Errorf("DecodeStrict(%q) = %v, want empty document", in, err)
		}
	}
	if err := DecodeStrict([]byte("kind: ZFSPool\n---\nkind: ZFSPool\n"), &p); err == nil || err.Error() != "more than one document" {
		t.Errorf("two documents: %v, want more than one document", err)
	}
}

// bootyctl get prints YAML that yaml.v3 rendered from JSON: integers come
// back as floats (cmd/bootyctl/zfs.go:431-437) and timestamps unquoted.
func TestDecodeYAMLFromBootyctlGet(t *testing.T) {
	in := `apiVersion: storage.bluefin.io/v1alpha1
kind: ZFSReplicationPipeline
metadata:
    name: lab-node2
    namespace: booty-zfs
spec:
    source:
        dataset: tank/data
        nodeName: node1
    target:
        dataset: backup/tank-data
status:
    lastSyncTime: "2026-12-21T10:00:00Z"
    lastTransferBytes: 3.3816576e+07
    state: Idle
`
	var p zfsv1.ZFSReplicationPipeline
	if err := DecodeYAML([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	if p.Status.LastTransferBytes != 33816576 {
		t.Errorf("lastTransferBytes = %d, want 33816576", p.Status.LastTransferBytes)
	}
	want := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	if p.Status.LastSyncTime == nil || !p.Status.LastSyncTime.Time.Equal(want) {
		t.Errorf("lastSyncTime = %v, want %v", p.Status.LastSyncTime, want)
	}
	unquoted := strings.Replace(in, `"2026-12-21T10:00:00Z"`, "2026-12-21T10:00:00Z", 1)
	var q zfsv1.ZFSReplicationPipeline
	if err := DecodeYAML([]byte(unquoted), &q); err != nil {
		t.Fatalf("unquoted timestamp: %v", err)
	}
	if q.Status.LastSyncTime == nil || !q.Status.LastSyncTime.Time.Equal(want) {
		t.Errorf("unquoted lastSyncTime = %v, want %v", q.Status.LastSyncTime, want)
	}
}

func TestReadFixtureNamesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("spec:\n  bogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var p zfsv1.ZFSPool
	err := ReadFixture(path, &p)
	if err == nil || !strings.HasPrefix(err.Error(), path+": ") {
		t.Fatalf("ReadFixture = %v, want an error prefixed with the path", err)
	}
}
