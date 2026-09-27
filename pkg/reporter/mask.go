package reporter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// minMaskLen is the shortest string the masker hides. Shorter values ("yes",
// "1", "on") turn up everywhere in ordinary output, and masking them would
// make logs unreadable without protecting anything.
const minMaskLen = 4

// maxMaskPatternBytes bounds the total size of the masked forms. A job's
// ::add-mask:: values are its own to choose, and each one costs the
// controller a matcher rebuild; the bound keeps a job from spending the
// controller's memory and CPU through them.
const maxMaskPatternBytes = 4 << 20

// maskText is what a masked span becomes.
const maskText = "***"

// logMasker replaces secret values, and the forms a job is likely to print
// them in, with *** in log output (issue #14). A job that wants to leak a
// secret can always re-encode it past any masker; this catches the usual
// accidental ways a value reaches the log:
//
//   - the value itself
//   - each line of a multi-line value, on its own: the controller receives
//     a job's output one line per log row, so a multi-line value never
//     arrives in one piece
//   - base64 (standard and URL alphabets): the whole encoding, and the
//     part of it that is the same at each of the three byte alignments, so
//     the value is caught inside a longer base64 stream (a base64'd docker
//     config or kubeconfig) and not only on its own
//   - URL-encoded, the ways Go, JavaScript and Python encoders do it
//   - JSON string-escaped
//
// Every occurrence of every form is hidden, overlapping ones included: the
// masker finds all matches in one Aho-Corasick pass and replaces the union of
// their spans, so one secret sitting inside or across another cannot leave a
// piece of either visible.
type logMasker struct {
	values       map[string]bool // values added, before expansion
	patterns     map[string]bool // every form masked
	patternBytes int             // total length of patterns
	ac           *acMatcher
	dirty        bool // patterns changed since ac was built
	skipped      int  // values shorter than minMaskLen that were not masked
}

func newLogMasker(secrets []string) *logMasker {
	m := &logMasker{}
	for _, s := range secrets {
		m.addValue(s, false)
	}
	return m
}

// add masks one more value (::add-mask::). It reports false only when the
// value is refused because the masker is full. The matcher is rebuilt on
// the next mask, so a run of add-mask lines costs one rebuild.
func (m *logMasker) add(value string) bool {
	return m.addValue(value, true)
}

// addValue records value and its forms. With limit set, it refuses a value
// whose forms would take the masker past maxMaskPatternBytes, and reports
// false; secrets the forge sends with the task are never refused.
func (m *logMasker) addValue(value string, limit bool) bool {
	if strings.TrimSpace(value) == "" {
		return true
	}
	if len(value) < minMaskLen {
		m.skipped++
		return true
	}
	if m.values == nil {
		m.values = map[string]bool{}
		m.patterns = map[string]bool{}
	}
	if m.values[value] {
		return true
	}
	var fresh []string
	size := 0
	for _, p := range maskForms(value) {
		if len(p) >= minMaskLen && !m.patterns[p] {
			fresh = append(fresh, p)
			size += len(p)
		}
	}
	if limit && m.patternBytes+size > maxMaskPatternBytes {
		return false
	}
	m.values[value] = true
	for _, p := range fresh {
		if !m.patterns[p] {
			m.patterns[p] = true
			m.patternBytes += len(p)
			m.dirty = true
		}
	}
	return true
}

func (m *logMasker) rebuild() {
	m.dirty = false
	if len(m.patterns) == 0 {
		m.ac = nil
		return
	}
	pats := make([]string, 0, len(m.patterns))
	for p := range m.patterns {
		pats = append(pats, p)
	}
	sort.Strings(pats) // deterministic node numbering
	m.ac = newACMatcher(pats)
}

func (m *logMasker) mask(content string) string {
	if m == nil {
		return content
	}
	if m.dirty {
		m.rebuild()
	}
	if m.ac == nil {
		return content
	}
	return m.ac.mask(content)
}

// maskForms returns the strings to mask for one secret value.
func maskForms(value string) []string {
	forms := []string{value}

	// Each line of a multi-line value, as is and without the surrounding
	// whitespace an indented print (YAML, a heredoc) adds or strips.
	if strings.ContainsAny(value, "\r\n") {
		for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == '\r' }) {
			forms = append(forms, line, strings.TrimSpace(line))
		}
	}

	// The whole encoding, with and without padding, for a value printed
	// base64'd on its own; the fragments for one inside a longer stream.
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		full := enc.EncodeToString([]byte(value))
		forms = append(forms, full, strings.TrimRight(full, "="))
		for offset := 0; offset < 3; offset++ {
			forms = append(forms, base64Fragment(enc, value, offset))
		}
	}

	forms = append(forms, url.QueryEscape(value), url.PathEscape(value))
	// Other encoders keep other characters: JavaScript's encodeURIComponent
	// keeps !'()*, Python's quote keeps /; and each writes a space as %20 or
	// as +.
	for _, keep := range []string{"", "!'()*", "/"} {
		for _, space := range []string{"%20", "+"} {
			forms = append(forms, percentEncode(value, keep, space))
		}
	}

	forms = append(forms, jsonEscape(value, false), jsonEscape(value, true))
	return forms
}

// base64Fragment returns the part of the base64 encoding of value, preceded
// by offset bytes of anything, that depends on value alone. Base64 turns
// every 3 bytes into 4 characters, so where value starts within a longer
// encoded stream changes its encoding; the three offsets cover every
// alignment. The characters that mix in bits of the surrounding bytes, and
// any padding, are left out.
func base64Fragment(enc *base64.Encoding, value string, offset int) string {
	buf := make([]byte, offset+len(value))
	copy(buf[offset:], value)
	encoded := enc.EncodeToString(buf)
	start := (offset*8 + 5) / 6          // first character wholly inside value
	end := (offset + len(value)) * 8 / 6 // last character wholly inside value, exclusive
	if end <= start {
		return ""
	}
	return encoded[start:end]
}

// percentEncode percent-encodes every byte of value except the RFC 3986
// unreserved characters and those in keep, writing a space as space.
func percentEncode(value, keep, space string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~', strings.IndexByte(keep, c) >= 0:
			b.WriteByte(c)
		case c == ' ':
			b.WriteString(space)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// jsonEscape returns value as it appears inside a JSON string, without the
// quotes. Go's encoder escapes <, > and & by default; other encoders don't,
// so both spellings are masked.
func jsonEscape(value string, escapeHTML bool) string {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(escapeHTML)
	if err := e.Encode(value); err != nil {
		return ""
	}
	s := strings.TrimSuffix(buf.String(), "\n")
	return strings.TrimSuffix(strings.TrimPrefix(s, `"`), `"`)
}

// acMatcher is an Aho-Corasick automaton over bytes: it finds every
// occurrence of every pattern in one pass over the text, however many
// patterns there are. Transitions are sparse (most nodes have one child) so
// a multi-kilobyte secret costs kilobytes, not megabytes; only the root,
// which every mismatch returns to, has a full table.
type acMatcher struct {
	root  [256]int32
	nodes []acNode
}

type acNode struct {
	edges []acEdge
	fail  int32
	// longest is the length of the longest pattern that ends at this node,
	// directly or through its failure chain; 0 if none. Every shorter match
	// ending at the same place lies inside that one, so it alone decides
	// what to mask.
	longest int
}

type acEdge struct {
	c  byte
	to int32
}

// child returns n's child on c, or -1.
func (m *acMatcher) child(n int32, c byte) int32 {
	if n == 0 {
		if to := m.root[c]; to != 0 {
			return to
		}
		return -1
	}
	for _, e := range m.nodes[n].edges {
		if e.c == c {
			return e.to
		}
	}
	return -1
}

// step is the automaton's transition: from n on c.
func (m *acMatcher) step(n int32, c byte) int32 {
	for {
		if to := m.child(n, c); to >= 0 {
			return to
		}
		if n == 0 {
			return 0
		}
		n = m.nodes[n].fail
	}
}

func newACMatcher(patterns []string) *acMatcher {
	m := &acMatcher{nodes: make([]acNode, 1)}
	for _, p := range patterns {
		n := int32(0)
		for i := 0; i < len(p); i++ {
			to := m.child(n, p[i])
			if to < 0 {
				to = int32(len(m.nodes))
				m.nodes = append(m.nodes, acNode{})
				if n == 0 {
					m.root[p[i]] = to
				} else {
					m.nodes[n].edges = append(m.nodes[n].edges, acEdge{p[i], to})
				}
			}
			n = to
		}
		if len(p) > m.nodes[n].longest {
			m.nodes[n].longest = len(p)
		}
	}

	// Breadth-first: each node's failure link is where its parent's failure
	// link steps on the same byte, and it inherits that node's longest match.
	queue := make([]int32, 0, len(m.nodes))
	for c := 0; c < 256; c++ {
		if to := m.root[c]; to != 0 {
			queue = append(queue, to)
		}
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if l := m.nodes[m.nodes[n].fail].longest; l > m.nodes[n].longest {
			m.nodes[n].longest = l
		}
		for _, e := range m.nodes[n].edges {
			m.nodes[e.to].fail = m.step(m.nodes[n].fail, e.c)
			queue = append(queue, e.to)
		}
	}
	return m
}

// mask replaces the union of all pattern matches in s with maskText, one
// maskText per run of overlapping or adjacent matches.
func (m *acMatcher) mask(s string) string {
	type span struct{ start, end int } // [start, end)
	var spans []span
	n := int32(0)
	for i := 0; i < len(s); i++ {
		n = m.step(n, s[i])
		l := m.nodes[n].longest
		if l == 0 {
			continue
		}
		sp := span{i + 1 - l, i + 1}
		// Matches arrive in order of end; a new one can reach back over
		// several earlier ones. Merge everything it overlaps or touches.
		for len(spans) > 0 && spans[len(spans)-1].end >= sp.start {
			if top := spans[len(spans)-1]; top.start < sp.start {
				sp.start = top.start
			}
			spans = spans[:len(spans)-1]
		}
		spans = append(spans, sp)
	}
	if len(spans) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	prev := 0
	for _, sp := range spans {
		b.WriteString(s[prev:sp.start])
		b.WriteString(maskText)
		prev = sp.end
	}
	b.WriteString(s[prev:])
	return b.String()
}
