package main

// redact_custom.go: credential_patterns._custom_state() for the cases this
// port can reproduce exactly, so a CLAUDE_CONFIG_DIR install or a custom
// redact-patterns file no longer hands every redacting call to Python.
//
// What is ported (Python names in brackets):
//
//   - the Claude home [runtime_env.claude_home]: an unset CLAUDE_CONFIG_DIR is
//     <home>/.claude; a set one must be an absolute, existing, non-symlink
//     directory that resolves to itself, spelled exactly as the OS spells it
//     (anything else makes Python warn on stderr, expand "~", or print a
//     different path: hand off);
//   - the pattern file location [_resolve_custom_patterns_path]:
//     TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE, else the "env" block of the Claude
//     home's settings.json [runtime_env.settings_env_value], else
//     <home>/token-optimizer/redact-patterns.json;
//   - the load [_load_custom_patterns] when it ends clean: valid JSON, a
//     "patterns" list of at most 200 entries, every entry compiling
//     [_compile_custom_entry] with no rejection, and the safety probe verdicts
//     already cached for this file's hash [_cached_probe_verdicts];
//   - the status file the first _custom_state() call of a process writes
//     [_persist_custom_status].
//
// Everything else hands off to Python (rdCustomLoad returns a reason): a
// rejected entry or any other state.errors line (Python prints each to
// stderr), a failed load (it raises RedactionConfigError), a pattern file
// whose probe verdicts are not cached yet (Python runs its subprocess probe
// once and caches it; the next call is native), an invalid or missing explicit
// file.
//
// A custom pattern is only accepted when pyCompile's translation is exact (see
// pyre.go: constructs whose Python semantics it cannot reproduce, such as
// \B, inline (?x)/(?a)/(?L), \N{...} or empty-body repeats, are errors) and the
// regex is ASCII (the lint's \d and the quantifier syntax then agree with
// Python's). Lookarounds, backreferences, named groups and the `keep` group
// are translated by pyre; possessive quantifiers and atomic groups are
// Python 3.11+ syntax pyre either translates exactly or refuses.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

const (
	rdCustomDefaultLabel = "custom pattern"
	rdCustomMaxFile      = 1_048_576
	rdCustomMaxPatterns  = 200
	rdCustomMaxRegex     = 1000
	rdCustomMaxLabel     = 60
	rdPatternsFile       = "redact-patterns.json"
	rdStatusFile         = "redact-patterns-status.json"
	rdProbeCacheFile     = "redact-probe-cache.json"

	// Why rdCustomLoad cannot answer (also the hand-off reason names).
	rdWhyHome   = "claude_config_dir"
	rdWhyCustom = "custom_redact"
	rdWhyStatus = "redact_status"

	rdPyUnicodeFlag = 32 // re.UNICODE: set on every str pattern
)

// rdBenignSample is credential_patterns._BENIGN_SAMPLE.
const rdBenignSample = "The quick brown fox jumps over the lazy dog while the server hums.\n" +
	"def compute_total(items):\n" +
	"    return sum(item.price for item in items)\n" +
	"See https://docs.example.com/setup for the install guide and notes.\n" +
	"User alice@example.com ran 3 reports at 12:30 and logged off.\n" +
	"warning: retry 2 of 5 in worker-7, elapsed 481 ms\n"

// rdCustomState is a clean load: where the status file goes and the compiled
// patterns, in Python's order.
type rdCustomState struct {
	dir        string // <claude home>/token-optimizer
	source     string // str(path): the pattern file, whether or not it exists
	sha        string // sha256 of the file bytes read; "" = None
	patterns   []rdPattern
	duplicates int
}

// rdCustomLoad is _load_custom_patterns for a clean outcome. why is "" when
// st is exact; otherwise one of the rdWhy* names and Python must run.
func rdCustomLoad() (st *rdCustomState, why string) {
	home, why := rdClaudeHome()
	if why != "" {
		return nil, why
	}
	dir := filepath.Join(home, "token-optimizer")
	path, explicit, ok := rdCustomPath(home)
	if !ok {
		return nil, rdWhyCustom
	}
	st = &rdCustomState{dir: dir, source: path}
	fi, err := os.Stat(path)
	switch {
	case err == nil && fi.Mode().IsRegular():
	case err == nil || os.IsNotExist(err): // is_file() is False
		if explicit {
			return nil, rdWhyCustom // "points to a path that is missing": a failed load
		}
		return st, ""
	default:
		return nil, rdWhyCustom
	}
	if fi.Size() > rdCustomMaxFile {
		return nil, rdWhyCustom
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, rdWhyCustom
	}
	sum := sha256.Sum256(raw)
	st.sha = hex.EncodeToString(sum[:])
	body := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) // decode("utf-8-sig")
	if !utf8.Valid(body) {
		return nil, rdWhyCustom
	}
	data, err := pyJSONLoads(string(body))
	if err != nil {
		return nil, rdWhyCustom
	}
	top, ok := data.(pyObj)
	if !ok {
		return nil, rdWhyCustom
	}
	pv, _ := pyObjGet(top, "patterns")
	entries, ok := pv.([]any)
	if !ok || len(entries) > rdCustomMaxPatterns {
		return nil, rdWhyCustom
	}
	type candidate struct {
		index int
		pat   rdPattern
	}
	var cands []candidate
	type key struct {
		src   string
		flags int
	}
	seen := map[key]bool{}
	builtin := map[key]bool{}
	for _, b := range rdBuiltins {
		builtin[key{b.src, rdPyUnicodeFlag | b.flags}] = true
	}
	for i, entry := range entries {
		p, ok := rdCompileEntry(entry)
		if !ok {
			return nil, rdWhyCustom
		}
		k := key{p.src, p.flags}
		if builtin[k] || seen[k] {
			st.duplicates++
			continue
		}
		seen[k] = true
		cands = append(cands, candidate{i + 1, p})
	}
	if len(cands) > 0 {
		verdicts, ok := rdProbeVerdicts(dir, st.sha)
		if !ok {
			return nil, rdWhyCustom // Python probes and caches once; later calls are native
		}
		for _, c := range cands {
			if v, present := verdicts[c.index]; present && v != nil {
				if s, isStr := v.(string); !isStr || s != "" {
					return nil, rdWhyCustom // rejected by the probe (or not understood)
				}
			}
		}
	}
	for _, c := range cands {
		st.patterns = append(st.patterns, c.pat)
	}
	return st, ""
}

// rdClaudeHome is runtime_env.claude_home() for the cases that print nothing.
func rdClaudeHome() (home, why string) {
	cfg, ok := claudeConfigDir()
	if !ok {
		return "", rdWhyHome
	}
	if cfg != "" {
		// claudeConfigDir compares case-insensitively; Python prints the
		// canonical spelling, so only an exact one is certain.
		if real, err := filepath.EvalSymlinks(cfg); err != nil || real != cfg {
			return "", rdWhyHome
		}
		return cfg, ""
	}
	h := os.Getenv("HOME")
	if runtime.GOOS == "windows" {
		h = os.Getenv("USERPROFILE")
		if strings.ContainsRune(h, '/') {
			return "", rdWhyStatus
		}
	}
	if h == "" || !isAbsClean(h) {
		return "", rdWhyStatus
	}
	return filepath.Join(h, ".claude"), ""
}

// rdCustomPath is _resolve_custom_patterns_path: the file, whether the user
// named it, and ok=false when Python would fail the load, warn, or expand
// something this port does not follow.
func rdCustomPath(home string) (path string, explicit, ok bool) {
	def := filepath.Join(home, "token-optimizer", rdPatternsFile)
	raw := pyStrip(os.Getenv(rdCustomEnv))
	if raw == "" {
		v, sure := rdSettingsEnv(home, rdCustomEnv)
		if !sure {
			return "", false, false
		}
		raw = v
	}
	if raw == "" {
		return def, false, true
	}
	if len(raw) >= 2 && raw[0] == raw[len(raw)-1] && (raw[0] == '"' || raw[0] == '\'') {
		raw = pyStrip(raw[1 : len(raw)-1])
	}
	if raw == "" {
		return def, false, true
	}
	if !rdPlainAbsPath(raw) {
		return "", false, false // "~", "$VAR", "%VAR%", a relative path, odd syntax
	}
	return raw, true, true
}

// rdPlainAbsPath: an absolute path that pathlib prints back unchanged and
// that expanduser/expandvars leave alone.
func rdPlainAbsPath(p string) bool {
	// expanduser only acts on a leading "~" (never on an absolute path);
	// expandvars on "$" and "%".
	if !utf8.ValidString(p) || strings.ContainsAny(p, "$%\x00") || p != filepath.Clean(p) || !filepath.IsAbs(p) {
		return false
	}
	if runtime.GOOS != "windows" {
		return true
	}
	if len(p) < 4 || p[1] != ':' || p[2] != '\\' || !(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		return false
	}
	if strings.ContainsAny(p[2:], "/<>:\"|?*") {
		return false
	}
	last := p[len(p)-1]
	return last != '.' && last != ' '
}

// rdSettingsEnv is runtime_env.settings_env_value(name): sure=false when the
// answer depends on something this port does not reproduce.
func rdSettingsEnv(home, name string) (val string, sure bool) {
	p := filepath.Join(home, "settings.json")
	st, err := os.Stat(p)
	if err != nil {
		return "", os.IsNotExist(err)
	}
	if !st.Mode().IsRegular() || st.Size() > rdCustomMaxFile {
		return "", true
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) {
		return "", true // UnicodeDecodeError, swallowed
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		return "", !errors.Is(err, errPyJSONUnsure)
	}
	obj, ok := v.(pyObj)
	if !ok {
		return "", true
	}
	ev, _ := pyObjGet(obj, "env")
	env, ok := ev.(pyObj)
	if !ok {
		return "", true
	}
	nv, present := pyObjGet(env, name)
	if !present || !pyTruthyAny(nv) {
		return "", true
	}
	s, isStr := nv.(string)
	if !isStr {
		return "", false // str(value): not followed
	}
	return pyStrip(s), true
}

// rdCompileEntry is _compile_custom_entry up to the duplicate check; ok=false
// when Python rejects the entry or this port cannot prove it agrees. The
// pattern's flags field holds Python's pat.flags (UNICODE plus I, M, S).
func rdCompileEntry(entry any) (p rdPattern, ok bool) {
	var regex any
	label, ic := rdCustomDefaultLabel, false
	switch e := entry.(type) {
	case string:
		regex = e
	case pyObj:
		regex, _ = pyObjGet(e, "regex")
		lv, _ := pyObjGet(e, "label")
		label = rdCleanLabel(lv)
		if iv, present := pyObjGet(e, "ignore_case"); present {
			b, isBool := iv.(bool)
			if !isBool {
				return p, false
			}
			ic = b
		}
	default:
		return p, false
	}
	src, isStr := regex.(string)
	if !isStr || pyStrip(src) == "" || utf8.RuneCountInString(src) > rdCustomMaxRegex {
		return p, false
	}
	for i := 0; i < len(src); i++ {
		if src[i] >= 0x80 {
			return p, false // non-ASCII regexes are not followed
		}
	}
	if !utf8.ValidString(label) || strings.ContainsRune(label, 0x130) || pyUnicodeRisky(label) {
		return p, false
	}
	re, flags, err := rdCompileCustom(src, ic)
	if err != nil {
		return p, false
	}
	if m, err := pyreSearchFrom(re, []rune{}, 0, false); err != nil || m != nil {
		return p, false // matches the empty string (or cannot be evaluated)
	}
	if rdRedosLint(src) || rdTooBroad(re) {
		return p, false
	}
	return rdPattern{label: label, src: src, flags: flags, re: re,
		keep: re.GroupNumberFromName("keep") >= 0}, true
}

// rdCompileCustom is re.compile(regex, re.I if ic else 0) through pyre,
// also returning pat.flags (UNICODE plus the effective I, M and S bits).
func rdCompileCustom(regex string, ic bool) (*regexp2.Regexp, int, error) {
	fl := 0
	if ic {
		fl = reI
	}
	src, p, err := pyreTranslate(regex, fl)
	if err != nil {
		return nil, 0, err
	}
	re, err := regexp2.Compile(src, regexp2.None)
	if err != nil {
		return nil, 0, fmt.Errorf("pyre: regexp2 rejected the translation of %q: %w", regex, err)
	}
	if err := pyreCheckGroups(re, p); err != nil {
		return nil, 0, err
	}
	return re, rdPyUnicodeFlag | p.flags&(reI|reM|reS), nil
}

// rdCleanLabel is _clean_label.
func rdCleanLabel(v any) string {
	s, ok := v.(string)
	if !ok {
		return rdCustomDefaultLabel
	}
	var b strings.Builder
	for _, r := range s {
		if r == '[' || r == ']' || r <= 0x1f || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	label := pyStrip(b.String())
	label = pyStrip(pyHead(strings.Join(pyFields(label), " "), rdCustomMaxLabel))
	if label == "" {
		return rdCustomDefaultLabel
	}
	return label
}

// rdTooBroad is _broadness_error != None.
func rdTooBroad(re *regexp2.Regexp) bool {
	sample := []rune(rdBenignSample)
	ms, err := pyreFindAllRunes(re, sample)
	if err != nil {
		return true
	}
	covered, limit := 0, float64(len(sample))*0.5
	for _, m := range ms {
		width := m.Length
		if g := m.GroupByName("keep"); g != nil && len(g.Captures) > 0 {
			width -= g.Length
		}
		if width <= 1 {
			return true
		}
		covered += width
		if float64(covered) > limit {
			return true
		}
	}
	return false
}

// rdProbeVerdicts is _cached_probe_verdicts: the verdicts (candidate index ->
// nil or an error string) cached for this file hash, ok=false when Python would
// not find a complete record.
func rdProbeVerdicts(dir, hash string) (map[int]any, bool) {
	data, err := os.ReadFile(filepath.Join(dir, rdProbeCacheFile))
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		return nil, false
	}
	top, ok := v.(pyObj)
	if !ok {
		return nil, false
	}
	rv, _ := pyObjGet(top, hash)
	rec, ok := rv.(pyObj)
	if !ok {
		return nil, false
	}
	if c, _ := pyObjGet(rec, "complete"); c != true {
		return nil, false
	}
	vv, _ := pyObjGet(rec, "verdicts")
	vm, ok := vv.(pyObj)
	if !ok {
		return nil, false
	}
	out := make(map[int]any, len(vm))
	for _, kv := range vm {
		n, err := strconv.Atoi(kv.k)
		if err != nil || strconv.Itoa(n) != kv.k || n < 0 {
			return nil, false
		}
		out[n] = kv.v
	}
	return out, true
}

// ---- _redos_lint ---------------------------------------------------------------

type rdLintBranch struct {
	first string // "" = None
	empty bool
}

type rdLintFrame struct {
	inner    bool
	branches []rdLintBranch
	first    string // "" = None
	awaiting bool
	empty    bool
}

func rdNewLintFrame() *rdLintFrame { return &rdLintFrame{awaiting: true, empty: true} }

// rdQuantifierAt is _quantifier_at for an ASCII source: the quantifier's
// length (0 = none) and whether it is unbounded.
func rdQuantifierAt(src string, i int) (int, bool) {
	n := len(src)
	if i >= n {
		return 0, false
	}
	switch src[i] {
	case '*', '+', '?':
		j := i + 1
		if j < n && src[j] == '?' {
			j++
		}
		return j - i, src[i] != '?'
	case '{':
		j := i + 1
		d1 := j
		for j < n && src[j] >= '0' && src[j] <= '9' {
			j++
		}
		if j == d1 {
			return 0, false
		}
		comma, d2 := false, 0
		if j < n && src[j] == ',' {
			comma = true
			j++
			s := j
			for j < n && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			d2 = j - s
		}
		if j >= n || src[j] != '}' {
			return 0, false
		}
		j++
		if j < n && src[j] == '?' {
			j++
		}
		return j - i, comma && d2 == 0
	}
	return 0, false
}

// rdRedosLint is _redos_lint != None: true when the lint rejects src.
func rdRedosLint(src string) bool {
	stack := []*rdLintFrame{rdNewLintFrame()}
	i, n := 0, len(src)
	for i < n {
		ch := src[i]
		cur := stack[len(stack)-1]
		switch {
		case ch == '\\':
			if i+1 >= n {
				return false
			}
			nxt := src[i+1]
			if cur.awaiting && strings.IndexByte("AbBZGz", nxt) < 0 {
				if strings.IndexByte("dDsSwW", nxt) >= 0 {
					cur.first = ""
				} else {
					cur.first = string(nxt)
				}
				cur.awaiting, cur.empty = false, false
			}
			i += 2
			continue
		case ch == '[':
			j := i + 1
			if j < n && src[j] == '^' {
				j++
			}
			if j < n && src[j] == ']' {
				j++
			}
			for j < n {
				if src[j] == '\\' {
					j++
				} else if src[j] == ']' {
					break
				}
				j++
			}
			if cur.awaiting {
				cur.first = ""
				cur.awaiting, cur.empty = false, false
			}
			i = min(j+1, n)
			continue
		case ch == '(':
			rest := src[i:]
			if strings.HasPrefix(rest, "(?P=") || strings.HasPrefix(rest, "(?#") {
				end := strings.IndexByte(rest, ')')
				if cur.awaiting && strings.HasPrefix(rest, "(?P=") {
					cur.first = ""
					cur.awaiting, cur.empty = false, false
				}
				if end < 0 {
					i = n
				} else {
					i += end + 1
				}
				continue
			}
			if l := rdInlineFlagsLen(rest); l > 0 {
				i += l
				continue
			}
			switch {
			case strings.HasPrefix(rest, "(?P<"):
				gt := strings.IndexByte(rest, '>')
				if gt < 0 {
					i = n
				} else {
					i += gt + 1
				}
			case strings.HasPrefix(rest, "(?<=") || strings.HasPrefix(rest, "(?<!"):
				i += 4
			case strings.HasPrefix(rest, "(?"):
				j := i + 2
				for j < n && strings.IndexByte("aiLmsux-", src[j]) >= 0 {
					j++
				}
				if j < n && src[j] == ':' {
					i = j + 1
				} else {
					i += 3
				}
			default:
				i++
			}
			stack = append(stack, rdNewLintFrame())
			continue
		case ch == '|':
			cur.branches = append(cur.branches, rdLintBranch{cur.first, cur.empty})
			cur.first = ""
			cur.awaiting, cur.empty = true, true
			i++
			continue
		case ch == ')':
			if len(stack) <= 1 {
				i++
				continue
			}
			done := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			done.branches = append(done.branches, rdLintBranch{done.first, done.empty})
			qlen, unbounded := rdQuantifierAt(src, i+1)
			if qlen == 0 && i+1 < n && src[i+1] == '?' {
				qlen = 1
			}
			if unbounded {
				if done.inner {
					return true
				}
				firsts := map[string]bool{}
				count := 0
				for _, b := range done.branches {
					if b.empty {
						return true
					}
					if b.first != "" {
						count++
						firsts[b.first] = true
					}
				}
				if len(firsts) != count {
					return true
				}
			}
			parent := stack[len(stack)-1]
			if done.inner || qlen > 0 {
				parent.inner = true
			}
			if parent.awaiting {
				parent.first = ""
				parent.awaiting, parent.empty = false, false
			}
			i += 1 + qlen
			continue
		case strings.IndexByte("*+?{", ch) >= 0:
			if qlen, unbounded := rdQuantifierAt(src, i); qlen > 0 {
				if unbounded {
					cur.inner = true
				}
				i += qlen
				continue
			}
		}
		if cur.awaiting {
			if strings.IndexByte("^$.", ch) < 0 {
				cur.first = string(ch)
			} else {
				cur.first = ""
			}
			cur.awaiting, cur.empty = false, false
		}
		i++
	}
	return false
}

// rdInlineFlagsLen is the length of a leading "(?aiLmsux)" (0 = none).
func rdInlineFlagsLen(s string) int {
	if !strings.HasPrefix(s, "(?") {
		return 0
	}
	j := 2
	for j < len(s) && strings.IndexByte("aiLmsux", s[j]) >= 0 {
		j++
	}
	if j > 2 && j < len(s) && s[j] == ')' {
		return j + 1
	}
	return 0
}

// ---- per-process state used by redact ---------------------------------------

var rdCustomMemo struct {
	mu  sync.Mutex
	sig string
	st  *rdCustomState
	why string
	set bool
}

// rdCustomCached is the process-wide _custom_state(): loaded once per
// environment (a different environment, as in tests, loads again).
func rdCustomCached() (*rdCustomState, string) {
	sig := strings.Join([]string{os.Getenv(rdCustomEnv), os.Getenv("CLAUDE_CONFIG_DIR"),
		os.Getenv("USERPROFILE"), os.Getenv("HOME")}, "\x00")
	m := &rdCustomMemo
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.set || m.sig != sig {
		m.st, m.why = rdCustomLoad()
		m.sig, m.set = sig, true
	}
	return m.st, m.why
}

// rdCustomReset forgets the loaded state (tests that rewrite the files).
func rdCustomReset() {
	rdCustomMemo.mu.Lock()
	rdCustomMemo.set = false
	rdCustomMemo.mu.Unlock()
}

// rdStatusBody is json.dumps(payload, indent=2) of _persist_custom_status for
// a clean state (no errors, nothing rejected).
func rdStatusBody(st *rdCustomState, now time.Time) string {
	var b strings.Builder
	b.WriteString("{\n  \"source\": ")
	b.WriteString(rdPyJSONString(st.source))
	b.WriteString(",\n  \"sha256\": ")
	if st.sha == "" {
		b.WriteString("null")
	} else {
		b.WriteString(rdPyJSONString(st.sha))
	}
	b.WriteString(",\n  \"active\": true,\n  \"failure\": null,\n  \"patterns_loaded\": ")
	b.WriteString(strconv.Itoa(len(st.patterns)))
	b.WriteString(",\n  \"entries_rejected\": 0,\n  \"duplicates_skipped\": ")
	b.WriteString(strconv.Itoa(st.duplicates))
	b.WriteString(",\n  \"errors\": [],\n  \"updated_at\": ")
	b.WriteString(rdPyJSONString(rdPyISOUTC(now)))
	b.WriteString("\n}")
	return b.String()
}

// writeRedactStatus mirrors the one side effect of the first
// credential_patterns._custom_state() call of a process:
// _persist_custom_status writes <claude home>/token-optimizer/
// redact-patterns-status.json. It returns false, writing nothing, when it
// cannot be sure of the exact path and content Python would produce; write
// errors are swallowed as in Python. The file is written in text mode
// (Path.write_text), so on Windows every "\n" becomes "\r\n".
func writeRedactStatus(now time.Time) bool {
	st, why := rdCustomLoad()
	if why != "" {
		return false
	}
	body := rdStatusBody(st, now)
	if runtime.GOOS == "windows" {
		body = strings.ReplaceAll(body, "\n", "\r\n")
	}
	if err := os.MkdirAll(st.dir, 0o777); err != nil {
		return true
	}
	tmp := filepath.Join(st.dir, rdStatusFile+".tmp")
	if err := os.WriteFile(tmp, []byte(body), 0o666); err != nil {
		return true
	}
	_ = os.Rename(tmp, filepath.Join(st.dir, rdStatusFile))
	return true
}
