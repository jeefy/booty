package exec

import (
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
)

// The agent type-asserts its runner to these (keys.go, replication.go,
// cmd/booty-zfs-agent), so SplitRunner must implement all of them.
var (
	_ Runner       = SplitRunner{}
	_ InputRunner  = SplitRunner{}
	_ ReaderRunner = SplitRunner{}
	_ Streamer     = SplitRunner{}
)

func TestSplitRunnerRoutesImageCommands(t *testing.T) {
	ctx := context.Background()
	host, local := NewFakeRunner(), NewFakeRunner()
	local.Set("/usr/sbin/smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A", []byte("local"), nil)
	local.Set("/usr/sbin/smartctl -t short /dev/disk/by-id/ata-DISK_A", nil, nil)
	host.Set("zpool list -jp", []byte("host"), nil)
	host.Set("zfs load-key -L prompt tank/secure", nil, nil)
	host.Set("zfs receive -u tank/copy", nil, nil)
	host.Set("zpool events -v -f", []byte("event\n"), nil)
	s := SplitRunner{Host: host, Local: local, Paths: map[string]string{"smartctl": "/usr/sbin/smartctl"}}

	if out, err := s.Run(ctx, "smartctl", "-j", "-a", "-n", "standby", "/dev/disk/by-id/ata-DISK_A"); err != nil || string(out) != "local" {
		t.Errorf("smartctl = %q, %v; want the image's smartctl", out, err)
	}
	if _, err := s.Run(ctx, "smartctl", "-t", "short", "/dev/disk/by-id/ata-DISK_A"); err != nil {
		t.Errorf("smartctl -t: %v", err)
	}
	if out, err := s.Run(ctx, "zpool", "list", "-jp"); err != nil || string(out) != "host" {
		t.Errorf("zpool = %q, %v; want the host's zpool", out, err)
	}
	if _, err := s.RunInput(ctx, []byte("key"), "zfs", "load-key", "-L", "prompt", "tank/secure"); err != nil || string(host.Inputs[1]) != "key" {
		t.Errorf("RunInput: %v, stdin %q", err, host.Inputs[1])
	}
	if _, err := s.RunReader(ctx, strings.NewReader("stream"), "zfs", "receive", "-u", "tank/copy"); err != nil || string(host.Inputs[2]) != "stream" {
		t.Errorf("RunReader: %v, stdin %q", err, host.Inputs[2])
	}
	rc, err := s.Stream(ctx, "zpool", "events", "-v", "-f")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "event\n" {
		t.Errorf("Stream = %q", b)
	}
	_ = rc.Close()

	// smartctl reaches the image's binary through stdin and streams too.
	local.Set("/usr/sbin/smartctl -j -i /dev/disk/by-id/ata-DISK_A", nil, nil)
	local.Set("/usr/sbin/smartctl -j -H /dev/disk/by-id/ata-DISK_A", nil, nil)
	local.Set("/usr/sbin/smartctl -j -c /dev/disk/by-id/ata-DISK_A", []byte("caps"), nil)
	if _, err := s.RunInput(ctx, []byte("in"), "smartctl", "-j", "-i", "/dev/disk/by-id/ata-DISK_A"); err != nil || string(local.Inputs[2]) != "in" {
		t.Errorf("smartctl RunInput: %v, stdin %q", err, local.Inputs[2])
	}
	if _, err := s.RunReader(ctx, strings.NewReader("reader"), "smartctl", "-j", "-H", "/dev/disk/by-id/ata-DISK_A"); err != nil || string(local.Inputs[3]) != "reader" {
		t.Errorf("smartctl RunReader: %v, stdin %q", err, local.Inputs[3])
	}
	rc, err = s.Stream(ctx, "smartctl", "-j", "-c", "/dev/disk/by-id/ata-DISK_A")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "caps" {
		t.Errorf("smartctl Stream = %q", b)
	}
	_ = rc.Close()

	wantLocal := []string{
		"/usr/sbin/smartctl -j -a -n standby /dev/disk/by-id/ata-DISK_A",
		"/usr/sbin/smartctl -t short /dev/disk/by-id/ata-DISK_A",
		"/usr/sbin/smartctl -j -i /dev/disk/by-id/ata-DISK_A",
		"/usr/sbin/smartctl -j -H /dev/disk/by-id/ata-DISK_A",
		"/usr/sbin/smartctl -j -c /dev/disk/by-id/ata-DISK_A",
	}
	if got := local.CallsSnapshot(); !reflect.DeepEqual(got, wantLocal) {
		t.Errorf("image calls = %q, want %q", got, wantLocal)
	}
	for _, c := range host.CallsSnapshot() {
		if strings.HasPrefix(c, "smartctl") {
			t.Errorf("host ran %q", c)
		}
	}
}

// runOnly is a Runner with no stdin or streaming support.
type runOnly struct{}

func (runOnly) Run(context.Context, string, ...string) ([]byte, error) { return nil, nil }

// hostOnly and localOnly are runOnly under names that show in the refusal,
// so it tells which runner a command was routed to.
type hostOnly struct{ runOnly }
type localOnly struct{ runOnly }

func TestSplitRunnerRefusesWhatTheRunnerCannotDo(t *testing.T) {
	ctx := context.Background()
	s := SplitRunner{Host: hostOnly{}, Local: localOnly{}, Paths: map[string]string{"smartctl": "/usr/sbin/smartctl"}}
	for _, tc := range []struct {
		name   string
		args   []string
		runner string
	}{
		{"smartctl", []string{"-j", "-c", "/dev/sda"}, "exec.localOnly"},
		{"zpool", []string{"events", "-v", "-f"}, "exec.hostOnly"},
	} {
		want := tc.name + ": runner " + tc.runner + " cannot "
		if _, err := s.RunInput(ctx, []byte("k"), tc.name, tc.args...); err == nil || !strings.Contains(err.Error(), want+"pass stdin") {
			t.Errorf("%s RunInput = %v, want %q", tc.name, err, want+"pass stdin")
		}
		if _, err := s.RunReader(ctx, strings.NewReader("s"), tc.name, tc.args...); err == nil || !strings.Contains(err.Error(), want+"pass stdin") {
			t.Errorf("%s RunReader = %v, want %q", tc.name, err, want+"pass stdin")
		}
		if _, err := s.Stream(ctx, tc.name, tc.args...); err == nil || !strings.Contains(err.Error(), want+"stream") {
			t.Errorf("%s Stream = %v, want %q", tc.name, err, want+"stream")
		}
	}
}
