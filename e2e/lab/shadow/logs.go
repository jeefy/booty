package shadow

import (
	"bufio"
	"bytes"
	"slices"
	"strconv"
	"strings"
)

// LogRecord is the level and message of one slog record.
type LogRecord struct {
	Level string
	Msg   string
}

// ParseLog returns the WARN and ERROR records of slog text-handler output,
// in order. Other lines are ignored.
func ParseLog(data []byte) []LogRecord {
	var out []LogRecord
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		level, msg, ok := parseLogLine(sc.Text())
		if ok && (level == "WARN" || level == "ERROR") {
			out = append(out, LogRecord{level, msg})
		}
	}
	return out
}

// parseLogLine reads the level and msg attributes of a line such as
// `time=… level=WARN msg="a b" key=v`. Values are bare or Go-quoted.
func parseLogLine(line string) (level, msg string, ok bool) {
	var haveLevel, haveMsg bool
	for line != "" && (!haveLevel || !haveMsg) {
		key, rest, found := strings.Cut(line, "=")
		if !found || strings.ContainsAny(key, " \"") {
			return "", "", false
		}
		var val string
		if strings.HasPrefix(rest, `"`) {
			q, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return "", "", false
			}
			if val, err = strconv.Unquote(q); err != nil {
				return "", "", false
			}
			line = strings.TrimPrefix(rest[len(q):], " ")
		} else {
			val, line, _ = strings.Cut(rest, " ")
		}
		switch key {
		case "level":
			level, haveLevel = val, true
		case "msg":
			msg, haveMsg = val, true
		}
	}
	return level, msg, haveLevel && haveMsg
}

// UnexpectedLogs returns the WARN and ERROR records of the #104 run that
// the v1.1.0 run on the same data did not log (same level and msg) and no
// logs entry allows, each once, in first-seen order.
func (a *Allow) UnexpectedLogs(pr, base []LogRecord) []LogRecord {
	var out []LogRecord
	for _, r := range pr {
		if slices.Contains(base, r) || slices.Contains(out, r) || a.logAllowed(r.Msg) {
			continue
		}
		out = append(out, r)
	}
	return out
}
