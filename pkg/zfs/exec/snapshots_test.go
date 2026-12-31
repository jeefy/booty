package exec

import (
	"testing"
	"time"
)

func TestParseSnapshots(t *testing.T) {
	in := "tank/a@autosnap_2026-12-01_10:00:00_hourly\t123\t1796119200\tns/p\ntank/a@manual\t456\t1796119300\t-\n"
	s, err := ParseSnapshots([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 2 || s[0].Dataset() != "tank/a" || s[0].Short() != "autosnap_2026-12-01_10:00:00_hourly" || s[0].Prop != "ns/p" || s[1].Prop != "-" {
		t.Fatalf("%+v", s)
	}
	if !s[0].Creation.Equal(time.Unix(1796119200, 0)) {
		t.Errorf("creation %v", s[0].Creation)
	}
	if _, err := ParseSnapshots([]byte("bad line")); err == nil {
		t.Error("malformed accepted")
	}
}

func TestParseDiff(t *testing.T) {
	in := "1796119200.123456789\tM\t/\t/tank/a\n1796119201.5\t+\tF\t/tank/a/new\n1796119202.0\tR\tF\t/tank/a/x\t/tank/a/y\n"
	d, err := ParseDiff([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(d) != 3 || d[1].Change != "+" || d[1].Type != "F" || d[2].NewPath != "/tank/a/y" {
		t.Fatalf("%+v", d)
	}
	if d, _ := ParseDiff(nil); len(d) != 0 {
		t.Error("empty")
	}
}
