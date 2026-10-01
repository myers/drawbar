package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogLine_RoundTrip(t *testing.T) {
	at := time.Date(2026, 9, 24, 17, 25, 34, 705025000, time.UTC)
	for _, tc := range []struct {
		step    int
		content string
	}{
		{0, "hello"},
		{3, "  indented, with  spaces "},
		{-1, "post output"},
		{2, ""},
		{1, "2026-09-24T17:25:34Z 7 looks like a tag"},
	} {
		line := FormatLogLine(at, tc.step, tc.content)
		gotAt, gotStep, gotContent, ok := ParseLogLine(line)
		require.True(t, ok, line)
		assert.True(t, at.Equal(gotAt), line)
		assert.Equal(t, tc.step, gotStep, line)
		assert.Equal(t, tc.content, gotContent, line)
	}
}

func TestLogLine_LocalTimeIsUTC(t *testing.T) {
	at := time.Date(2026, 9, 24, 13, 0, 0, 1, time.FixedZone("EDT", -4*3600))
	line := FormatLogLine(at, 0, "x")
	assert.Equal(t, "2026-09-24T17:00:00.000000001Z 0 x", line)
}

// A line the entrypoint didn't tag (an old entrypoint, a crash trace) is not
// taken apart.
func TestParseLogLine_Untagged(t *testing.T) {
	for _, line := range []string{
		"",
		"hello world",
		"panic: runtime error",
		"2026-09-24T17:25:34Z",
		"2026-09-24T17:25:34Z x content",
		"yesterday 1 content",
		"2026-09-24T17:25:34Z -2 content",
	} {
		_, _, _, ok := ParseLogLine(line)
		assert.False(t, ok, "%q", line)
	}
}
