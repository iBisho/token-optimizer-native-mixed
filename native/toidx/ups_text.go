package main

// ups_text.go: the Python text primitives the continuity hint needs
// (continuity.py _topic_tokens / _topic_token_kept, _safe_recovered_scalar,
// _recover_item_tokens, repr of a str). Anything whose Python result depends
// on Unicode tables or case rules this port does not follow exactly hands off
// (ptQFail), as the rest of the port does.

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// upsLower is str.lower() for text whose lowercase Go computes like CPython.
func upsLower(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(s)
	}
	if !utf8.ValidString(s) || pyUnicodeRisky(s) || pyCaseRisky(s) || strings.ContainsRune(s, 0x3A3) {
		ptQFail("str.lower() of text this port cannot case-map exactly")
	}
	return strings.ToLower(s)
}

// upsCasefold is str.casefold() for ASCII (anything else is refused).
func upsCasefold(s string) string {
	if !ptQASCII(s) {
		ptQFail("str.casefold() of non-ASCII")
	}
	return strings.ToLower(s)
}

// ---- the topic tokenizer ---------------------------------------------------------

var (
	upsTopicWideMin     = rune(0x3000)
	upsTopicLatinRanges = [][2]rune{{0x0000, 0x036F}, {0x1D00, 0x1DFF}, {0x1E00, 0x1EFF}, {0x2000, 0x214F},
		{0x2C60, 0x2C7F}, {0xA720, 0xA7FF}, {0xAB30, 0xAB6F}}
	upsTopicMarkRanges = [][2]rune{{0x0300, 0x036F}, {0x0483, 0x0489}, {0x0591, 0x05C7}, {0x0610, 0x061A},
		{0x064B, 0x065F}, {0x0670, 0x0670}, {0x06D6, 0x06ED}, {0x1AB0, 0x1AFF}, {0x1DC0, 0x1DFF},
		{0x200B, 0x200F}, {0x20D0, 0x20FF}, {0xFE00, 0xFE0F}, {0xFE20, 0xFE2F}}
)

func upsInRanges(r rune, ranges [][2]rune) bool {
	for _, rg := range ranges {
		if rg[0] <= r && r <= rg[1] {
			return true
		}
	}
	return false
}

// upsTopicTokenKept is _topic_token_kept(w).
func upsTopicTokenKept(w string) bool {
	maxRune := rune(0)
	n := 0
	for _, r := range w {
		if r > maxRune {
			maxRune = r
		}
		n++
	}
	if maxRune < 0x300 { // max(w, default="") < "̀"
		return n > 3
	}
	var cps []rune
	for _, r := range w {
		if !upsInRanges(r, upsTopicMarkRanges) {
			cps = append(cps, r)
		}
	}
	for _, cp := range cps {
		if cp >= upsTopicWideMin {
			return len(cps) >= 2
		}
	}
	for _, cp := range cps {
		if !upsInRanges(cp, upsTopicLatinRanges) {
			return len(cps) >= 3
		}
	}
	return len(cps) > 3
}

// upsTopicBranch1 is the first branch's class: [a-zA-Z0-9_.:À-ÖØ-öø-ÿĀ-ɏ/-].
func upsTopicBranch1(r rune) bool {
	switch {
	case r < 0x80:
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '_' || r == '.' || r == ':' || r == '/' || r == '-'
	case r >= 0xC0 && r <= 0xD6, r >= 0xD8 && r <= 0xF6, r >= 0xF8 && r <= 0xFF, r >= 0x100 && r <= 0x24F:
		return true
	}
	return false
}

// upsTopicFindAll is _TOPIC_TOKEN_RE.findall(s) with s already lowercased:
// [a-zA-Z0-9_.:À-ÖØ-öø-ÿĀ-ɏ/-]+ | [^\x00-\x7F]+ .
func upsTopicFindAll(s string) []string {
	rs := []rune(s)
	var out []string
	for i := 0; i < len(rs); {
		switch {
		case upsTopicBranch1(rs[i]):
			j := i
			for j < len(rs) && upsTopicBranch1(rs[j]) {
				j++
			}
			out = append(out, string(rs[i:j]))
			i = j
		case rs[i] >= 0x80:
			j := i
			for j < len(rs) && rs[j] >= 0x80 {
				j++
			}
			out = append(out, string(rs[i:j]))
			i = j
		default:
			i++
		}
	}
	return out
}

// upsTopicTokens is _topic_tokens(text, stopwords).
func upsTopicTokens(text string, stop map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, w := range upsTopicFindAll(upsLower(text)) {
		if upsTopicTokenKept(w) && !stop[w] {
			out[w] = true
		}
	}
	return out
}

func upsSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

var upsResumeTopicStopwords = upsSet("session", "sessions", "work", "working", "worked", "continue", "resume",
	"last", "time", "previous", "prior", "earlier", "thing", "things", "stuff",
	"check", "discussed", "talked", "about", "where", "left", "back", "again",
	"what", "that", "this", "with", "from", "into", "please", "yesterday")

// upsRecoverTokens is _recover_item_tokens(text): [a-zA-Z0-9_./:-]+ over the
// lowercased text, longer than 3, minus the resume stopwords and the cue words.
func upsRecoverTokens(text string) map[string]bool {
	out := map[string]bool{}
	var cur []byte
	flush := func() {
		if len(cur) > 3 {
			w := string(cur)
			if !upsResumeTopicStopwords[w] && w != "continue" && w != "resume" {
				out[w] = true
			}
		}
		cur = cur[:0]
	}
	for _, r := range upsLower(text) {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '/' || r == ':' || r == '-') {
			cur = append(cur, byte(r))
			continue
		}
		flush()
	}
	flush()
	return out
}

// ---- repr / scalars ------------------------------------------------------------------

// upsRepr is repr(s) for a str, with Python's quote choice and escapes.
func upsRepr(s string) string {
	if !utf8.ValidString(s) {
		ptQFail("repr of invalid UTF-8")
	}
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for _, r := range s {
		switch {
		case r == q || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + hex2(int(r)))
		case r < 0x7f:
			b.WriteRune(r)
		default:
			if pyreVersionRiskyRune(r) {
				ptQFail("repr of a character whose isprintable() may differ")
			}
			if unicode.IsPrint(r) {
				b.WriteRune(r)
			} else if r < 0x100 {
				b.WriteString(`\x` + hex2(int(r)))
			} else if r < 0x10000 {
				b.WriteString(`\u` + hexN(int(r), 4))
			} else {
				b.WriteString(`\U` + hexN(int(r), 8))
			}
		}
	}
	b.WriteRune(q)
	return b.String()
}

func hexN(v, n int) string {
	const digits = "0123456789abcdef"
	out := make([]byte, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = digits[v&15]
		v >>= 4
	}
	return string(out)
}

func hex2(v int) string { return hexN(v, 2) }

var (
	upsRecoveredOnce sync.Once
	upsRecoveredRe1  *regexp2.Regexp
	upsRecoveredRe2  *regexp2.Regexp
)

// upsRecoveredRegexps compiles the two defanging regexes of
// _safe_recovered_scalar (lazily: a translation failure hands off instead of
// breaking the whole binary at start-up).
func upsRecoveredRegexps() (*regexp2.Regexp, *regexp2.Regexp) {
	upsRecoveredOnce.Do(func() {
		upsRecoveredRe1, _ = pyCompile(`\[(\s*/?\s*RECOVERED\b)`, reI)
		upsRecoveredRe2, _ = pyCompile(`^(\s*)(system|assistant|user|human|developer|tool|instructions?)(\s*:)`, reI)
	})
	if upsRecoveredRe1 == nil || upsRecoveredRe2 == nil {
		ptQFail("_safe_recovered_scalar regex this port cannot translate")
	}
	return upsRecoveredRe1, upsRecoveredRe2
}

// upsScalarText is str(value or "") for the scalars a sidecar holds.
func upsScalarText(v any) string {
	if !ptQTruthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ptQStr(v)
}

// upsSafeRecovered is _safe_recovered_scalar(value, limit).
func upsSafeRecovered(value any, limit int) string {
	raw := upsScalarText(value)
	if pyUnicodeRisky(raw) || pyCaseRisky(raw) {
		ptQFail("_safe_recovered_scalar of text with unusual Unicode")
	}
	text := strings.Join(pyFields(raw), " ")
	var b strings.Builder
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	text = b.String()
	re1, re2 := upsRecoveredRegexps()
	text = pySub(re1, text, func(m *regexp2.Match) string {
		g, _ := ptQGroup(m, 1)
		return "(" + g
	}, 0)
	text = pySub(re2, text, func(m *regexp2.Match) string {
		g1, _ := ptQGroup(m, 1)
		g2, _ := ptQGroup(m, 2)
		g3, _ := ptQGroup(m, 3)
		return g1 + "[" + g2 + "]" + g3
	}, 0)
	return pyHead(text, max(0, limit))
}
