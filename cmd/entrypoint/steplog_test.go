package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type taggedLine struct {
	at      time.Time
	step    int
	content string
}

// parseTagged takes the entrypoint's log apart; every line must be tagged.
func parseTagged(t *testing.T, log string) []taggedLine {
	t.Helper()
	var lines []taggedLine
	for _, l := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
		at, step, content, ok := types.ParseLogLine(l)
		require.True(t, ok, "untagged line %q", l)
		lines = append(lines, taggedLine{at, step, content})
	}
	return lines
}

func parseEvents(t *testing.T, state string) []types.StateEvent {
	t.Helper()
	var events []types.StateEvent
	for _, l := range strings.Split(strings.TrimSpace(state), "\n") {
		var ev types.StateEvent
		require.NoError(t, json.Unmarshal([]byte(l), &ev))
		events = append(events, ev)
	}
	return events
}

// Every line a step prints reaches the log tagged with the forge step it
// belongs to and a time between that spec's start and end events, whatever
// the spec's kind: a plain step, a composite's parts, a post spec (#24).
func TestStepLog_LinesTaggedWithStepAndTime(t *testing.T) {
	idx := func(i int) *int { return &i }
	script := func(n string) string { return "echo " + n + "-first; sleep 0.05; echo " + n + "-second >&2" }
	m := types.Manifest{Steps: []types.ManifestStep{
		{ID: "a", Name: "a", Command: script("a"), Report: idx(0)},
		{ID: "b", Name: "b part", Command: script("b1"), Report: idx(1), Partial: true, Group: "b"},
		{ID: "b-1", Name: "b part", Command: script("b2"), Report: idx(1), Group: "b"},
		{ID: "c", Name: "c", Command: script("c") + "; exit 3", Report: idx(2)},
		{ID: "d-post", Name: "post", Command: script("d"), Report: idx(-1), If: "always()"},
	}}
	_, log, state, ok := runExprManifest(t, m, nil)
	require.False(t, ok)

	events := parseEvents(t, state)
	type span struct{ start, end time.Time }
	spans := map[string]span{} // manifest step name -> its span
	var open time.Time
	for _, ev := range events {
		at, err := time.Parse(time.RFC3339Nano, ev.Time)
		require.NoError(t, err)
		switch ev.Event {
		case "start":
			open = at
		case "end":
			spans[m.Steps[ev.Step].Command] = span{open, at}
		}
	}

	lines := parseTagged(t, log)
	byContent := map[string]taggedLine{}
	for _, l := range lines {
		byContent[l.content] = l
	}
	for i, s := range m.Steps {
		n := strings.TrimSuffix(strings.Fields(s.Command)[1], "-first;")
		sp := spans[s.Command]
		for _, marker := range []string{n + "-first", n + "-second"} {
			l, found := byContent[marker]
			require.True(t, found, "marker %s missing from %q", marker, log)
			assert.Equal(t, *s.Report, l.step, "marker %s (spec %d)", marker, i)
			assert.False(t, l.at.Before(sp.start) || l.at.After(sp.end),
				"marker %s at %s outside its spec's [%s, %s]", marker, l.at, sp.start, sp.end)
		}
	}
	// The entrypoint's own message about step c is c's.
	var found bool
	for _, l := range lines {
		if strings.Contains(l.content, "failed with exit code 3") {
			found = true
			assert.Equal(t, 2, l.step)
		}
	}
	assert.True(t, found, "failure message in %q", log)
	// Lines are in the order they were produced.
	for i := 1; i < len(lines); i++ {
		assert.False(t, lines[i].at.Before(lines[i-1].at), "line %d %q before line %d", i, lines[i].content, i-1)
	}
}

// A step that leaves a background process holding its output doesn't hold
// up the job: its later lines are tagged with the step running when they
// appear.
func TestStepLog_BackgroundOutputDoesNotBlock(t *testing.T) {
	orig := drainGrace
	drainGrace = 50 * time.Millisecond
	t.Cleanup(func() { drainGrace = orig })

	idx := func(i int) *int { return &i }
	m := types.Manifest{Steps: []types.ManifestStep{
		{ID: "a", Name: "a", Command: "echo a-first; (sleep 0.4; echo a-late) &", Report: idx(0)},
		{ID: "b", Name: "b", Command: "echo b-first; sleep 0.8; echo b-second", Report: idx(1)},
	}}
	start := time.Now()
	_, log, _, ok := runExprManifest(t, m, nil)
	require.True(t, ok)
	assert.Less(t, time.Since(start), 3*time.Second)

	steps := map[string]int{}
	for _, l := range parseTagged(t, log) {
		steps[l.content] = l.step
	}
	assert.Equal(t, map[string]int{"a-first": 0, "a-late": 1, "b-first": 1, "b-second": 1}, steps)
}

func TestStepLog_Relay(t *testing.T) {
	var out bytes.Buffer
	l := newStepLog(&out)
	l.setStep(4)
	long := strings.Repeat("x", maxLogLine+10)
	l.relay(strings.NewReader("one\r\n\ntwo\n" + long + "\npartial"))

	lines := parseTagged(t, out.String())
	var got []string
	for _, tl := range lines {
		assert.Equal(t, 4, tl.step)
		got = append(got, tl.content)
	}
	assert.Equal(t, []string{"one\r", "", "two", strings.Repeat("x", maxLogLine), "xxxxxxxxxx", "partial"}, got)
}

// The entrypoint's own messages are tagged too, one line each.
func TestStepLog_Writer(t *testing.T) {
	var out bytes.Buffer
	l := newStepLog(&out)
	l.setStep(1)
	_, err := l.Write([]byte("first\nsecond\n"))
	require.NoError(t, err)
	l.setStep(-1)
	_, err = l.Write([]byte("third"))
	require.NoError(t, err)

	lines := parseTagged(t, out.String())
	require.Len(t, lines, 3)
	assert.Equal(t, []any{1, "first", 1, "second", -1, "third"},
		[]any{lines[0].step, lines[0].content, lines[1].step, lines[1].content, lines[2].step, lines[2].content})
}
