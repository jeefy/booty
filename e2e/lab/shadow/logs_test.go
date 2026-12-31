package shadow

import (
	"slices"
	"testing"
)

// Lines as Booty's slog text handler writes them (captured from v1.1.0 and
// #104 on a synthetic data dir).
const v110Log = `time=2026-12-21T18:21:22.767-06:00 level=INFO msg="Starting Booty!" version=v1.1.0
time=2026-12-21T18:21:22.768-06:00 level=WARN msg="Hardware map contains an unparseable MAC key; keeping as-is" key=hosts
time=2026-12-21T18:21:22.771-06:00 level=ERROR msg="Could not determine remote Flatcar version, skipping update" error="Get \"http://127.0.0.1:9/stable/amd64/current/version.txt\": dial tcp 127.0.0.1:9: connect: connection refused"
time=2026-12-21T18:21:22.771-06:00 level=ERROR msg="Could not determine remote Bluefin version, skipping update" error="http://127.0.0.1:9/repos/projectbluefin/server/releases?per_page=20: connection refused"
`

const prLog = `time=2026-12-21T18:21:23.072-06:00 level=INFO msg="Starting Booty!" version=v1.1.0-170-ged5a92e
time=2026-12-21T18:21:23.073-06:00 level=WARN msg="Hardware map contains an unparseable MAC key; keeping as-is" key=hosts
time=2026-12-21T18:21:23.074-06:00 level=WARN msg="!!! API AUTHENTICATION IS DISABLED (--auth=none) !!! Anyone who can reach the HTTP port can change hosts." explicit=false
time=2026-12-21T18:21:23.075-06:00 level=ERROR msg="Could not determine remote Flatcar version, skipping update" error="connection refused"
time=2026-12-21T18:21:23.075-06:00 level=ERROR msg="Could not determine remote Bluefin version, skipping update" error="connection refused"
time=2026-12-21T18:21:24.000-06:00 level=WARN msg=Unexpected key=a
time=2026-12-21T18:21:24.001-06:00 level=WARN msg=Unexpected key=b
time=2026-12-21T18:21:24.002-06:00 level=ERROR msg="Hardware map contains an unparseable MAC key; keeping as-is"
not a log line
time=2026-12-21T18:21:24.003-06:00 level=WARN msg="unterminated
`

func TestParseLog(t *testing.T) {
	got := ParseLog([]byte(v110Log))
	want := []LogRecord{
		{"WARN", "Hardware map contains an unparseable MAC key; keeping as-is"},
		{"ERROR", "Could not determine remote Flatcar version, skipping update"},
		{"ERROR", "Could not determine remote Bluefin version, skipping update"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseLog =\n%q\nwant\n%q", got, want)
	}
}

func TestUnexpectedLogs(t *testing.T) {
	a := &Allow{Logs: []AllowLog{{Msg: `^!!! API AUTHENTICATION IS DISABLED \(--auth=none\) !!!`, Reason: "r"}}}
	if err := a.compile(); err != nil {
		t.Fatal(err)
	}
	got := a.UnexpectedLogs(ParseLog([]byte(prLog)), ParseLog([]byte(v110Log)))
	// Same msg at another level is new; repeats are reported once.
	want := []LogRecord{
		{"WARN", "Unexpected"},
		{"ERROR", "Hardware map contains an unparseable MAC key; keeping as-is"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("UnexpectedLogs =\n%q\nwant\n%q", got, want)
	}
}
