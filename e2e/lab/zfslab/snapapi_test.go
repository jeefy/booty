package zfslab

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

// asCLI renders an agent JSON answer the way bootyctl prints it
// (jsonToYAML, cmd/bootyctl/zfs.go:430-437) and decodes it with DecodeYAML.
func asCLI(t *testing.T, agentJSON string, v any) {
	t.Helper()
	var doc any
	if err := json.Unmarshal([]byte(agentJSON), &doc); err != nil {
		t.Fatal(err)
	}
	y, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := DecodeYAML(y, v); err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
}

func TestSnapshotList(t *testing.T) {
	var l SnapshotList
	asCLI(t, `{"dataset":"tank/data","snapshots":[
		{"name":"lab-p5-a","guid":"18446744073709551615","creation":"2026-12-21T10:00:00Z"},
		{"name":"lab-p5-b","guid":"42","creation":"2026-12-21T10:01:00Z"}]}`, &l)
	if l.Dataset != "tank/data" || len(l.Snapshots) != 2 {
		t.Fatalf("list = %+v", l)
	}
	if want := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC); !l.Snapshots[0].Creation.Equal(want) {
		t.Errorf("creation = %v, want %v", l.Snapshots[0].Creation, want)
	}
	want := []string{"lab-p5-a 18446744073709551615", "lab-p5-b 42"}
	if got := l.Keys(); !slices.Equal(got, want) {
		t.Errorf("Keys() = %q, want %q", got, want)
	}
	host := []zexec.Snapshot{{Name: "tank/data@lab-p5-a", GUID: "18446744073709551615"}, {Name: "tank/data@lab-p5-b", GUID: "42"}}
	if got := SnapshotKeys(host); !slices.Equal(got, want) {
		t.Errorf("SnapshotKeys() = %q, want %q", got, want)
	}

	var empty SnapshotList
	asCLI(t, `{"dataset":"tank/data","snapshots":[]}`, &empty)
	if got := empty.Keys(); len(got) != 0 || len(SnapshotKeys(nil)) != 0 {
		t.Errorf("Keys() of no snapshots = %q", got)
	}
}

func TestListingSummary(t *testing.T) {
	var l Listing
	asCLI(t, `{"path":"/p5","truncated":false,"entries":[
		{"name":"hello.txt","type":"file","size":4,"mode":"-rw-r--r--","modTime":"2026-12-21T10:00:00Z"},
		{"name":"big.bin","type":"file","size":83886080,"mode":"-rw-r--r--","modTime":"2026-12-21T10:00:00Z"},
		{"name":"sub","type":"dir","size":2,"mode":"drwxr-xr-x","modTime":"2026-12-21T10:00:00Z"},
		{"name":"link","type":"symlink","size":9,"mode":"Lrwxrwxrwx","modTime":"2026-12-21T10:00:00Z","target":"hello.txt"}]}`, &l)
	if l.Path != "/p5" || l.Truncated {
		t.Errorf("path %q truncated %t", l.Path, l.Truncated)
	}
	want := map[string]string{"hello.txt": "file 4", "big.bin": "file 83886080", "sub": "dir", "link": "symlink"}
	if got := l.Summary(); !maps.Equal(got, want) {
		t.Errorf("Summary() = %v, want %v", got, want)
	}
	if l.Entries[3].Target != "hello.txt" {
		t.Errorf("symlink target = %q", l.Entries[3].Target)
	}
}

func TestDiffChanges(t *testing.T) {
	var d Diff
	asCLI(t, `{"dataset":"tank/data","from":"lab-p5-a","to":"","truncated":false,"entries":[
		{"time":1766311200.123456789,"change":"M","type":"/","path":"/var/mnt/tank/data"},
		{"time":1766311200.5,"change":"M","type":"/","path":"/var/mnt/tank/data/p5"},
		{"time":1766311200.5,"change":"M","type":"F","path":"/var/mnt/tank/data/p5/hello.txt"},
		{"time":1766311200.5,"change":"-","type":"F","path":"/var/mnt/tank/data/p5/removed.txt"},
		{"time":1766311200.5,"change":"+","type":"F","path":"/var/mnt/tank/data/p5/new.txt"},
		{"time":1766311200.5,"change":"R","type":"F","path":"/var/mnt/tank/data/p5/old","newPath":"/var/mnt/tank/data/p5/sub/new"},
		{"time":1766311200.5,"change":"+","type":"F","path":"/var/mnt/tank/data2/x"}]}`, &d)
	if d.Dataset != "tank/data" || d.From != "lab-p5-a" || d.To != "" || d.Truncated || len(d.Entries) != 7 {
		t.Fatalf("diff = %+v", d)
	}
	if d.Entries[0].Time < 1766311200 {
		t.Errorf("time = %v", d.Entries[0].Time)
	}
	want := map[string]string{
		".":              "M/",
		"p5":             "M/",
		"p5/hello.txt":   "MF",
		"p5/removed.txt": "-F",
		"p5/new.txt":     "+F",
		"p5/old":         "RF -> p5/sub/new",
		// A sibling dataset whose mountpoint shares the prefix stays absolute.
		"/var/mnt/tank/data2/x": "+F",
	}
	for _, mp := range []string{"/var/mnt/tank/data", "/var/mnt/tank/data/"} {
		if got := d.Changes(mp); !maps.Equal(got, want) {
			t.Errorf("Changes(%q) = %v, want %v", mp, got, want)
		}
	}
}
