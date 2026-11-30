package main

// pyre: a small Python-`re`-compatible layer over github.com/dlclark/regexp2.
//
// pyCompile parses a CPython `re` pattern (str pattern, Python 3.9+ syntax)
// into a tree and writes it back out as a regexp2 (.NET dialect) pattern whose
// matching is identical. Anything it cannot translate exactly is an error, so
// nothing silently differs. What the translation pins down explicitly instead
// of trusting .NET defaults:
//
//   - \w is str.isalnum() or "_" (L*, N*, "_"), not .NET's L/Mn/Nd/Pc set;
//     \d is Unicode Nd; \s is str.isspace() (it includes \x1c-\x1f, which
//     .NET's \s does not). \b is built from that \w. \B is rejected: whether it
//     matches the empty string changed in CPython 3.14.
//   - \Z is .NET \z (.NET \Z also matches before a final newline). "$" without
//     re.M is (?=\n?\z), with re.M (?=\n|\z); "^" is \A or (?<![^\n]);
//     "." is [^\n] (or any character under re.S).
//   - re.IGNORECASE never reaches regexp2 (whose folding is .NET's invariant
//     ToLower). Each cased literal / class member is expanded into the exact
//     set CPython matches: c matches p when lower(c) == lower(p), plus
//     CPython's case-fix table for ASCII (i ~ I ~ U+0130 ~ U+0131,
//     s ~ S ~ U+017F, k ~ K ~ U+212A). Patterns that contain U+0131 or U+017F
//     under re.I are rejected. For a NON-ASCII cased pattern character the
//     extra equivalences of CPython's case-fix table (which vary between
//     CPython versions) are not added: callers using such patterns must hand
//     off when pyCaseRisky(subject) is true.
//   - Every capture group gets its Python number (unnamed groups are written
//     as explicit (?<N>...), named ones keep their name and land on the same
//     number; pyCompile verifies this), so Match.GroupByNumber(n) and
//     Match.GroupByName(name) mean what m.group(n) / m.group(name) mean.
//     An unmatched group has len(g.Captures) == 0 (Python: None).
//   - A repeat whose body can match the empty string (other than ?, {0,1},
//     {1}) is rejected: CPython and .NET handle empty iterations differently.
//     So are backreferences under re.I to a group that can hold letters
//     (except the atomic-group idiom (?=(?P<g>...))(?P=g), which compares a
//     group with itself), the inline (?x) / (?a) / (?L) flags, \N{...}, and
//     captures or backreferences inside a lookbehind.
//
// Match offsets (Match.Index / Length, Group.Index / Length) are rune (code
// point) indices into the subject, exactly like Python str indices (Go strings
// cannot hold lone surrogates, so the two always agree). runeSlice cuts a
// string by such indices.
//
// No match timeout is set (Python has none). The redaction patterns are the
// ones CPython runs on the same input, so their worst cases are CPython's.
//
// Unicode tables: \w/\d/\s and case mappings come from Go's unicode package
// (Unicode 17.0 in Go 1.27). A CPython with an older Unicode database
// classifies characters assigned since then differently; pyUnicodeRisky(s)
// reports subjects holding such characters so callers can hand off.

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// Flags (CPython's values, OR-able).
const (
	reI = 2  // re.IGNORECASE
	reM = 8  // re.MULTILINE
	reS = 16 // re.DOTALL
	reX = 64 // re.VERBOSE
)

const pyreFlagU = 1 << 20 // inline (?u): a no-op for str patterns

var errPyreUnsupported = errors.New("pyre: construct not translated exactly")

func pyreErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errPyreUnsupported, fmt.Sprintf(format, args...))
}

// pyCompile compiles a Python re pattern (see the file comment for what is
// translated and what is rejected).
func pyCompile(pattern string, flags int) (*regexp2.Regexp, error) {
	if flags&^(reI|reM|reS|reX) != 0 {
		return nil, pyreErr("unsupported flags %#x", flags)
	}
	src, p, err := pyreTranslate(pattern, flags)
	if err != nil {
		return nil, err
	}
	re, err := regexp2.Compile(src, regexp2.None)
	if err != nil {
		return nil, fmt.Errorf("pyre: regexp2 rejected the translation of %q: %w", pattern, err)
	}
	if err := pyreCheckGroups(re, p); err != nil {
		return nil, err
	}
	return re, nil
}

// mustPy is pyCompile that panics, for package-level variables.
func mustPy(pattern string, flags int) *regexp2.Regexp {
	re, err := pyCompile(pattern, flags)
	if err != nil {
		panic(err)
	}
	return re
}

func pyreCheckGroups(re *regexp2.Regexp, p *pyreParser) error {
	if n := len(re.GetGroupNumbers()); n != p.ngroups+1 {
		return pyreErr("group count %d, want %d", n-1, p.ngroups)
	}
	for g := 1; g <= p.ngroups; g++ {
		want := strconv.Itoa(g)
		if nm := p.groupNames[g]; nm != "" {
			want = nm
			if re.GroupNumberFromName(nm) != g {
				return pyreErr("group %q numbered %d, want %d", nm, re.GroupNumberFromName(nm), g)
			}
		}
		if got := re.GroupNameFromNumber(g); got != want {
			return pyreErr("group %d named %q, want %q", g, got, want)
		}
	}
	return nil
}

// ---- matching API -------------------------------------------------------------

// runeSlice returns s[start:end] in Python (code point) indices.
func runeSlice(s string, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end <= start {
		return ""
	}
	i, b0, b1 := 0, -1, len(s)
	for off := range s {
		if i == start {
			b0 = off
		}
		if i == end {
			b1 = off
			break
		}
		i++
	}
	if b0 < 0 {
		return ""
	}
	return s[b0:b1]
}

const (
	pyreVarAdvance  = iota // (?:p)(?!\G): no empty match at the start position
	pyreVarAnchored        // \G(?:p): match only at the start position
	pyreVarFull            // \G(?:p)\z
	pyreVarCount
)

type pyreVariants struct {
	once [pyreVarCount]sync.Once
	re   [pyreVarCount]*regexp2.Regexp
}

var pyreVariantCache sync.Map // *regexp2.Regexp -> *pyreVariants

// pyreVariant derives a helper regexp from re's (already translated) source.
func pyreVariant(re *regexp2.Regexp, k int) *regexp2.Regexp {
	v, _ := pyreVariantCache.LoadOrStore(re, &pyreVariants{})
	pv := v.(*pyreVariants)
	pv.once[k].Do(func() {
		src := re.String()
		switch k {
		case pyreVarAdvance:
			src = "(?:" + src + `)(?!\G)`
		case pyreVarAnchored:
			src = `\G(?:` + src + ")"
		case pyreVarFull:
			src = `\G(?:` + src + `)\z`
		}
		pv.re[k], _ = regexp2.Compile(src, regexp2.None)
	})
	return pv.re[k]
}

func pyreFindAt(re *regexp2.Regexp, rs []rune, pos int) (*regexp2.Match, error) {
	if re == nil {
		return nil, errPyreUnsupported
	}
	if pos > len(rs) {
		return nil, nil
	}
	return re.FindRunesMatchStartingAt(rs, pos)
}

// pyreSearchFrom is pattern.search(s, pos), or, with mustAdvance, the next
// search of a finditer/sub loop right after an empty match at pos (CPython's
// must_advance: an empty match at pos is not allowed, a longer one is).
func pyreSearchFrom(re *regexp2.Regexp, rs []rune, pos int, mustAdvance bool) (*regexp2.Match, error) {
	if mustAdvance {
		return pyreFindAt(pyreVariant(re, pyreVarAdvance), rs, pos)
	}
	return pyreFindAt(re, rs, pos)
}

// pyreMatchAt is pattern.match(s, pos) on runes.
func pyreMatchAt(re *regexp2.Regexp, rs []rune, pos int) (*regexp2.Match, error) {
	return pyreFindAt(pyreVariant(re, pyreVarAnchored), rs, pos)
}

// pyreFullmatchRunes is pattern.fullmatch(s) on runes.
func pyreFullmatchRunes(re *regexp2.Regexp, rs []rune) (*regexp2.Match, error) {
	return pyreFindAt(pyreVariant(re, pyreVarFull), rs, 0)
}

// pySearch is re.search: the first match, or nil.
func pySearch(re *regexp2.Regexp, s string) *regexp2.Match {
	m, _ := pyreFindAt(re, []rune(s), 0)
	return m
}

// pyMatch is re.match: a match anchored at index 0, or nil.
func pyMatch(re *regexp2.Regexp, s string) *regexp2.Match {
	m, _ := pyreMatchAt(re, []rune(s), 0)
	return m
}

// pyFullmatch is re.fullmatch, or nil.
func pyFullmatch(re *regexp2.Regexp, s string) *regexp2.Match {
	m, _ := pyreFullmatchRunes(re, []rune(s))
	return m
}

// pyreFindAllRunes is re.finditer (CPython 3.7+ empty-match rules).
func pyreFindAllRunes(re *regexp2.Regexp, rs []rune) ([]*regexp2.Match, error) {
	var out []*regexp2.Match
	pos, adv := 0, false
	for pos <= len(rs) {
		m, err := pyreSearchFrom(re, rs, pos, adv)
		if err != nil {
			return out, err
		}
		if m == nil {
			break
		}
		out = append(out, m)
		end := m.Index + m.Length
		adv = m.Length == 0
		pos = end
	}
	return out, nil
}

// pyFindAll returns every match like re.finditer (not re.findall's strings).
func pyFindAll(re *regexp2.Regexp, s string) []*regexp2.Match {
	ms, _ := pyreFindAllRunes(re, []rune(s))
	return ms
}

// pyreSubRunes is re.sub with a callable on runes. It returns rs itself when
// nothing matched. count 0 replaces every match.
func pyreSubRunes(re *regexp2.Regexp, rs []rune, repl func(m *regexp2.Match) string, count int) ([]rune, error) {
	var out []rune
	last, pos, n, adv := 0, 0, 0, false
	for count == 0 || n < count {
		if pos > len(rs) {
			break
		}
		m, err := pyreSearchFrom(re, rs, pos, adv)
		if err != nil {
			return rs, err
		}
		if m == nil {
			break
		}
		if out == nil {
			out = make([]rune, 0, len(rs)+64)
		}
		out = append(out, rs[last:m.Index]...)
		for _, r := range repl(m) {
			out = append(out, r)
		}
		last = m.Index + m.Length
		adv = m.Length == 0
		pos = last
		n++
	}
	if out == nil {
		return rs, nil
	}
	return append(out, rs[last:]...), nil
}

// pySub is re.sub(pattern, repl, s, count) with a callable repl.
func pySub(re *regexp2.Regexp, s string, repl func(m *regexp2.Match) string, count int) string {
	rs := []rune(s)
	out, _ := pyreSubRunes(re, rs, repl, count)
	if len(out) == len(rs) && (len(rs) == 0 || &out[0] == &rs[0]) {
		return s
	}
	return string(out)
}

// pySplit is re.split(pattern, s) (CPython 3.7+ rules, captured groups
// included). A group that did not take part in a match yields "" where Python
// yields None.
func pySplit(re *regexp2.Regexp, s string) []string {
	rs := []rune(s)
	ngroups := len(re.GetGroupNumbers()) - 1
	var out []string
	last, pos, adv := 0, 0, false
	for pos <= len(rs) {
		m, err := pyreSearchFrom(re, rs, pos, adv)
		if err != nil || m == nil {
			break
		}
		out = append(out, string(rs[last:m.Index]))
		for g := 1; g <= ngroups; g++ {
			gr := m.GroupByNumber(g)
			if gr == nil || len(gr.Captures) == 0 {
				out = append(out, "")
			} else {
				out = append(out, gr.String())
			}
		}
		end := m.Index + m.Length
		adv = m.Length == 0
		last, pos = end, end
	}
	return append(out, string(rs[last:]))
}

// pyreGroup is m.group(n) with Python's None reported as ok=false.
func pyreGroup(m *regexp2.Match, n int) (s string, start, end int, ok bool) {
	g := m.GroupByNumber(n)
	if g == nil || len(g.Captures) == 0 {
		return "", -1, -1, false
	}
	return g.String(), g.Index, g.Index + g.Length, true
}

// ---- Unicode risk checks ----------------------------------------------------------

// pyCaseRisky reports whether s holds a character for which CPython's
// case-insensitive matching against a NON-ASCII pattern character, or Python's
// str.lower(), may differ from what this port assumes: U+0130 (lowercases to
// two characters), U+0131, and every character in a case-folding orbit of
// three or more (CPython's version-dependent case-fix table lives there).
// Patterns whose cased characters are all ASCII are translated exactly for any
// subject and do not need this check.
func pyCaseRisky(s string) bool {
	for _, r := range s {
		if r >= 0x80 && pyreCaseRiskyRune(r) {
			return true
		}
	}
	return false
}

func pyreCaseRiskyRune(r rune) bool {
	switch r {
	case 0x130, 0x131, 0x390, 0x3B0, 0x1FD3, 0x1FE3, 0xFB05, 0xFB06:
		return true
	}
	f1 := unicode.SimpleFold(r)
	if f1 == r {
		return false
	}
	return unicode.SimpleFold(f1) != r
}

// pyUnicodeRisky reports whether s holds a character whose \w / \d / \s /
// isalpha / case classification may differ between Go's Unicode tables and
// the running CPython's (CPython 3.9+ assumed, Unicode 13.0 or later): any
// letter or number outside the blocks below (which gained no letters or
// numbers after Unicode 13.0), and any character Go considers unassigned
// (a newer CPython may know it). Invalid UTF-8 is risky too.
func pyUnicodeRisky(s string) bool {
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 {
			return true
		}
		i += n
		if pyreVersionRiskyRune(r) {
			return true
		}
	}
	return false
}

var pyreStableLN = [][2]rune{
	{0x0080, 0x077F}, // Latin-1 .. Cyrillic, Armenian, Hebrew, Arabic, Syriac, Arabic Supplement
	{0x0900, 0x09FF}, // Devanagari, Bengali
	{0x0E00, 0x0E7F}, // Thai
	{0x10A0, 0x11FF}, // Georgian, Hangul Jamo
	{0x1E00, 0x1FFF}, // Latin Extended Additional, Greek Extended
	{0x2070, 0x209F}, // super/subscripts
	{0x2100, 0x218F}, // letterlike symbols, number forms
	{0x2460, 0x24FF}, // enclosed alphanumerics
	{0x2C60, 0x2C7F}, // Latin Extended-C
	{0x3000, 0x312F}, // CJK symbols, kana, Bopomofo
	{0x3130, 0x318F}, // Hangul compatibility jamo
	{0x31F0, 0x32FF}, // katakana extension, enclosed CJK
	{0x3400, 0x4DBF}, // CJK Extension A
	{0x4E00, 0x9FEF}, // CJK Unified Ideographs (as of Unicode 11)
	{0xAC00, 0xD7A3}, // Hangul syllables
	{0xF900, 0xFDFF}, // CJK compatibility, presentation forms A
	{0xFE70, 0xFEFF}, // Arabic presentation forms B
	{0xFF00, 0xFFEF}, // half/fullwidth forms
}

func pyreVersionRiskyRune(r rune) bool {
	if r < 0x80 {
		return false
	}
	if unicode.IsLetter(r) || unicode.IsNumber(r) {
		i := sort.Search(len(pyreStableLN), func(i int) bool { return pyreStableLN[i][1] >= r })
		return i == len(pyreStableLN) || r < pyreStableLN[i][0]
	}
	// Not unicode.C: Go's C table also holds the unassigned code points (Cn),
	// exactly the ones a newer CPython may know.
	return !unicode.In(r, unicode.M, unicode.P, unicode.S, unicode.Z, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs)
}

// ---- parser -------------------------------------------------------------------------

type pyreKind uint8

const (
	pkConcat pyreKind = iota
	pkAlt
	pkSet
	pkBol
	pkEol
	pkBos
	pkEos
	pkWordB
	pkGroup  // capturing when group > 0
	pkAtomic // (?>...)
	pkLook
	pkRef
	pkCond
	pkRepeat
)

type pyreNode struct {
	kind      pyreKind
	set       *pyreSet
	multiline bool
	group     int
	name      string
	behind    bool
	neg       bool
	min, max  int // max < 0: unbounded
	lazy      bool
	poss      bool
	ci        bool
	kids      []*pyreNode // pkCond: yes, no (no may be nil)
}

type pyreRange struct{ lo, hi rune }

// pyreSet is one character position: a literal, a class, "." or a category.
type pyreSet struct {
	neg, any                    bool
	ranges                      []pyreRange
	word, digit, space          bool
	notWord, notDigit, notSpace bool
}

type pyreTok struct {
	c   rune
	esc bool
}

type pyreParser struct {
	src        []rune
	pos        int
	flags      int
	ngroups    int
	names      map[string]int
	groupNames map[int]string
	closed     map[int]bool
	groupNode  map[int]*pyreNode
	behind     int
}

func pyreTranslate(pattern string, flags int) (string, *pyreParser, error) {
	if !utf8.ValidString(pattern) {
		return "", nil, pyreErr("pattern is not valid UTF-8")
	}
	p := &pyreParser{
		src:        []rune(pattern),
		flags:      flags &^ reX,
		names:      map[string]int{},
		groupNames: map[int]string{},
		closed:     map[int]bool{},
		groupNode:  map[int]*pyreNode{},
	}
	for i := 0; i < len(p.src); i++ {
		if p.src[i] == '\\' {
			if i+1 >= len(p.src) {
				return "", nil, pyreErr("bad escape (end of pattern)")
			}
			i++
		}
	}
	root, err := p.parseSub(flags&reX != 0, -1, true)
	if err != nil {
		return "", nil, err
	}
	if p.pos < len(p.src) {
		return "", nil, pyreErr("unbalanced parenthesis")
	}
	e := &pyreEmitter{p: p, refOK: map[*pyreNode]bool{}}
	if err := e.node(root); err != nil {
		return "", nil, err
	}
	return e.b.String(), p, nil
}

func (p *pyreParser) peek() (pyreTok, bool) {
	if p.pos >= len(p.src) {
		return pyreTok{}, false
	}
	if c := p.src[p.pos]; c != '\\' {
		return pyreTok{c: c}, true
	}
	return pyreTok{c: p.src[p.pos+1], esc: true}, true
}

func (p *pyreParser) get() (pyreTok, bool) {
	t, ok := p.peek()
	if ok {
		p.pos++
		if t.esc {
			p.pos++
		}
	}
	return t, ok
}

func (p *pyreParser) match(c rune) bool {
	if t, ok := p.peek(); ok && !t.esc && t.c == c {
		p.pos++
		return true
	}
	return false
}

func (p *pyreParser) peekIs(c rune) bool {
	t, ok := p.peek()
	return ok && !t.esc && t.c == c
}

func (p *pyreParser) parseSub(verbose bool, flags int, top bool) (*pyreNode, error) {
	var alts []*pyreNode
	for {
		seq, err := p.parseSeq(verbose, flags, top && len(alts) == 0)
		if err != nil {
			return nil, err
		}
		alts = append(alts, seq)
		if !p.match('|') {
			break
		}
	}
	if len(alts) == 1 {
		return alts[0], nil
	}
	return &pyreNode{kind: pkAlt, kids: alts}, nil
}

func pyreVerboseSpace(c rune) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// parseSeq parses one alternative. flags < 0 means "the global flags" (the
// top level, where leading (?ims) may still change them).
func (p *pyreParser) parseSeq(verbose bool, flags int, first bool) (*pyreNode, error) {
	seq := &pyreNode{kind: pkConcat}
	for {
		t, ok := p.peek()
		if !ok || (!t.esc && (t.c == '|' || t.c == ')')) {
			break
		}
		p.get()
		if verbose && !t.esc {
			if pyreVerboseSpace(t.c) {
				continue
			}
			if t.c == '#' {
				for {
					t2, ok := p.get()
					if !ok || (!t2.esc && t2.c == '\n') {
						break
					}
				}
				continue
			}
		}
		fl := flags
		if fl < 0 {
			fl = p.flags
		}
		var n *pyreNode
		var err error
		switch {
		case t.esc:
			n, err = p.escape(t.c, fl)
		case t.c == '[':
			n, err = p.class(fl)
		case t.c == '.':
			s := &pyreSet{}
			if fl&reS != 0 {
				s.any = true
			} else {
				s.neg, s.ranges = true, []pyreRange{{'\n', '\n'}}
			}
			n = &pyreNode{kind: pkSet, set: s}
		case t.c == '^':
			n = &pyreNode{kind: pkBol, multiline: fl&reM != 0}
		case t.c == '$':
			n = &pyreNode{kind: pkEol, multiline: fl&reM != 0}
		case t.c == '(':
			n, err = p.group(verbose, fl, first && len(seq.kids) == 0)
		case t.c == '*' || t.c == '+' || t.c == '?' || t.c == '{':
			err = p.repeat(t.c, seq, fl)
		default:
			n, err = p.literal(t.c, fl)
		}
		if err != nil {
			return nil, err
		}
		if n != nil {
			seq.kids = append(seq.kids, n)
		}
	}
	return seq, nil
}

func (p *pyreParser) literal(r rune, fl int) (*pyreNode, error) {
	if r >= 0xD800 && r <= 0xDFFF {
		return nil, pyreErr("surrogate literal")
	}
	s := &pyreSet{}
	if err := s.addRune(r, fl&reI != 0); err != nil {
		return nil, err
	}
	return &pyreNode{kind: pkSet, set: s}, nil
}

func (p *pyreParser) digits() string {
	var b []rune
	for {
		t, ok := p.peek()
		if !ok || t.esc || t.c < '0' || t.c > '9' {
			return string(b)
		}
		p.get()
		b = append(b, t.c)
	}
}

const pyreMaxRepeat = 100000

func (p *pyreParser) repeat(c rune, seq *pyreNode, fl int) error {
	min, max := 0, -1
	switch c {
	case '?':
		max = 1
	case '+':
		min = 1
	case '{':
		if p.peekIs('}') {
			n, err := p.literal('{', fl)
			if err == nil {
				seq.kids = append(seq.kids, n)
			}
			return err
		}
		here := p.pos
		lo := p.digits()
		hi := lo
		if p.match(',') {
			hi = p.digits()
		}
		if !p.match('}') {
			p.pos = here
			n, err := p.literal('{', fl)
			if err == nil {
				seq.kids = append(seq.kids, n)
			}
			return err
		}
		if lo != "" {
			v, err := strconv.Atoi(lo)
			if err != nil || v > pyreMaxRepeat {
				return pyreErr("repeat count too large")
			}
			min = v
		}
		if hi != "" {
			v, err := strconv.Atoi(hi)
			if err != nil || v > pyreMaxRepeat {
				return pyreErr("repeat count too large")
			}
			max = v
			if max < min {
				return pyreErr("min repeat greater than max repeat")
			}
		}
	}
	if len(seq.kids) == 0 {
		return pyreErr("nothing to repeat")
	}
	last := seq.kids[len(seq.kids)-1]
	switch last.kind {
	case pkBol, pkEol, pkBos, pkEos, pkWordB:
		return pyreErr("nothing to repeat")
	case pkRepeat:
		return pyreErr("multiple repeat")
	}
	n := &pyreNode{kind: pkRepeat, min: min, max: max, kids: []*pyreNode{last}}
	if p.match('?') {
		n.lazy = true
	} else if p.match('+') {
		n.poss = true
	}
	seq.kids[len(seq.kids)-1] = n
	return nil
}

func pyreIsHex(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func pyreIsOct(c rune) bool { return c >= '0' && c <= '7' }

func pyreIsASCIILetter(c rune) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// hex reads exactly n hex digits (Python's getwhile + length check).
func (p *pyreParser) hex(n int) (rune, error) {
	var v rune
	for i := 0; i < n; i++ {
		t, ok := p.peek()
		if !ok || t.esc || !pyreIsHex(t.c) {
			return 0, pyreErr("incomplete escape")
		}
		p.get()
		d, _ := strconv.ParseUint(string(t.c), 16, 8)
		v = v*16 + rune(d)
	}
	if v > unicode.MaxRune || (v >= 0xD800 && v <= 0xDFFF) {
		return 0, pyreErr("bad escape value")
	}
	return v, nil
}

func (p *pyreParser) octMore(first rune, n int) rune {
	v := first - '0'
	for i := 0; i < n; i++ {
		t, ok := p.peek()
		if !ok || t.esc || !pyreIsOct(t.c) {
			break
		}
		p.get()
		v = v*8 + (t.c - '0')
	}
	return v
}

func pyreCat(c rune) *pyreSet {
	s := &pyreSet{}
	switch c {
	case 'd':
		s.digit = true
	case 'D':
		s.notDigit = true
	case 's':
		s.space = true
	case 'S':
		s.notSpace = true
	case 'w':
		s.word = true
	case 'W':
		s.notWord = true
	default:
		return nil
	}
	return s
}

var pyreSimpleEscapes = map[rune]rune{'a': 7, 'f': 12, 'n': 10, 'r': 13, 't': 9, 'v': 11, '\\': '\\'}

// escape handles a backslash escape outside a class (sre_parse._escape).
func (p *pyreParser) escape(c rune, fl int) (*pyreNode, error) {
	switch c {
	case 'A':
		return &pyreNode{kind: pkBos}, nil
	case 'Z', 'z':
		return &pyreNode{kind: pkEos}, nil
	case 'b':
		return &pyreNode{kind: pkWordB}, nil
	case 'B':
		return nil, pyreErr(`\B (its empty-string behaviour differs between CPython versions)`)
	case 'N':
		return nil, pyreErr(`\N{...}`)
	case 'x', 'u', 'U':
		n := map[rune]int{'x': 2, 'u': 4, 'U': 8}[c]
		v, err := p.hex(n)
		if err != nil {
			return nil, err
		}
		return p.literal(v, fl)
	case '0':
		return p.literal(p.octMore('0', 2), fl)
	}
	if s := pyreCat(c); s != nil {
		return &pyreNode{kind: pkSet, set: s}, nil
	}
	if v, ok := pyreSimpleEscapes[c]; ok {
		return p.literal(v, fl)
	}
	if c >= '1' && c <= '9' {
		num := int(c - '0')
		if t, ok := p.peek(); ok && !t.esc && t.c >= '0' && t.c <= '9' {
			p.get()
			if pyreIsOct(c) && pyreIsOct(t.c) {
				if t3, ok := p.peek(); ok && !t3.esc && pyreIsOct(t3.c) {
					p.get()
					v := (c-'0')*64 + (t.c-'0')*8 + (t3.c - '0')
					if v > 0o377 {
						return nil, pyreErr("octal escape out of range")
					}
					return p.literal(v, fl)
				}
			}
			num = num*10 + int(t.c-'0')
		}
		if num > p.ngroups {
			return nil, pyreErr("invalid group reference %d", num)
		}
		if !p.closed[num] {
			return nil, pyreErr("cannot refer to an open group")
		}
		if p.behind > 0 {
			return nil, pyreErr("backreference inside a lookbehind")
		}
		return &pyreNode{kind: pkRef, group: num, ci: fl&reI != 0}, nil
	}
	if c < 0x80 && pyreIsASCIILetter(c) {
		return nil, pyreErr(`bad escape \%c`, c)
	}
	return p.literal(c, fl)
}

// classItem is one class member: a rune, or a category set.
func (p *pyreParser) classItem(t pyreTok) (rune, *pyreSet, error) {
	if !t.esc {
		return t.c, nil, nil
	}
	c := t.c
	if c == 'b' {
		return 8, nil, nil
	}
	if v, ok := pyreSimpleEscapes[c]; ok {
		return v, nil, nil
	}
	if s := pyreCat(c); s != nil {
		return 0, s, nil
	}
	switch c {
	case 'x', 'u', 'U':
		n := map[rune]int{'x': 2, 'u': 4, 'U': 8}[c]
		v, err := p.hex(n)
		return v, nil, err
	case 'N':
		return 0, nil, pyreErr(`\N{...}`)
	}
	if pyreIsOct(c) {
		v := p.octMore(c, 2)
		if v > 0o377 {
			return 0, nil, pyreErr("octal escape out of range")
		}
		return v, nil, nil
	}
	if c == '8' || c == '9' || (c < 0x80 && pyreIsASCIILetter(c)) {
		return 0, nil, pyreErr(`bad escape \%c`, c)
	}
	return c, nil, nil
}

func (s *pyreSet) addCat(c *pyreSet) {
	s.word = s.word || c.word
	s.digit = s.digit || c.digit
	s.space = s.space || c.space
	s.notWord = s.notWord || c.notWord
	s.notDigit = s.notDigit || c.notDigit
	s.notSpace = s.notSpace || c.notSpace
}

func (p *pyreParser) class(fl int) (*pyreNode, error) {
	s := &pyreSet{}
	ci := fl&reI != 0
	s.neg = p.match('^')
	first := true
	for {
		t, ok := p.get()
		if !ok {
			return nil, pyreErr("unterminated character set")
		}
		if !t.esc && t.c == ']' && !first {
			break
		}
		first = false
		r1, c1, err := p.classItem(t)
		if err != nil {
			return nil, err
		}
		if p.match('-') {
			t2, ok := p.get()
			if !ok {
				return nil, pyreErr("unterminated character set")
			}
			if !t2.esc && t2.c == ']' {
				if c1 != nil {
					s.addCat(c1)
				} else if err := s.addRune(r1, ci); err != nil {
					return nil, err
				}
				if err := s.addRune('-', ci); err != nil {
					return nil, err
				}
				break
			}
			r2, c2, err := p.classItem(t2)
			if err != nil {
				return nil, err
			}
			if c1 != nil || c2 != nil || r2 < r1 {
				return nil, pyreErr("bad character range")
			}
			if err := s.addRange(r1, r2, ci); err != nil {
				return nil, err
			}
			continue
		}
		if c1 != nil {
			s.addCat(c1)
		} else if err := s.addRune(r1, ci); err != nil {
			return nil, err
		}
	}
	return &pyreNode{kind: pkSet, set: s}, nil
}

func (p *pyreParser) until(term rune) (string, error) {
	var b []rune
	for {
		t, ok := p.get()
		if !ok {
			return "", pyreErr("missing %c", term)
		}
		if !t.esc && t.c == term {
			if len(b) == 0 {
				return "", pyreErr("missing group name")
			}
			return string(b), nil
		}
		if t.esc {
			b = append(b, '\\')
		}
		b = append(b, t.c)
	}
}

func pyreIdent(s string) bool {
	for i, c := range s {
		if !(c == '_' || pyreIsASCIILetter(c) || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return s != ""
}

func pyreFlagOf(c rune) (int, bool) {
	switch c {
	case 'i':
		return reI, true
	case 'm':
		return reM, true
	case 's':
		return reS, true
	case 'x':
		return reX, true
	case 'u':
		return pyreFlagU, true
	}
	return 0, false // a, L, t and anything else
}

// inlineFlags parses (?flags) / (?flags-flags:...) after its first char.
func (p *pyreParser) inlineFlags(c rune) (add, del int, global bool, err error) {
	next := func() (rune, error) {
		t, ok := p.get()
		if !ok || t.esc {
			return 0, pyreErr("bad inline flags")
		}
		return t.c, nil
	}
	if c != '-' {
		for {
			f, ok := pyreFlagOf(c)
			if !ok {
				return 0, 0, false, pyreErr("unsupported inline flag %q", c)
			}
			add |= f
			if c, err = next(); err != nil {
				return 0, 0, false, err
			}
			if c == ')' || c == '-' || c == ':' {
				break
			}
		}
	}
	if c == ')' {
		return add &^ pyreFlagU, 0, true, nil
	}
	if c == '-' {
		if c, err = next(); err != nil {
			return 0, 0, false, err
		}
		for {
			f, ok := pyreFlagOf(c)
			if !ok || f == pyreFlagU {
				return 0, 0, false, pyreErr("unsupported inline flag %q", c)
			}
			del |= f
			if c, err = next(); err != nil {
				return 0, 0, false, err
			}
			if c == ':' {
				break
			}
		}
	}
	if c != ':' || add&del != 0 {
		return 0, 0, false, pyreErr("bad inline flags")
	}
	return add &^ pyreFlagU, del, false, nil
}

func (p *pyreParser) group(verbose bool, fl int, atStart bool) (*pyreNode, error) {
	capture, atomic, name := true, false, ""
	add, del, scoped := 0, 0, false
	if p.match('?') {
		t, ok := p.get()
		if !ok || t.esc {
			return nil, pyreErr("unexpected end of pattern")
		}
		switch c := t.c; {
		case c == 'P':
			if p.match('<') {
				n, err := p.until('>')
				if err != nil {
					return nil, err
				}
				if !pyreIdent(n) {
					return nil, pyreErr("bad group name %q", n)
				}
				name = n
			} else if p.match('=') {
				n, err := p.until(')')
				if err != nil {
					return nil, err
				}
				gid, ok := p.names[n]
				if !ok {
					return nil, pyreErr("unknown group name %q", n)
				}
				if !p.closed[gid] {
					return nil, pyreErr("cannot refer to an open group")
				}
				if p.behind > 0 {
					return nil, pyreErr("backreference inside a lookbehind")
				}
				return &pyreNode{kind: pkRef, group: gid, ci: fl&reI != 0}, nil
			} else {
				return nil, pyreErr("unknown extension ?P")
			}
		case c == ':':
			capture = false
		case c == '#':
			for {
				t2, ok := p.get()
				if !ok {
					return nil, pyreErr("missing ), unterminated comment")
				}
				if !t2.esc && t2.c == ')' {
					return nil, nil
				}
			}
		case c == '=' || c == '!' || c == '<':
			behind, neg := false, c == '!'
			if c == '<' {
				t2, ok := p.get()
				if !ok || t2.esc || (t2.c != '=' && t2.c != '!') {
					return nil, pyreErr("unknown extension ?<")
				}
				behind, neg = true, t2.c == '!'
				p.behind++
			}
			body, err := p.parseSub(verbose, fl, false)
			if behind {
				p.behind--
			}
			if err != nil {
				return nil, err
			}
			if !p.match(')') {
				return nil, pyreErr("missing ), unterminated subpattern")
			}
			return &pyreNode{kind: pkLook, behind: behind, neg: neg, kids: []*pyreNode{body}}, nil
		case c == '(':
			cond, err := p.until(')')
			if err != nil {
				return nil, err
			}
			var gid int
			if pyreIdent(cond) {
				g, ok := p.names[cond]
				if !ok {
					return nil, pyreErr("unknown group name %q", cond)
				}
				gid = g
			} else {
				for _, d := range cond {
					if d < '0' || d > '9' {
						return nil, pyreErr("bad character in group name")
					}
				}
				gid, _ = strconv.Atoi(cond)
				if gid < 1 {
					return nil, pyreErr("bad group number")
				}
			}
			if !p.closed[gid] {
				return nil, pyreErr("conditional on a group that is not closed yet")
			}
			if p.behind > 0 {
				return nil, pyreErr("conditional inside a lookbehind")
			}
			yes, err := p.parseSeq(verbose, fl, false)
			if err != nil {
				return nil, err
			}
			var no *pyreNode
			if p.match('|') {
				if no, err = p.parseSeq(verbose, fl, false); err != nil {
					return nil, err
				}
				if p.peekIs('|') {
					return nil, pyreErr("conditional backref with more than two branches")
				}
			}
			if !p.match(')') {
				return nil, pyreErr("missing ), unterminated subpattern")
			}
			return &pyreNode{kind: pkCond, group: gid, kids: []*pyreNode{yes, no}}, nil
		case c == '>':
			capture, atomic = false, true
		default:
			a, d, global, err := p.inlineFlags(c)
			if err != nil {
				return nil, err
			}
			if global {
				if !atStart {
					return nil, pyreErr("global flags not at the start of the expression")
				}
				if a&reX != 0 {
					return nil, pyreErr("inline (?x)")
				}
				p.flags |= a
				return nil, nil
			}
			add, del, scoped, capture = a, d, true, false
		}
	}
	gid := 0
	if capture {
		if p.behind > 0 {
			return nil, pyreErr("capture group inside a lookbehind")
		}
		p.ngroups++
		gid = p.ngroups
		if name != "" {
			if _, dup := p.names[name]; dup {
				return nil, pyreErr("redefinition of group name %q", name)
			}
			p.names[name] = gid
			p.groupNames[gid] = name
		}
	}
	sub, subVerbose := fl, verbose
	if scoped {
		sub = (fl | add) &^ del
		subVerbose = (verbose || add&reX != 0) && del&reX == 0
		sub &^= reX
	}
	body, err := p.parseSub(subVerbose, sub, false)
	if err != nil {
		return nil, err
	}
	if !p.match(')') {
		return nil, pyreErr("missing ), unterminated subpattern")
	}
	n := &pyreNode{kind: pkGroup, group: gid, name: name, kids: []*pyreNode{body}}
	if atomic {
		n.kind = pkAtomic
	}
	if capture {
		p.closed[gid] = true
		p.groupNode[gid] = n
	}
	return n, nil
}

// ---- case-insensitive sets ----------------------------------------------------

// pyreCaseSet is every character CPython's re.IGNORECASE matches against the
// pattern character r (lower(c) == lower(r), plus the ASCII case-fix pairs).
func pyreCaseSet(r rune) ([]rune, error) {
	if r < 0x80 {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if r < 'a' || r > 'z' {
			return []rune{r}, nil
		}
		switch r {
		case 'i':
			return []rune{'I', 'i', 0x130, 0x131}, nil
		case 's':
			return []rune{'S', 's', 0x17F}, nil
		case 'k':
			return []rune{'K', 'k', 0x212A}, nil
		}
		return []rune{r - ('a' - 'A'), r}, nil
	}
	lo := unicode.ToLower(r)
	if r == 0x131 || r == 0x17F || lo == 0x131 || lo == 0x17F {
		return nil, pyreErr("U+%04X under re.IGNORECASE", r)
	}
	if lo < 0x80 {
		return pyreCaseSet(lo)
	}
	out := []rune{r}
	add := func(c rune) {
		if unicode.ToLower(c) != lo {
			return
		}
		for _, x := range out {
			if x == c {
				return
			}
		}
		out = append(out, c)
	}
	add(lo)
	for c := unicode.SimpleFold(r); c != r; c = unicode.SimpleFold(c) {
		add(c)
	}
	for c := unicode.SimpleFold(lo); c != lo; c = unicode.SimpleFold(c) {
		add(c)
	}
	return out, nil
}

func (s *pyreSet) addRune(r rune, ci bool) error {
	if !ci {
		s.ranges = append(s.ranges, pyreRange{r, r})
		return nil
	}
	cs, err := pyreCaseSet(r)
	if err != nil {
		return err
	}
	for _, c := range cs {
		s.ranges = append(s.ranges, pyreRange{c, c})
	}
	return nil
}

func (s *pyreSet) addRange(lo, hi rune, ci bool) error {
	s.ranges = append(s.ranges, pyreRange{lo, hi})
	if !ci {
		return nil
	}
	if hi-lo > 0x20000 {
		return pyreErr("huge case-insensitive range")
	}
	for r := lo; r <= hi; r++ {
		if r < 0x80 {
			if !pyreIsASCIILetter(r) {
				continue
			}
		} else if r != 0x131 && unicode.ToLower(r) == r && unicode.SimpleFold(r) == r {
			continue
		}
		if err := s.addRune(r, true); err != nil {
			return err
		}
	}
	return nil
}

// ---- emitter --------------------------------------------------------------------------

const (
	pyreWordItems  = `0-9A-Z_a-z\p{L}\p{N}`
	pyreDigitItems = `0-9\p{Nd}`
	pyreSpaceItems = `\x{9}-\x{D}\x{1C}-\x{20}\x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`
	pyreWordBound  = `(?:(?<=[` + pyreWordItems + `])(?![` + pyreWordItems + `])|(?<![` + pyreWordItems + `])(?=[` + pyreWordItems + `]))`
	pyreAnyChar    = `[\x{0}-\x{10FFFF}]`
)

type pyreEmitter struct {
	b     strings.Builder
	p     *pyreParser
	refOK map[*pyreNode]bool
}

func pyreClassRune(b *strings.Builder, r rune) {
	if r < 0x80 && (r >= '0' && r <= '9' || pyreIsASCIILetter(r)) {
		b.WriteRune(r)
		return
	}
	fmt.Fprintf(b, `\x{%X}`, r)
}

func pyreLitRune(b *strings.Builder, r rune) {
	switch {
	case r < 0x80 && (r >= '0' && r <= '9' || pyreIsASCIILetter(r) || strings.ContainsRune(" !\"%&',-/:;<=>@]_`}~", r)):
		b.WriteRune(r)
	case r < 0x80 && strings.ContainsRune(`\*+?|{[()^$.#`, r):
		b.WriteByte('\\')
		b.WriteRune(r)
	default:
		fmt.Fprintf(b, `\x{%X}`, r)
	}
}

func pyreNormalize(rs []pyreRange) []pyreRange {
	if len(rs) == 0 {
		return nil
	}
	out := append([]pyreRange(nil), rs...)
	sort.Slice(out, func(i, j int) bool { return out[i].lo < out[j].lo })
	m := out[:1]
	for _, r := range out[1:] {
		last := &m[len(m)-1]
		if r.lo <= last.hi+1 {
			if r.hi > last.hi {
				last.hi = r.hi
			}
			continue
		}
		m = append(m, r)
	}
	return m
}

func pyreItems(rs []pyreRange, s *pyreSet) string {
	var b strings.Builder
	for _, r := range rs {
		pyreClassRune(&b, r.lo)
		if r.hi != r.lo {
			if r.hi > r.lo+1 {
				b.WriteByte('-')
			}
			pyreClassRune(&b, r.hi)
		}
	}
	if s.space {
		b.WriteString(pyreSpaceItems)
	}
	if s.word {
		b.WriteString(pyreWordItems)
	}
	if s.digit {
		b.WriteString(pyreDigitItems)
	}
	return b.String()
}

func pyreEmitSet(b *strings.Builder, s *pyreSet) error {
	if s.any || (s.word && s.notWord) || (s.digit && s.notDigit) || (s.space && s.notSpace) {
		if s.neg {
			b.WriteString("(?!)")
		} else {
			b.WriteString(pyreAnyChar)
		}
		return nil
	}
	rs := pyreNormalize(s.ranges)
	var negs []string
	if s.notWord {
		negs = append(negs, pyreWordItems)
	}
	if s.notDigit {
		negs = append(negs, pyreDigitItems)
	}
	if s.notSpace {
		negs = append(negs, pyreSpaceItems)
	}
	pos := pyreItems(rs, s)
	if len(negs) == 0 {
		if !s.neg && len(rs) == 1 && rs[0].lo == rs[0].hi && !s.word && !s.digit && !s.space {
			pyreLitRune(b, rs[0].lo)
			return nil
		}
		if pos == "" {
			return pyreErr("empty character set")
		}
		b.WriteByte('[')
		if s.neg {
			b.WriteByte('^')
		}
		b.WriteString(pos)
		b.WriteByte(']')
		return nil
	}
	if !s.neg {
		var alts []string
		if pos != "" {
			alts = append(alts, "["+pos+"]")
		}
		for _, n := range negs {
			alts = append(alts, "[^"+n+"]")
		}
		if len(alts) == 1 {
			b.WriteString(alts[0])
		} else {
			b.WriteString("(?>" + strings.Join(alts, "|") + ")")
		}
		return nil
	}
	if len(negs) > 1 {
		return pyreErr("negated class with two negated categories")
	}
	if pos == "" {
		b.WriteString("[" + negs[0] + "]")
	} else {
		b.WriteString("[" + negs[0] + "-[" + pos + "]]")
	}
	return nil
}

// pyreWidth returns the min and max characters n consumes (max < 0: unbounded).
func pyreWidth(n *pyreNode) (int, int) {
	if n == nil {
		return 0, 0
	}
	switch n.kind {
	case pkSet:
		return 1, 1
	case pkGroup, pkAtomic:
		return pyreWidth(n.kids[0])
	case pkRef:
		return 0, -1
	case pkCond:
		a, b := pyreWidth(n.kids[0])
		c, d := pyreWidth(n.kids[1])
		if c < a {
			a = c
		}
		if b >= 0 && (d < 0 || d > b) {
			b = d
		}
		return a, b
	case pkRepeat:
		a, b := pyreWidth(n.kids[0])
		lo := a * n.min
		if b == 0 {
			return lo, 0
		}
		if b < 0 || n.max < 0 {
			return lo, -1
		}
		return lo, b * n.max
	case pkConcat:
		lo, hi := 0, 0
		for _, k := range n.kids {
			a, b := pyreWidth(k)
			lo += a
			if hi >= 0 {
				if b < 0 {
					hi = -1
				} else {
					hi += b
				}
			}
		}
		return lo, hi
	case pkAlt:
		lo, hi := -1, 0
		for _, k := range n.kids {
			a, b := pyreWidth(k)
			if lo < 0 || a < lo {
				lo = a
			}
			if hi >= 0 && (b < 0 || b > hi) {
				hi = b
			}
		}
		return lo, hi
	}
	return 0, 0 // anchors, \b, lookarounds
}

// pyreCaseless: n can only match ASCII non-letters (so a case-insensitive
// backreference to it compares exactly like a case-sensitive one).
func pyreCaseless(n *pyreNode) bool {
	if n == nil {
		return true
	}
	switch n.kind {
	case pkSet:
		s := n.set
		if s.neg || s.any || s.word || s.digit || s.space || s.notWord || s.notDigit || s.notSpace {
			return false
		}
		for _, r := range s.ranges {
			for c := r.lo; c <= r.hi; c++ {
				if c >= 0x80 || pyreIsASCIILetter(c) {
					return false
				}
			}
		}
		return true
	case pkRef:
		return false
	}
	for _, k := range n.kids {
		if !pyreCaseless(k) {
			return false
		}
	}
	return true
}

func (e *pyreEmitter) groupRef(g int) string {
	if nm := e.p.groupNames[g]; nm != "" {
		return nm
	}
	return strconv.Itoa(g)
}

func (e *pyreEmitter) node(n *pyreNode) error {
	b := &e.b
	switch n.kind {
	case pkSet:
		return pyreEmitSet(b, n.set)
	case pkBol:
		if n.multiline {
			b.WriteString(`(?<![^\x{A}])`)
		} else {
			b.WriteString(`\A`)
		}
	case pkEol:
		if n.multiline {
			b.WriteString(`(?=\x{A}|\z)`)
		} else {
			b.WriteString(`(?=\x{A}?\z)`)
		}
	case pkBos:
		b.WriteString(`\A`)
	case pkEos:
		b.WriteString(`\z`)
	case pkWordB:
		b.WriteString(pyreWordBound)
	case pkGroup, pkAtomic:
		switch {
		case n.kind == pkAtomic:
			b.WriteString("(?>")
		case n.group > 0:
			b.WriteString("(?<" + e.groupRef(n.group) + ">")
		default:
			b.WriteString("(?:")
		}
		if err := e.node(n.kids[0]); err != nil {
			return err
		}
		b.WriteByte(')')
	case pkLook:
		if n.behind {
			lo, hi := pyreWidth(n.kids[0])
			if lo != hi {
				return pyreErr("look-behind requires fixed-width pattern")
			}
		}
		switch {
		case n.behind && n.neg:
			b.WriteString("(?<!")
		case n.behind:
			b.WriteString("(?<=")
		case n.neg:
			b.WriteString("(?!")
		default:
			b.WriteString("(?=")
		}
		if err := e.node(n.kids[0]); err != nil {
			return err
		}
		b.WriteByte(')')
	case pkRef:
		if n.ci && !e.refOK[n] && !pyreCaseless(e.p.groupNode[n.group]) {
			return pyreErr("case-insensitive backreference to a group that can hold letters")
		}
		b.WriteString(`\k<` + e.groupRef(n.group) + ">")
	case pkCond:
		b.WriteString("(?(" + e.groupRef(n.group) + ")(?:")
		if err := e.node(n.kids[0]); err != nil {
			return err
		}
		b.WriteByte(')')
		if n.kids[1] != nil {
			b.WriteString("|(?:")
			if err := e.node(n.kids[1]); err != nil {
				return err
			}
			b.WriteByte(')')
		}
		b.WriteByte(')')
	case pkRepeat:
		kid := n.kids[0]
		if lo, _ := pyreWidth(kid); lo == 0 && (n.max < 0 || n.max > 1) {
			return pyreErr("repeat of a sub-pattern that can match the empty string")
		}
		if n.poss {
			b.WriteString("(?>")
		}
		switch kid.kind {
		case pkSet, pkGroup, pkAtomic, pkLook, pkRef, pkCond:
			if err := e.node(kid); err != nil {
				return err
			}
		default:
			b.WriteString("(?:")
			if err := e.node(kid); err != nil {
				return err
			}
			b.WriteByte(')')
		}
		switch {
		case n.max < 0 && n.min == 0:
			b.WriteByte('*')
		case n.max < 0 && n.min == 1:
			b.WriteByte('+')
		case n.max < 0:
			fmt.Fprintf(b, "{%d,}", n.min)
		case n.min == 0 && n.max == 1:
			b.WriteByte('?')
		case n.min == n.max:
			fmt.Fprintf(b, "{%d}", n.min)
		default:
			fmt.Fprintf(b, "{%d,%d}", n.min, n.max)
		}
		if n.lazy {
			b.WriteByte('?')
		}
		if n.poss {
			b.WriteByte(')')
		}
	case pkConcat:
		for i, k := range n.kids {
			if k.kind == pkRef && k.ci && i > 0 && pyreSelfRefIdiom(n.kids[i-1], k.group) {
				e.refOK[k] = true
			}
			if err := e.node(k); err != nil {
				return err
			}
		}
	case pkAlt:
		for i, k := range n.kids {
			if i > 0 {
				b.WriteByte('|')
			}
			if err := e.node(k); err != nil {
				return err
			}
		}
	}
	return nil
}

// pyreSelfRefIdiom: prev is (?=(?P<g>...)), so a backreference to g right
// after it compares the group with the very text it captured.
func pyreSelfRefIdiom(prev *pyreNode, g int) bool {
	if prev.kind != pkLook || prev.behind || prev.neg {
		return false
	}
	body := prev.kids[0]
	if body.kind == pkConcat && len(body.kids) == 1 {
		body = body.kids[0]
	}
	return body.kind == pkGroup && body.group == g
}
