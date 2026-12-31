package exec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"
)

func TestParseZpoolEvents(t *testing.T) {
	var evs []ZEvent
	if err := ParseZpoolEvents(bytes.NewReader(fixture(t, "zpool_events.txt")), func(e ZEvent) error {
		evs = append(evs, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var classes []string
	byClass := map[string]ZEvent{}
	for _, e := range evs {
		classes = append(classes, e.Class)
		byClass[e.Class] = e
	}
	want := []string{"sysevent.fs.zfs.pool_create", "sysevent.fs.zfs.history_event", "sysevent.fs.zfs.scrub_start", "ereport.fs.zfs.checksum", "sysevent.fs.zfs.scrub_finish", "resource.fs.zfs.statechange", "sysevent.fs.zfs.vdev_online"}
	if len(classes) != len(want) {
		t.Fatalf("classes = %v", classes)
	}
	ck := byClass["ereport.fs.zfs.checksum"]
	if ck.Pool != "bootyev" || ck.VdevPath != "/tmp/opencode/zfx2/e0" || ck.EID != 0x16f {
		t.Errorf("checksum = %+v", ck)
	}
	if ck.Time.Unix() != 0x6b0f6393 {
		t.Errorf("checksum time = %v", ck.Time)
	}
	// The nested detector nvlist must not overwrite the top-level pool.
	if ck.Fields["scheme"] != "" {
		t.Errorf("nested nvlist leaked: %v", ck.Fields["scheme"])
	}
	sc := byClass["resource.fs.zfs.statechange"]
	if sc.VdevState != "OFFLINE" || sc.VdevLastState != "ONLINE" {
		t.Errorf("statechange = %+v", sc)
	}
}

func TestParseZpoolEventsStopsOnError(t *testing.T) {
	boom := errors.New("boom")
	n := 0
	err := ParseZpoolEvents(bytes.NewReader(fixture(t, "zpool_events.txt")), func(ZEvent) error {
		n++
		return boom
	})
	if !errors.Is(err, boom) || n != 1 {
		t.Errorf("err=%v n=%d", err, n)
	}
}

func TestFollowZpoolEventsFake(t *testing.T) {
	f := NewFakeRunner()
	f.Set("zpool events -v -f", fixture(t, "zpool_events.txt"), nil)
	n := 0
	err := FollowZpoolEvents(context.Background(), f, func(ZEvent) error { n++; return nil })
	if err == nil || n != 7 {
		t.Errorf("err=%v n=%d (a stream that ends is an error)", err, n)
	}
}

func TestParseARCStats(t *testing.T) {
	s, err := ParseARCStats(fixture(t, "arcstats"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"size", "c", "c_min", "c_max", "hits", "misses", "l2_hits", "l2_misses", "l2_size"} {
		if _, ok := s[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	if s["c_max"] < s["c_min"] {
		t.Errorf("c_max %d < c_min %d", s["c_max"], s["c_min"])
	}
	if _, err := ParseARCStats([]byte("x\ny\n")); err == nil {
		t.Error("empty arcstats parsed")
	}
}

func TestHostRunnerChrootCommand(t *testing.T) {
	got := HostRunner{Chroot: "/proc/1/root"}.Command("zpool", "list")
	want := []string{"/usr/bin/env", "-i", chrootPATH, "LC_ALL=C", "zpool", "list"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %v", got)
	}
}

// TestHostRunnerChrootEntersHostMountNamespace checks that with Chroot and
// Nsenter set the command runs through the host's nsenter, found via the
// chroot PATH, so zfs sees and makes mounts in the host mount namespace
// (Z11).
func TestHostRunnerChrootEntersHostMountNamespace(t *testing.T) {
	got := HostRunner{Chroot: "/proc/1/root", Nsenter: true}.Command("zfs", "mount", "tank/secure")
	want := []string{"/usr/bin/env", "-i", chrootPATH, "LC_ALL=C", "nsenter", "-t", "1", "-m", "--", "zfs", "mount", "tank/secure"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
	got = HostRunner{Chroot: "/proc/1/root", Nsenter: true, NsenterPath: "/usr/bin/nsenter"}.Command("zpool", "list")
	want = []string{"/usr/bin/env", "-i", chrootPATH, "LC_ALL=C", "/usr/bin/nsenter", "-t", "1", "-m", "--", "zpool", "list"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv with NsenterPath = %v, want %v", got, want)
	}
}

func TestHostRunnerStream(t *testing.T) {
	rc, err := HostRunner{}.Stream(context.Background(), "printf", "a\nb\n")
	if err != nil {
		t.Skip(err)
	}
	b, _ := io.ReadAll(rc)
	if err := rc.Close(); err != nil || string(b) != "a\nb\n" {
		t.Errorf("out=%q err=%v", b, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rc, err = HostRunner{}.Stream(ctx, "sleep", "5")
	if err != nil {
		t.Skip(err)
	}
	_, _ = io.ReadAll(rc)
	if err := rc.Close(); err == nil {
		t.Error("killed stream closed without error")
	}
}
