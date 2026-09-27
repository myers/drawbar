package reporter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maskSecret has characters every encoding changes: a quote, a backslash,
// HTML specials, a space, URL specials, and bytes whose base64 differs
// between the standard and URL alphabets.
const maskSecret = `s3cr"et\ <p&q>/?=+ ~~~>>>`

// maskPEM is a multi-line secret.
const maskPEM = "-----BEGIN TEST KEY-----\nMIIBvQIBADANBgkqhkiG9w0B\nAQEFAASCAacwggGjAgEAAoGB\n-----END TEST KEY-----\n"

func TestMaskEncodedForms(t *testing.T) {
	require.NotEqual(t, base64.StdEncoding.EncodeToString([]byte(maskSecret)),
		base64.URLEncoding.EncodeToString([]byte(maskSecret)), "test secret should exercise both alphabets")
	jsonHTML, _ := json.Marshal(maskSecret)

	tests := []struct {
		name string
		line string
		want string
	}{
		{"raw", "x " + maskSecret + " y", "x *** y"},
		{"raw twice", maskSecret + maskSecret, "***"},
		{"base64 std", "b64=" + base64.StdEncoding.EncodeToString([]byte(maskSecret)), "b64=***"},
		{"base64 raw std", base64.RawStdEncoding.EncodeToString([]byte(maskSecret)), "***"},
		{"base64 url", base64.URLEncoding.EncodeToString([]byte(maskSecret)), "***"},
		{"url query escape", "?p=" + url.QueryEscape(maskSecret) + "&x", "?p=***&x"},
		{"url path escape", "/a/" + url.PathEscape(maskSecret) + "/b", "/a/***/b"},
		// encodeURIComponent(`s3cr"et\ <p&q>/?=+ ~~~>>>`)
		{"js encodeURIComponent", "u=s3cr%22et%5C%20%3Cp%26q%3E%2F%3F%3D%2B%20~~~%3E%3E%3E", "u=***"},
		// urllib.parse.quote(...) keeps /
		{"python quote", "s3cr%22et%5C%20%3Cp%26q%3E/%3F%3D%2B%20~~~%3E%3E%3E", "***"},
		// urllib.parse.quote_plus(...)
		{"python quote_plus", "s3cr%22et%5C+%3Cp%26q%3E%2F%3F%3D%2B+~~~%3E%3E%3E", "***"},
		{"json escaped (html)", `{"k":` + string(jsonHTML) + `}`, `{"k":"***"}`},
		{"json escaped (no html)", `{"k":"` + jsonEscape(maskSecret, false) + `"}`, `{"k":"***"}`},
		{"unrelated text untouched", "nothing to see here", "nothing to see here"},
	}
	m := newLogMasker([]string{maskSecret})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, m.mask(tt.line))
		})
	}
}

// A secret inside a longer base64 stream (a base64'd config file) encodes
// differently at each of the three byte alignments; each must be caught.
// Only the characters that mix in the surrounding bytes may survive.
func TestMaskBase64InsideLongerStream(t *testing.T) {
	m := newLogMasker([]string{maskSecret})
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		for pre := 0; pre < 3; pre++ {
			for post := 0; post < 3; post++ {
				t.Run(fmt.Sprintf("%p/pre%d/post%d", enc, pre, post), func(t *testing.T) {
					plain := `{"auths":{"r":{"auth":"` + strings.Repeat("P", pre) + maskSecret + strings.Repeat("Q", post) + `"}}}`
					encoded := enc.EncodeToString([]byte(plain))
					out := m.mask(encoded)
					require.Contains(t, out, "***")
					// The secret is 25 bytes, about 33 base64 characters; at
					// most two edge characters of it may be left.
					masked := len(encoded) - (len(out) - len("***"))
					assert.GreaterOrEqual(t, masked, len(maskSecret)*4/3-2, "out=%q", out)
				})
			}
		}
	}
}

func TestMaskMultiLineSecret(t *testing.T) {
	m := newLogMasker([]string{maskPEM})
	tests := []struct {
		name string
		line string
		want string
	}{
		{"first line", "-----BEGIN TEST KEY-----", "***"},
		{"middle line", "MIIBvQIBADANBgkqhkiG9w0B", "***"},
		{"indented line", "    AQEFAASCAacwggGjAgEAAoGB", "    ***"},
		{"line in a prefix", "key: MIIBvQIBADANBgkqhkiG9w0B", "key: ***"},
		{"whole value json-escaped", `"` + jsonEscape(maskPEM, false) + `"`, `"***"`},
		{"whole value base64", base64.StdEncoding.EncodeToString([]byte(maskPEM)), "***"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, m.mask(tt.line))
		})
	}

	crlf := newLogMasker([]string{"first-line-abc\r\nsecond-line-def"})
	assert.Equal(t, "***", crlf.mask("first-line-abc"))
	assert.Equal(t, "***", crlf.mask("second-line-def"))
}

// The controller gets a job's output one line per log row, so a multi-line
// secret is always split across rows. Each row must come out masked.
func TestReporter_MasksSecretSplitAcrossRows(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	rep.SetSecrets([]string{maskPEM})
	rep.StartStep(0)
	for _, line := range strings.Split(maskPEM, "\n") {
		rep.AddLog(line)
	}
	require.NoError(t, rep.Flush(context.Background()))
	calls := mc.getLogCalls()
	require.Len(t, calls, 1)
	for _, row := range calls[0].Rows {
		assert.Contains(t, []string{"***", ""}, row.Content)
	}
}

func TestMaskOverlappingSecrets(t *testing.T) {
	tests := []struct {
		name    string
		secrets []string
		line    string
		want    string
	}{
		// Leftmost-first replacement would hide "abcdefgh" and leave "ijkl".
		{"overlap", []string{"abcdefgh", "efghijkl"}, "[abcdefghijkl]", "[***]"},
		// First-listed-wins would hide "token" and leave "-extended".
		{"prefix", []string{"token", "token-extended"}, "token-extended", "***"},
		{"inside", []string{"inner", "outer-inner-outer"}, "outer-inner-outer", "***"},
		{"adjacent", []string{"aaaa", "bbbb"}, "aaaabbbb", "***"},
		{"separate", []string{"aaaa", "bbbb"}, "aaaa bbbb", "*** ***"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, newLogMasker(tt.secrets).mask(tt.line))
		})
	}
}

func TestMaskShortAndBlankValues(t *testing.T) {
	m := newLogMasker([]string{"abc", "yes", "  ", "", "\n\n", "longer-value"})
	assert.Equal(t, 2, m.skipped, "abc and yes are counted; blank values are ignored")
	assert.Equal(t, "abc yes ***", m.mask("abc yes longer-value"))

	// A short line of a multi-line value is not masked on its own; the
	// longer ones are.
	m = newLogMasker([]string{"ok\nthe-long-line"})
	assert.Equal(t, "ok ***", m.mask("ok the-long-line"))
}

func TestReporter_AddMaskMasksEncodedForms(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	rep.StartStep(0)
	rep.AddMask("dynamic-secret-value")
	rep.AddMask("dynamic-secret-value") // repeated add-mask is harmless
	rep.AddMask("no")                   // too short, ignored
	rep.AddLog("raw dynamic-secret-value")
	rep.AddLog("b64 " + base64.StdEncoding.EncodeToString([]byte("dynamic-secret-value")))
	rep.AddLog("no change")
	require.NoError(t, rep.Flush(context.Background()))
	rows := mc.getLogCalls()[0].Rows
	assert.Equal(t, "raw ***", rows[0].Content)
	assert.Equal(t, "b64 ***", rows[1].Content)
	assert.Equal(t, "no change", rows[2].Content)
}

// ::add-mask:: values are the job's to choose; past maxMaskPatternBytes the
// reporter refuses more, says so once in the job log, and keeps masking what
// it already has.
func TestReporter_AddMaskLimit(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	rep.SetSecrets([]string{"forge-secret-value"})
	rep.StartStep(0)
	rep.AddMask("first-dynamic-value")
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 20; i++ {
		buf := make([]byte, 64<<10)
		rng.Read(buf)
		rep.AddMask(base64.StdEncoding.EncodeToString(buf))
	}
	rep.AddLog("forge-secret-value first-dynamic-value")
	require.NoError(t, rep.Flush(context.Background()))
	rows := mc.getLogCalls()[0].Rows
	require.Len(t, rows, 2, "one limit notice, then the log line")
	assert.Contains(t, rows[0].Content, "limit reached")
	assert.Equal(t, "*** ***", rows[1].Content)
}

func TestReporter_Mask(t *testing.T) {
	rep := New(newMockClient(), 1, 1, time.Hour)
	assert.Equal(t, "plain", rep.Mask("plain"), "no masker yet")
	rep.SetSecrets([]string{maskPEM})
	assert.Equal(t, "pod failed: init exited 1\nlast log lines:\n  ***\n  ***",
		rep.Mask("pod failed: init exited 1\nlast log lines:\n  MIIBvQIBADANBgkqhkiG9w0B\n  AQEFAASCAacwggGjAgEAAoGB"))
}

// The automaton must hide exactly the union of every occurrence of every
// pattern. Check it against a brute-force search on random input over a
// small alphabet, where overlaps are common.
func TestACMatcherMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(14))
	randStr := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "abc"[rng.Intn(3)]
		}
		return string(b)
	}
	for iter := 0; iter < 2000; iter++ {
		var pats []string
		for i := 0; i < 1+rng.Intn(5); i++ {
			pats = append(pats, randStr(1+rng.Intn(5)))
		}
		text := randStr(rng.Intn(40))

		covered := make([]bool, len(text))
		for _, p := range pats {
			for i := 0; i+len(p) <= len(text); i++ {
				if text[i:i+len(p)] == p {
					for j := i; j < i+len(p); j++ {
						covered[j] = true
					}
				}
			}
		}
		var want strings.Builder
		for i := 0; i < len(text); i++ {
			if !covered[i] {
				want.WriteByte(text[i])
				continue
			}
			// A run of covered bytes becomes one ***. Brute force merges
			// adjacent matches too, as the matcher does.
			if i == 0 || !covered[i-1] {
				want.WriteString(maskText)
			}
		}
		got := newACMatcher(pats).mask(text)
		require.Equal(t, want.String(), got, "patterns=%q text=%q", pats, text)
	}
}

// BenchmarkMask: 50 secrets (each expanded to its encoded forms) against a
// typical build-log line, and against a line with a hit.
func BenchmarkMask(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	var secrets []string
	for i := 0; i < 50; i++ {
		buf := make([]byte, 32)
		rng.Read(buf)
		secrets = append(secrets, base64.RawURLEncoding.EncodeToString(buf))
	}
	secrets = append(secrets, maskPEM)
	m := newLogMasker(secrets)
	m.mask("") // build the matcher
	b.Logf("patterns=%d nodes=%d", len(m.patterns), len(m.ac.nodes))

	miss := "   Compiling serde_json v1.0.128 (/root/.cargo/registry/src/index.crates.io-6f17d22bba15001f/serde_json-1.0.128) " + strings.Repeat("x", 100)
	hit := miss + secrets[25]
	for _, bc := range []struct{ name, line string }{{"miss", miss}, {"hit", hit}} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(bc.line)))
			for i := 0; i < b.N; i++ {
				m.mask(bc.line)
			}
		})
	}
	b.Run("build", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			newLogMasker(secrets).mask("")
		}
	})
}
