package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dlclark/regexp2"
)

// Expected results in this file are derived from CPython `re` semantics
// (sre_parse / sre_compile / _sre, Python 3.9+), not from running Python:
// the port's CI is the test. Where CPython documents an example (re.sub,
// re.split, re.findall docs) the documented value is used verbatim.

func pyreMust(t *testing.T, pat string, flags int) *regexp2.Regexp {
	t.Helper()
	re, err := pyCompile(pat, flags)
	if err != nil {
		t.Fatalf("pyCompile(%q, %d): %v", pat, flags, err)
	}
	return re
}

type pyreCase struct {
	pat   string
	flags int
	subj  string
	want  string // matched text (ignored when none)
	none  bool
}

func runPyreCases(t *testing.T, cases []pyreCase) {
	t.Helper()
	for _, c := range cases {
		re := pyreMust(t, c.pat, c.flags)
		m := pySearch(re, c.subj)
		switch {
		case c.none && m != nil:
			t.Errorf("search(%q, flags=%d, %q) = %q, want no match", c.pat, c.flags, c.subj, m.String())
		case !c.none && m == nil:
			t.Errorf("search(%q, flags=%d, %q) = no match, want %q", c.pat, c.flags, c.subj, c.want)
		case !c.none && m.String() != c.want:
			t.Errorf("search(%q, flags=%d, %q) = %q, want %q", c.pat, c.flags, c.subj, m.String(), c.want)
		}
	}
}

// \w is str.isalnum() or "_" (CPython: SRE_UNI_IS_WORD), not .NET's
// L/Mn/Nd/Pc/ZWJ set.
func TestPyreUnicodeWord(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `\w`, subj: "é", want: "é"},
		{pat: `\w`, subj: "́", none: true}, // combining acute (Mn): not alnum
		{pat: `\w`, subj: "²", want: "²"},  // superscript two (No): isdigit()
		{pat: `\w`, subj: "Ⅳ", want: "Ⅳ"},
		{pat: `\w`, subj: "‿", none: true}, // undertie (Pc): not alnum
		{pat: `\w`, subj: "‍", none: true}, // ZWJ
		{pat: `\w`, subj: "_", want: "_"},
		{pat: `\w+`, subj: "áb", want: "a"},
		{pat: `\W`, subj: "́", want: "́"},
		{pat: `[\w]+`, subj: "中文x", want: "中文x"},
	})
}

func TestPyreUnicodeDigitSpace(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `\d`, subj: "٣", want: "٣"},  // Arabic-Indic three (Nd)
		{pat: `\d`, subj: "²", none: true}, // No, not decimal
		{pat: `\d`, subj: "Ⅳ", none: true}, // Nl
		{pat: `\D`, subj: "²", want: "²"},
		{pat: `\s`, subj: "\x1c", want: "\x1c"}, // str.isspace() includes \x1c-\x1f
		{pat: `\s`, subj: "\x1f", want: "\x1f"},
		{pat: `\s`, subj: "\xc2\x85", want: "\xc2\x85"}, // U+0085: str.isspace() is True
		{pat: `\s`, subj: " ", want: " "},
		{pat: `\s`, subj: " ", want: " "},
		{pat: `\s`, subj: "　", want: "　"},
		{pat: `\s`, subj: "​", none: true},
		{pat: `\s`, subj: "᠎", none: true},
		{pat: `\S`, subj: "\x1c", none: true},
		{pat: `[^\s]`, subj: "\x1d", none: true},
	})
}

func TestPyreWordBoundary(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `\bfoo\b`, subj: "éfoo", none: true},
		{pat: `\bfoo\b`, subj: "́foo", want: "foo"},
		{pat: `\bfoo\b`, subj: "foo²", none: true},
		{pat: `\bfoo`, subj: "‿foo", want: "foo"},
		{pat: `\b`, subj: "", none: true},
		{pat: `\bx`, subj: "x", want: "x"},
		{pat: `x\b`, subj: "x-", want: "x"},
	})
}

func TestPyreAnchors(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `a\Z`, subj: "a\n", none: true}, // .NET \Z would match here
		{pat: `a\Z`, subj: "a", want: "a"},
		{pat: `a$`, subj: "a\n", want: "a"},
		{pat: `a$`, subj: "a\n\n", none: true},
		{pat: `a$`, flags: reM, subj: "a\nb", want: "a"},
		{pat: `^b`, flags: reM, subj: "a\nb", want: "b"},
		{pat: `^b`, subj: "a\nb", none: true},
		{pat: `\Ab`, flags: reM, subj: "a\nb", none: true},
		{pat: `.`, subj: "\n", none: true},
		{pat: `.`, flags: reS, subj: "\n", want: "\n"},
		{pat: `.`, subj: "\xc2\x85", want: "\xc2\x85"}, // U+0085: "." excludes only "\n"
		{pat: `.`, subj: "\r", want: "\r"},
		{pat: `a.c`, subj: "a c", want: "a c"},
	})
}

// re.IGNORECASE: lower(c) == lower(p) plus CPython's ASCII case-fix pairs.
func TestPyreIgnoreCase(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `s`, flags: reI, subj: "ſ", want: "ſ"},
		{pat: `S`, flags: reI, subj: "ſ", want: "ſ"},
		{pat: `k`, flags: reI, subj: "K", want: "K"},
		{pat: `i`, flags: reI, subj: "İ", want: "İ"},
		{pat: `i`, flags: reI, subj: "ı", want: "ı"},
		{pat: `I`, flags: reI, subj: "ı", want: "ı"},
		{pat: `[a-z]+`, flags: reI, subj: "KſİıQ", want: "KſİıQ"},
		{pat: `[^a-z]`, flags: reI, subj: "K", none: true},
		{pat: `[^a-z]`, flags: reI, subj: "ſ", none: true},
		{pat: `x`, flags: reI, subj: "X", want: "X"},
		{pat: `é`, flags: reI, subj: "É", want: "É"},
		{pat: `ß`, flags: reI, subj: "ẞ", want: "ẞ"},
		{pat: `(?i:a)b`, subj: "Ab", want: "Ab"},
		{pat: `(?i:a)b`, subj: "AB", none: true},
		{pat: `(?i)ab`, subj: "AB", want: "AB"},
		{pat: `a(?-i:b)`, flags: reI, subj: "AB", none: true},
		{pat: `a(?-i:b)`, flags: reI, subj: "Ab", want: "Ab"},
		{pat: `\bошибка\s*:`, flags: reI, subj: "ОШИБКА: x", want: "ОШИБКА:"},
		{pat: `[\w$]+`, flags: reI, subj: "a$B", want: "a$B"},
	})
}

func TestPyreGroupsAndQuantifiers(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `a{,2}`, subj: "aaa", want: "aa"},
		{pat: `a{,}`, subj: "aaa", want: "aaa"},
		{pat: `a{`, subj: "a{", want: "a{"},
		{pat: `a{}`, subj: "a{}", want: "a{}"},
		{pat: `a{1,2,3}`, subj: "a{1,2,3}", want: "a{1,2,3}"},
		{pat: `x{2}`, subj: "xxx", want: "xx"},
		{pat: `a{2,3}?`, subj: "aaaa", want: "aa"},
		{pat: `[]a]`, subj: "]", want: "]"},
		{pat: `[\]\[]+`, subj: "x[]", want: "[]"},
		{pat: `[a-]`, subj: "-", want: "-"},
		{pat: `[\w-]+`, subj: "é-x", want: "é-x"},
		{pat: `[^\]]+`, subj: "ab]c", want: "ab"},
		{pat: `[\s\S]+`, subj: "a\nb", want: "a\nb"},
		{pat: `[^\W\d]+`, subj: "1ab1", want: "ab"},
		{pat: `[\W\d]+`, subj: "a!1a", want: "!1"},
		{pat: `a(?#comment)b`, subj: "ab", want: "ab"},
		{pat: `(?P<q>")?x(?(q)")`, subj: `"x"`, want: `"x"`},
		{pat: `(?P<q>")?x(?(q)")`, subj: `x"`, want: "x"},
		{pat: `(?P<q>")?x(?(q)"|!)`, subj: `x!`, want: "x!"},
		{pat: `a*+a`, subj: "aaa", none: true},
		{pat: `(?>a+)b`, subj: "aab", want: "aab"},
		{pat: `(?>a|ab)c`, subj: "abc", none: true},
		{pat: `(a)\1`, subj: "xaa", want: "aa"},
		{pat: `(?P<x>a)(?P=x)`, subj: "aa", want: "aa"},
		{pat: `\x41B\101[\103]\0`, subj: "ABAC\x00", want: "ABAC\x00"},
		{pat: `a|`, subj: "b", want: ""},
		{pat: `(?=(?P<t>a+))(?P=t)b`, flags: reI, subj: "AAb", want: "AAb"},
		{pat: `(?=(?P<t>a+))(?P=t)a`, subj: "aaa", none: true},
	})
}

func TestPyreVerbose(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: "a b # comment\n c", flags: reX, subj: "abc", want: "abc"},
		{pat: `[ #]`, flags: reX, subj: " ", want: " "},
		{pat: `a\ b`, flags: reX, subj: "a b", want: "a b"},
		{pat: `a{1, 2}`, flags: reX, subj: "a{1,2}", want: "a{1,2}"},
		{pat: "(?x: a b ) c", subj: "ab c", want: "ab c"},
	})
}

func TestPyreGroupNumbering(t *testing.T) {
	re := pyreMust(t, `(?P<a>x)(y)(?P<b>z)`, 0)
	m := pySearch(re, "xyz")
	if m == nil {
		t.Fatal("no match")
	}
	if g := m.GroupByName("a"); g == nil || g.String() != "x" {
		t.Errorf("group a = %v", g)
	}
	if g := m.GroupByNumber(2); g == nil || g.String() != "y" {
		t.Errorf("group 2 = %v", g)
	}
	if n := re.GroupNumberFromName("b"); n != 3 {
		t.Errorf("group b number = %d, want 3", n)
	}
	re = pyreMust(t, `(x)?(y)`, 0)
	m = pySearch(re, "y")
	if _, _, _, ok := pyreGroup(m, 1); ok {
		t.Errorf("group 1 should be None")
	}
	if s, st, en, ok := pyreGroup(m, 2); !ok || s != "y" || st != 0 || en != 1 {
		t.Errorf("group 2 = %q %d %d %v", s, st, en, ok)
	}
}

func TestPyreMatchFullmatch(t *testing.T) {
	if m := pyMatch(pyreMust(t, `b`, 0), "ab"); m != nil {
		t.Errorf("match(b, ab) should fail")
	}
	if m := pyMatch(pyreMust(t, `a`, 0), "ab"); m == nil || m.String() != "a" {
		t.Errorf("match(a, ab) = %v", m)
	}
	if m := pyFullmatch(pyreMust(t, `a|ab`, 0), "ab"); m == nil || m.String() != "ab" {
		t.Errorf("fullmatch(a|ab, ab) = %v", m)
	}
	if m := pyFullmatch(pyreMust(t, `a`, 0), "ab"); m != nil {
		t.Errorf("fullmatch(a, ab) should fail")
	}
	re := pyreMust(t, `(?<=a)b`, 0)
	if m, err := pyreMatchAt(re, []rune("ab"), 1); err != nil || m == nil || m.Index != 1 {
		t.Errorf("match((?<=a)b, ab, pos=1) = %v %v", m, err)
	}
	if m, err := pyreMatchAt(pyreMust(t, `^b`, 0), []rune("ab"), 1); err != nil || m != nil {
		t.Errorf("^ must not match at pos 1: %v %v", m, err)
	}
}

func TestPyreSubFindallSplit(t *testing.T) {
	// re.sub docs: re.sub('x*', '-', 'abxd') == '-a-b--d-'
	if got := pySub(pyreMust(t, `x*`, 0), "abxd", func(*regexp2.Match) string { return "-" }, 0); got != "-a-b--d-" {
		t.Errorf("sub(x*) = %q", got)
	}
	if got := pySub(pyreMust(t, `a`, 0), "aaa", func(*regexp2.Match) string { return "b" }, 2); got != "bba" {
		t.Errorf("sub count=2 = %q", got)
	}
	var spans [][2]int
	for _, m := range pyFindAll(pyreMust(t, `x*`, 0), "axx") {
		spans = append(spans, [2]int{m.Index, m.Index + m.Length})
	}
	if want := [][2]int{{0, 0}, {1, 3}, {3, 3}}; !reflect.DeepEqual(spans, want) {
		t.Errorf("finditer(x*, axx) = %v, want %v", spans, want)
	}
	splits := []struct {
		pat, s string
		want   []string
	}{
		{`\W+`, "Words, words, words.", []string{"Words", "words", "words", ""}},
		{`(\W+)`, "Words, words, words.", []string{"Words", ", ", "words", ", ", "words", ".", ""}},
		{`\b`, "Words, words, words.", []string{"", "Words", ", ", "words", ", ", "words", "."}},
		{`\W*`, "...words...", []string{"", "", "w", "o", "r", "d", "s", "", ""}},
		{`(\W*)`, "...words...", []string{"", "...", "", "", "w", "", "o", "", "r", "", "d", "", "s", "...", "", "", ""}},
		{`[.!?\n]+`, "One. Two!\nThree", []string{"One", " Two", "Three"}},
	}
	for _, c := range splits {
		if got := pySplit(pyreMust(t, c.pat, 0), c.s); !reflect.DeepEqual(got, c.want) {
			t.Errorf("split(%q, %q) = %q, want %q", c.pat, c.s, got, c.want)
		}
	}
	if got := runeSlice("héllo", 1, 3); got != "él" {
		t.Errorf("runeSlice = %q", got)
	}
}

func TestPyreRejects(t *testing.T) {
	for _, c := range []struct {
		pat   string
		flags int
	}{
		{`\B`, 0},
		{`(?x)a`, 0},
		{`(?a)\w`, 0},
		{`\N{EM DASH}`, 0},
		{`(a*)*`, 0},
		{`(?:a?)+`, 0},
		{`(?<=a+)b`, 0},
		{`(?<=(a))b`, 0},
		{`ı`, reI},
		{`(?i:ſ)`, 0},
		{`(?P<x>a)(?i:(?P=x))`, 0},
		{`a**`, 0},
		{`*a`, 0},
		{`(a`, 0},
		{`a)`, 0},
		{`\q`, 0},
		{`a(?i)b`, 0},
		{`(?(1)a)(b)`, 0},
	} {
		if _, err := pyCompile(c.pat, c.flags); err == nil {
			t.Errorf("pyCompile(%q, %d) succeeded, want an error", c.pat, c.flags)
		}
	}
}

func TestPyreRiskChecks(t *testing.T) {
	for s, want := range map[string]bool{
		"abc": false, "é": false, "中文": false,
		"ſ": true, "K": true, "İ": true, "ı": true,
		"σ": true, "ς": true, "в": true,
	} {
		if got := pyCaseRisky(s); got != want {
			t.Errorf("pyCaseRisky(%q) = %v, want %v", s, got, want)
		}
	}
	for s, want := range map[string]bool{
		"abc": false, "héllo": false, "中文 русский": false, "\U0001F600": false, "Ǆ ą ß": false,
		"Ɤ": true, "\U00010400": true, "͸": true, "a\xffb": true, "\U00020000": true,
	} {
		if got := pyUnicodeRisky(s); got != want {
			t.Errorf("pyUnicodeRisky(%q) = %v, want %v", s, got, want)
		}
	}
}

// Every pattern the PostToolUse port uses must translate (these are the
// Python sources verbatim).
func TestPyreProjectPatternsCompile(t *testing.T) {
	pats := []struct {
		src   string
		flags int
	}{
		// context_intel.py
		{`(?:^|[\s\"':=])(/[\w./-]{3,120}(?:\.\w{1,10})?)`, reM},
		{`^.*(?:error|Error|ERROR|FAIL|FAILED|panic|exception|Exception` +
			`|TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError` +
			`|SyntaxError|RuntimeError|AttributeError|NameError|OSError` +
			`|FileNotFoundError|PermissionError|ConnectionError` +
			`|traceback|Traceback).*$`, reM},
		{`^.*(?:warning|Warning|WARNING|WARN|deprecated|DEPRECATED).*$`, reM},
		{`(TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError` +
			`|SyntaxError|RuntimeError|AttributeError|NameError|OSError` +
			`|FileNotFoundError|PermissionError|ConnectionError` +
			`|Error|FAIL|FAILED|panic|exception|Exception` +
			`|warning|Warning|WARNING|WARN|deprecated)`, 0},
		{`[^A-Za-z0-9._:/-]`, 0},
		{`\b(chose|decided|because|instead of|went with|going with|switched to|` +
			`prefer|better to|should use|will use|picking|opting for|let\'s use|` +
			`using .+ over|settled on|sticking with)\b`, reI},
		{`[.!?\n]+`, 0},
		// activity_tracker.py
		{`\b(?:systemctl|nginx|docker|kubectl|service|daemon|launchctl` +
			`|brew|apt|apt-get|yum|dnf|pacman)\b`, 0},
		{`\bgit\s+(?:push|pull|merge|rebase|cherry-pick|tag)\b`, 0},
		{`\b(?:pip|npm|pnpm|yarn|bun|cargo|go)\s+(?:install|add|update|upgrade)\b`, 0},
		// thrash_guard.py
		{`^[a-zA-Z0-9_-]+$`, 0},
		{`<<-?\s*['\"]?(\w+)['\"]?`, 0},
		{`\n(\w+)(?=\n|$)`, 0},
		{`^\s*(?:error|fatal)\s*:\s*[-+]?[\d.]+(?:e[-+]?\d+)?\s*$`, reI},
		{`^\s*(?:(?:error|fatal|traceback|failed|panic|fehler|erreur|errore)\b|[^\n]+:\d+(?::\d+)?:\s*(?:fatal\s+)?error\b)`, reI},
		// bash_compress._ERROR_STDERR_PATTERNS (thrash_guard imports them)
		{`\berror\s*:`, reI}, {`\bfatal\s*:`, reI}, {`\bpanic\s*:`, reI},
		{`\bFAILED\b`, 0}, {`\bTraceback\b`, 0},
		{`\bfehler\s*:`, reI}, {`\berreur\s*:`, reI}, {`\berrore\s*:`, reI},
		{`\bошибка\s*:`, reI},
		{`错误\s*[:：]`, 0}, {`錯誤\s*[:：]`, 0}, {`エラー\s*[:：]`, 0}, {`오류\s*[:：]`, 0},
	}
	for _, p := range pats {
		if _, err := pyCompile(p.src, p.flags); err != nil {
			t.Errorf("pyCompile(%q): %v", p.src, err)
		}
	}
	if _, err := rdEngineGet(); err != nil {
		t.Fatalf("redaction patterns: %v", err)
	}
}

func TestPyreProjectPatternSemantics(t *testing.T) {
	runPyreCases(t, []pyreCase{
		{pat: `^.*(?:error|Error|traceback).*$`, flags: reM, subj: "ok\nboom error here\nnext", want: "boom error here"},
		{pat: `<<-?\s*['\"]?(\w+)['\"]?`, subj: "cat <<'EOF'\n", want: "<<'EOF'"},
		{pat: `\n(\w+)(?=\n|$)`, subj: "a\nEOF", want: "\nEOF"},
		{pat: `^\s*(?:error|fatal)\s*:\s*[-+]?[\d.]+(?:e[-+]?\d+)?\s*$`, flags: reI, subj: "Error: 1.5e-3", want: "Error: 1.5e-3"},
		{pat: `^\s*(?:(?:error|fatal|traceback|failed|panic|fehler|erreur|errore)\b|[^\n]+:\d+(?::\d+)?:\s*(?:fatal\s+)?error\b)`,
			flags: reI, subj: "foo.c:12:3: error: x", want: "foo.c:12:3: error"},
		{pat: `\bgit\s+(?:push|pull|merge|rebase|cherry-pick|tag)\b`, subj: "git  push origin", want: "git  push"},
		{pat: `\b(?:pip|npm|pnpm|yarn|bun|cargo|go)\s+(?:install|add|update|upgrade)\b`, subj: "run pnpm add x", want: "pnpm add"},
		{pat: `\b(chose|decided|let\'s use)\b`, flags: reI, subj: "We DECIDED to", want: "DECIDED"},
		{pat: `\b(chose|decided|let\'s use)\b`, flags: reI, subj: "Let's use it", want: "Let's use"},
	})
	re := pyreMust(t, `(?:^|[\s\"':=])(/[\w./-]{3,120}(?:\.\w{1,10})?)`, reM)
	m := pySearch(re, "see /usr/local/bin now")
	if m == nil {
		t.Fatal("_PATH_RE: no match")
	}
	if s, _, _, ok := pyreGroup(m, 1); !ok || s != "/usr/local/bin" {
		t.Errorf("_PATH_RE group 1 = %q", s)
	}
	if !strings.Contains(re.String(), `\p{L}`) {
		t.Errorf("\\w was not translated to an explicit class: %s", re.String())
	}
}
