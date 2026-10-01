package types

import (
	"strconv"
	"strings"
	"time"
)

// The entrypoint tags each line a job prints (and each message it prints
// itself) with the time the line was produced and the forge step it belongs
// to, as "<RFC 3339 UTC time> <step> <line>"; step is a Report index, -1 for
// none (#24). The controller reads the runner container's log long after the
// lines were written, in bursts, and apart from state.jsonl, so neither its
// clock nor the order it reads the two streams in can place a line.
//
// A step can't forge a tag: the entrypoint relays everything the step writes
// and tags every line, so a tag in the step's own output is part of the line.

// FormatLogLine renders one tagged log line, without its newline.
func FormatLogLine(at time.Time, step int, content string) string {
	return at.UTC().Format(time.RFC3339Nano) + " " + strconv.Itoa(step) + " " + content
}

// ParseLogLine takes a line written by FormatLogLine apart. ok is false for a
// line that isn't tagged.
func ParseLogLine(line string) (at time.Time, step int, content string, ok bool) {
	ts, rest, found := strings.Cut(line, " ")
	if !found {
		return time.Time{}, 0, "", false
	}
	num, content, found := strings.Cut(rest, " ")
	if !found {
		return time.Time{}, 0, "", false
	}
	step, err := strconv.Atoi(num)
	if err != nil || step < -1 {
		return time.Time{}, 0, "", false
	}
	at, err = time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, 0, "", false
	}
	return at, step, content, true
}
