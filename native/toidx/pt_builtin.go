package main

// pt_builtin.go: Grep/Glob results of 4096+ characters (archive_result's
// builtin branch): builtin_tool_compress.maybe_emit_builtin_replacement with
// its session self-disable (archive_verify.verify over the transcript tail),
// the schema-preserving updatedToolOutput, the savings_events row
// (archive_result._log_savings_event) and archive_verify.record.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// ptRawPayload is the PostToolUse payload as read (set by ptNative): the
// builtin replacement re-emits tool_response in its original key order.
var ptRawPayload []byte

type ptBuiltinRegexps struct {
	contentLine, countLine, errWarn *regexp2.Regexp
}

var (
	ptBuiltinOnce sync.Once
	ptBuiltinRe   *ptBuiltinRegexps
)

func ptBuiltinRegex() *ptBuiltinRegexps {
	ptBuiltinOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptBuiltinRegexps{
			contentLine: c(`^((?:[A-Za-z]:)?[^:\n]+):(\d+):(.*)$`, 0),
			countLine:   c(`^((?:[A-Za-z]:)?[^:\n]+):(\d+)\s*$`, 0),
			errWarn: c(`(?:^|\b)(?:error|fatal|warning|warn|panic|exception|traceback|`+
				`permission denied|no such file|timed out|timeout|access denied)\b`, reI),
		}
		if firstErr == nil {
			ptBuiltinRe = r
		}
	})
	return ptBuiltinRe
}

// pyTruthyAny is bool(v) for a parsed JSON value.
func pyTruthyAny(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err != nil || f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case pyObj:
		return len(x) > 0
	}
	return true
}

func pyObjGet(o pyObj, k string) (any, bool) {
	for _, kv := range o {
		if kv.k == k {
			return kv.v, true
		}
	}
	return nil, false
}

// ptPyIntOf is int(v) for a JSON int or bool; ok=false otherwise (or too big).
func ptPyIntOf(v any) (int, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if !pyNumberIsInt(x) {
			return 0, false
		}
		n, err := strconv.Atoi(pyIntRepr(x))
		return n, err == nil
	}
	return 0, false
}

func ptIsPyInt(v any) bool { // isinstance(v, int), bool included
	switch x := v.(type) {
	case bool:
		return true
	case json.Number:
		return pyNumberIsInt(x)
	}
	return false
}

var ptGrepPassthroughKeys = []string{"-A", "-B", "-C", "context", "head_limit", "offset", "A", "B", "C", "after_context", "before_context"}

// ptGrepPassthrough is _has_grep_passthrough_flags: val not in (None, False, 0, "").
func ptGrepPassthrough(ti map[string]any) bool {
	for _, k := range ptGrepPassthroughKeys {
		v, present := ti[k]
		if !present || v == nil {
			continue
		}
		switch x := v.(type) {
		case bool:
			if !x {
				continue
			}
		case string:
			if x == "" {
				continue
			}
		case json.Number:
			if f, err := strconv.ParseFloat(string(x), 64); err == nil && f == 0 {
				continue
			}
		}
		return true
	}
	return false
}

func (b *ptBuiltinRegexps) isErrorOrWarning(vis *ptVisRegexps, line string) bool {
	st := pyStrip(line)
	if st == "" {
		return false
	}
	if ptHasPrefixAny(st, []string{"rg:", "grep:", "Error:", "Warning:", "FATAL:", "ERROR:"}) {
		return true
	}
	return ptIsErrorOrFailureLine(vis, st, false, true) || pySearch(b.errWarn, st) != nil
}

func (b *ptBuiltinRegexps) trimMatch(vis *ptVisRegexps, body string) string {
	n := pyStrLen(body)
	if n <= 160 || b.isErrorOrWarning(vis, body) {
		return body
	}
	return fmt.Sprintf("%s... [trimmed, +%d chars]", pyHead(body, 160), n-160)
}

func ptPassesSavings(orig, rep int, minRatio float64) bool {
	if rep >= orig {
		return false
	}
	saved := orig - rep
	if saved < 200 {
		return false
	}
	return float64(saved)/float64(max(orig, 1)) >= minRatio
}

// ptDigitsRisky: str.isdigit() of s may differ from an ASCII test.
func ptIsDigitStr(s string) (bool, bool) {
	if s == "" {
		return false, true
	}
	ascii := true
	for _, r := range s {
		if r >= 0x80 {
			if unicode.IsNumber(r) {
				return false, false
			}
			ascii = false
		} else if r < '0' || r > '9' {
			ascii = false
		}
	}
	return ascii, true
}

// ptCompressGrepContent is compress_grep_content ("" = None; ok=false: not sure).
func ptCompressGrepContent(b *ptBuiltinRegexps, vis *ptVisRegexps, text string, numFiles int, numMatches *int) (string, bool) {
	if pyStrLen(text) < 4096 || numFiles <= 1 {
		return "", true
	}
	lines := pySplitlines(text)
	if len(lines) < 15 {
		return "", true
	}
	type hit struct{ lno, body string }
	var order []string
	files := map[string][]hit{}
	var errs, bins []string
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		if ln == "--" {
			return "", true
		}
		if strings.HasPrefix(ln, "Binary file ") && strings.Contains(ln, " matches") {
			bins = append(bins, ln)
			continue
		}
		if strings.HasPrefix(ln, "rg:") || strings.HasPrefix(ln, "grep:") {
			errs = append(errs, ln)
			continue
		}
		m := pyMatch(b.contentLine, ln)
		if m == nil {
			return "", true
		}
		f, _, _, _ := pyreGroup(m, 1)
		lno, _, _, _ := pyreGroup(m, 2)
		body, _, _, _ := pyreGroup(m, 3)
		dig, sure := ptIsDigitStr(f)
		if !sure {
			return "", false
		}
		if pyStrip(f) == "" || dig {
			return "", true
		}
		if _, seen := files[f]; !seen {
			order = append(order, f)
		}
		files[f] = append(files[f], hit{lno, body})
	}
	if len(order) <= 1 {
		return "", true
	}
	parsed := 0
	for _, f := range order {
		parsed += len(files[f])
	}
	totalFiles := max(len(order), numFiles)
	totalMatches := parsed
	if numMatches != nil {
		totalMatches = max(parsed, *numMatches)
	}
	out := []string{fmt.Sprintf("[Grep results: %s matches across %s files (all file:line locations preserved; long lines trimmed).]",
		ptThousands(totalMatches), ptThousands(totalFiles))}
	for _, f := range order {
		out = append(out, fmt.Sprintf("%s (%d):", f, len(files[f])))
		for _, h := range files[f] {
			out = append(out, "  "+h.lno+":"+b.trimMatch(vis, h.body))
		}
	}
	out = append(out, bins...)
	if len(errs) > 0 {
		out = append(out, "Errors/warnings:")
		out = append(out, errs...)
	}
	result := strings.Join(out, "\n")
	if !ptPassesSavings(pyStrLen(text), pyStrLen(result), 0.15) {
		return "", true
	}
	return result, true
}

// ptSplitDirBase is _split_dir_base (ok=false = None).
func ptSplitDirBase(path string) (string, string, bool) {
	p := pyStrip(path)
	if p == "" {
		return "", "", false
	}
	sep := "/"
	if strings.Contains(p, `\`) && !strings.Contains(p, "/") {
		sep = `\`
	}
	if i := strings.LastIndex(p, sep); i >= 0 {
		parent, base := p[:i], p[i+1:]
		if base == "" {
			return "", "", false
		}
		if parent == "" {
			return sep, base, true
		}
		return parent + sep, base, true
	}
	return "", p, true
}

// ptCompressGrepCount is compress_grep_count ("" = None; ok=false: not sure).
func ptCompressGrepCount(b *ptBuiltinRegexps, text string) (string, bool) {
	if pyStrLen(text) < 4096 {
		return "", true
	}
	var lines []string
	for _, ln := range pySplitlines(text) {
		if pyStrip(ln) != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) < 15 {
		return "", true
	}
	type item struct {
		base string
		cnt  int
	}
	var order []string
	groups := map[string][]item{}
	var errs []string
	totalFiles, totalMatches := 0, 0
	for _, ln := range lines {
		if strings.HasPrefix(ln, "rg:") || strings.HasPrefix(ln, "grep:") {
			errs = append(errs, ln)
			continue
		}
		m := pyMatch(b.countLine, ln)
		if m == nil {
			return "", true
		}
		g1, _, _, _ := pyreGroup(m, 1)
		g2, _, _, _ := pyreGroup(m, 2)
		prefix, base, ok := ptSplitDirBase(g1)
		if !ok {
			return "", true
		}
		if ok, _ := ptASCIIDigits(g2); !ok {
			return "", false
		}
		cnt, err := strconv.Atoi(g2)
		if err != nil {
			return "", false
		}
		if _, seen := groups[prefix]; !seen {
			order = append(order, prefix)
		}
		groups[prefix] = append(groups[prefix], item{base, cnt})
		totalFiles++
		totalMatches += cnt
	}
	if totalFiles < 15 {
		return "", true
	}
	out := []string{fmt.Sprintf("[Grep counts: %s matches across %s files (%s dirs; all files preserved).]",
		ptThousands(totalMatches), ptThousands(totalFiles), ptThousands(len(order)))}
	for _, p := range order {
		var parts []string
		for _, it := range groups[p] {
			parts = append(parts, fmt.Sprintf("%s:%d", it.base, it.cnt))
		}
		r := strings.Join(parts, ", ")
		if p != "" {
			r = p + " " + r
		}
		out = append(out, r)
	}
	if len(errs) > 0 {
		out = append(out, "Errors/warnings:")
		out = append(out, errs...)
	}
	result := strings.Join(out, "\n")
	if !ptPassesSavings(pyStrLen(text), pyStrLen(result), 0.25) {
		return "", true
	}
	return result, true
}

// ptCompressGlobPaths is compress_glob_paths (nil = None).
func ptCompressGlobPaths(paths []string, totalMatches *int, truncated bool, label string) []string {
	if len(paths) < 15 {
		return nil
	}
	raw := 0
	for _, p := range paths {
		raw += pyStrLen(p) + 1
	}
	if raw < 4096 {
		return nil
	}
	var order []string
	groups := map[string][]string{}
	for _, p := range paths {
		prefix, base, ok := ptSplitDirBase(p)
		if !ok {
			return nil
		}
		if _, seen := groups[prefix]; !seen {
			order = append(order, prefix)
		}
		groups[prefix] = append(groups[prefix], base)
	}
	listed := len(paths)
	note := ptThousands(listed)
	if totalMatches != nil && *totalMatches > listed {
		note = ptThousands(listed) + " of " + ptThousands(*totalMatches)
	}
	trunc := ""
	if truncated {
		trunc = " (truncated)"
	}
	out := []string{fmt.Sprintf("[%s: %s files across %s dirs%s; all paths preserved]", label, note, ptThousands(len(order)), trunc)}
	for _, p := range order {
		j := strings.Join(groups[p], ", ")
		if p != "" {
			j = p + " " + j
		}
		out = append(out, j)
	}
	rep := 0
	for _, ln := range out {
		rep += pyStrLen(ln) + 1
	}
	if !ptPassesSavings(raw, rep, 0.25) {
		return nil
	}
	return out
}

// ptBuiltinTotal reads a total-count field compress_glob_paths compares
// against the listed count: nil/absent = None; ok=false when Python would
// compare a non-int (a float, a str, ...).
func ptBuiltinTotal(v any) (*int, bool) {
	if v == nil {
		return nil, true
	}
	n, ok := ptPyIntOf(v)
	if !ok {
		return nil, false
	}
	return &n, true
}

// ptBuildBuiltinOutput is build_builtin_updated_output: (updated, origChars,
// repChars, built, sure).
func ptBuildBuiltinOutput(tool string, raw pyObj, ti map[string]any, footer string) (pyObj, int, int, bool, bool) {
	b, vis, eg := ptBuiltinRegex(), ptVisRegex(), ptEmitGateRegex()
	if b == nil || vis == nil || eg == nil {
		return nil, 0, 0, false, false
	}
	redact := func(s string) (string, bool) { return redactCredentials(s, false) }
	names := func(v any) ([]string, []string, bool) {
		list, _ := v.([]any)
		var orig, safe []string
		for _, f := range list {
			s, ok := f.(string)
			if !ok {
				return nil, nil, false // str() of a non-str
			}
			r, ok := redact(s)
			if !ok {
				return nil, nil, false
			}
			orig, safe = append(orig, s), append(safe, r)
		}
		return orig, safe, true
	}
	replace := func(k string, v any) pyObj {
		out := append(pyObj(nil), raw...)
		for i := range out {
			if out[i].k == k {
				out[i].v = v
				return out
			}
		}
		return append(out, pyKV{k, v})
	}
	listResult := func(orig, safe, summary []string, feature, gateTool string) (pyObj, int, int, bool, bool) {
		newNames := append(append([]string(nil), summary...), pyStrip(footer))
		origChars, repChars := 0, 0
		for _, f := range orig {
			origChars += pyStrLen(f) + 1
		}
		for _, ln := range newNames {
			repChars += pyStrLen(ln) + 1
		}
		if !ptPassesSavings(origChars, repChars, 0.25) {
			return nil, 0, 0, false, true
		}
		if ptGateOrNone(eg, strings.Join(safe, "\n"), strings.Join(newNames, "\n"), feature, gateTool, "", nil, true) == "" {
			return nil, 0, 0, false, true
		}
		items := make([]any, len(newNames))
		for i, s := range newNames {
			items[i] = s
		}
		up := replace("filenames", items)
		for i := range up {
			if up[i].k == "numFiles" {
				up[i].v = json.Number(strconv.Itoa(len(orig)))
			}
		}
		return up, origChars, repChars, true, true
	}
	switch tool {
	case "Grep":
		if ptGrepPassthrough(ti) {
			return nil, 0, 0, false, true
		}
		mode, _ := pyObjGet(raw, "mode")
		filenames, _ := pyObjGet(raw, "filenames")
		numFilesV, _ := pyObjGet(raw, "numFiles")
		fl, isList := filenames.([]any)
		if !isList || !ptIsPyInt(numFilesV) {
			return nil, 0, 0, false, true
		}
		numFiles, ok := ptPyIntOf(numFilesV)
		if !ok {
			return nil, 0, 0, false, false
		}
		contentV, _ := pyObjGet(raw, "content")
		if content, isStr := contentV.(string); isStr && pyStrLen(content) >= 4096 {
			safeContent, ok := redact(content)
			if !ok {
				return nil, 0, 0, false, false
			}
			var comp string
			var sure bool
			minRatio := 0.15
			if m, _ := mode.(string); m == "count" {
				comp, sure = ptCompressGrepCount(b, safeContent)
				minRatio = 0.25
			} else {
				var nm *int
				if v, _ := pyObjGet(raw, "numMatches"); v != nil {
					n, ok := ptPyIntOf(v)
					if !ok {
						return nil, 0, 0, false, false
					}
					nm = &n
				}
				comp, sure = ptCompressGrepContent(b, vis, safeContent, numFiles, nm)
			}
			if !sure {
				return nil, 0, 0, false, false
			}
			if comp == "" {
				return nil, 0, 0, false, true
			}
			newContent := comp + footer
			origChars, repChars := pyStrLen(content), pyStrLen(newContent)
			if !ptPassesSavings(origChars, repChars, minRatio) {
				return nil, 0, 0, false, true
			}
			if ptGateOrNone(eg, safeContent, newContent, "builtin_grep", "Grep", "", nil, true) == "" {
				return nil, 0, 0, false, true
			}
			return replace("content", newContent), origChars, repChars, true, true
		}
		if len(fl) == 0 {
			return nil, 0, 0, false, true
		}
		orig, safe, ok := names(fl)
		if !ok {
			return nil, 0, 0, false, false
		}
		tf, _ := pyObjGet(raw, "totalFiles")
		var total *int
		if pyTruthyAny(tf) {
			t, ok := ptBuiltinTotal(tf)
			if !ok {
				return nil, 0, 0, false, false
			}
			total = t
		} else {
			total = &numFiles
		}
		summary := ptCompressGlobPaths(safe, total, false, "Grep files")
		if summary == nil {
			return nil, 0, 0, false, true
		}
		return listResult(orig, safe, summary, "builtin_grep", "Grep")
	case "Glob":
		filenames, _ := pyObjGet(raw, "filenames")
		nf, _ := pyObjGet(raw, "numFiles")
		tr, _ := pyObjGet(raw, "truncated")
		dur, _ := pyObjGet(raw, "durationMs")
		fl, isList := filenames.([]any)
		_, trBool := tr.(bool)
		_, durNum := dur.(json.Number)
		_, durBool := dur.(bool)
		if !isList || !ptIsPyInt(nf) || !trBool || !(durNum || durBool) {
			return nil, 0, 0, false, true
		}
		orig, safe, ok := names(fl)
		if !ok {
			return nil, 0, 0, false, false
		}
		tmV, _ := pyObjGet(raw, "totalMatches")
		total, ok := ptBuiltinTotal(tmV)
		if !ok {
			return nil, 0, 0, false, false
		}
		summary := ptCompressGlobPaths(safe, total, tr.(bool), "Glob")
		if summary == nil {
			return nil, 0, 0, false, true
		}
		return listResult(orig, safe, summary, "builtin_glob", "Glob")
	}
	return nil, 0, 0, false, true
}

var ptSemverRe = regexp.MustCompile(`([0-9]+)\.([0-9]+)\.([0-9]+)`)
var ptAIAgentRe = regexp.MustCompile(`claude-code[_-]([0-9]+)\.([0-9]+)\.([0-9]+)`)

// ptVersionSupported is _is_version_supported; ok=false when a version
// string is not plain ASCII (\d and int() accept other digits).
func ptVersionSupported(in map[string]any) (bool, bool) {
	cmp := func(m []string) (bool, bool) {
		var v [3]int
		for i := range 3 {
			n, err := strconv.Atoi(m[i+1])
			if err != nil {
				return false, false
			}
			v[i] = n
		}
		return v[0] > 2 || v[0] == 2 && v[1] >= 1, true
	}
	for _, k := range []string{"CLAUDE_CODE_VERSION", "CLAUDE_VERSION"} {
		raw := pyStrip(os.Getenv(k))
		if raw == "" {
			continue
		}
		if !ptASCII(raw) {
			return false, false
		}
		if m := ptSemverRe.FindStringSubmatch(raw); m != nil {
			return cmp(m)
		}
	}
	if ag := pyStrip(os.Getenv("AI_AGENT")); ag != "" {
		if !ptASCII(ag) {
			return false, false
		}
		if m := ptAIAgentRe.FindStringSubmatch(ag); m != nil {
			return cmp(m)
		}
	}
	for _, k := range []string{"claude_code_version", "version"} {
		raw, ok := in[k].(string)
		if !ok || pyStrip(raw) == "" {
			continue
		}
		if !ptASCII(raw) {
			return false, false
		}
		if m := ptSemverRe.FindStringSubmatch(raw); m != nil {
			return cmp(m)
		}
	}
	return true, true
}

// ptExemptMaybeSet: TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS may add a user glob
// (the built-in exemptions are all mcp__ tools).
func ptExemptMaybeSet() bool {
	if pyStrip(os.Getenv("TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS")) != "" {
		return true
	}
	home, ok := ptClaudeHome()
	if !ok {
		return true
	}
	data, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		return !os.IsNotExist(err)
	}
	return bytes.Contains(data, []byte("TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS")) || bytes.Contains(data, []byte(`\u`))
}

var ptCostRe = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// ptSavingsCostPerMtok is _estimate_savings_cost_per_mtok; ok=false when
// float() or str.lower() might read the environment differently.
func ptSavingsCostPerMtok() (float64, bool) {
	if o := strings.TrimFunc(os.Getenv("TOKEN_OPTIMIZER_COST_PER_MTOK"), isPySpace); o != "" {
		if !ptCostRe.MatchString(o) {
			return 0, false
		}
		if v, err := strconv.ParseFloat(o, 64); err == nil && v > 0 && !math.IsInf(v, 0) {
			return v, true
		} else if err != nil {
			return 0, false
		}
	}
	model := ""
	for _, k := range []string{"CLAUDE_MODEL", "ANTHROPIC_MODEL", "MODEL"} {
		if v := os.Getenv(k); v != "" {
			model = v
			break
		}
	}
	if !ptASCII(model) {
		return 0, false
	}
	model = strings.ToLower(model)
	switch {
	case strings.Contains(model, "fable"):
		return 10.0, true
	case strings.Contains(model, "opus"):
		return 5.0, true
	case strings.Contains(model, "haiku"):
		return 1.0, true
	}
	return 3.0, true
}

const ptSavingsSchema = `
CREATE TABLE IF NOT EXISTS savings_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    event_type TEXT NOT NULL,
    tokens_saved INTEGER NOT NULL DEFAULT 0,
    cost_saved_usd REAL NOT NULL DEFAULT 0.0,
    session_id TEXT,
    detail TEXT
);
`

// ptLogSavingsEvent is archive_result._log_savings_event.
func ptLogSavingsEvent(snap, eventType string, tokens int64, sid, detail string, costPerMtok float64) {
	if tokens <= 0 {
		return
	}
	if pyMkdir(snap, 0o700) != nil || os.Chmod(snap, 0o700) != nil {
		return
	}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := pyConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	chmod := func(p string) {
		if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o600)
		}
	}
	chmod(dbPath)
	if _, err := db.exec("PRAGMA busy_timeout=50"); err != nil {
		return
	}
	if _, err := db.query("PRAGMA journal_mode=WAL"); err != nil {
		return
	}
	if _, err := db.exec("PRAGMA synchronous=NORMAL"); err != nil {
		return
	}
	if err := db.script(ptSavingsSchema); err != nil {
		return
	}
	cost := float64(tokens) * costPerMtok / 1_000_000
	hasOrigin := false
	if rows, err := db.query("PRAGMA table_info(savings_events)"); err == nil {
		cols := map[string]bool{}
		for _, r := range rows {
			if n, ok := r[1].(string); ok {
				cols[n] = true
			}
		}
		hasOrigin = true
		if !cols["origin"] {
			if _, err := db.exec("ALTER TABLE savings_events ADD COLUMN origin TEXT"); err != nil {
				hasOrigin = false
			}
		}
	}
	now := ptPyNowISO(time.Now())
	if hasOrigin {
		_, err = db.exec("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail, origin) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?)", now, eventType, tokens, cost, sid, detail, "local")
	} else {
		_, err = db.exec("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail) "+
			"VALUES (?, ?, ?, ?, ?, ?)", now, eventType, tokens, cost, sid, detail)
	}
	if err != nil || db.commit() != nil {
		return
	}
	for _, suf := range []string{"", "-wal", "-shm"} {
		chmod(dbPath + suf)
	}
}

const ptVerifySchema = "CREATE TABLE IF NOT EXISTS archive_verifications (tool_use_id TEXT, session_id TEXT, event_id INTEGER, " +
	"tool_name TEXT, original_chars INTEGER, pointer_chars INTEGER, transcript_path TEXT, " +
	"logged_at TEXT, verdict TEXT, checked_at TEXT, PRIMARY KEY(session_id, tool_use_id))"

type ptVerdict struct{ tuid, verdict string }

var errPtVerifyAbort = fmt.Errorf("archive_verify: _tail_results raised")

// ptTailResults is archive_verify._tail_results; errPtVerifyAbort when
// Python raises out of it (verify then judges nothing), errPyJSONUnsure
// when this port cannot tell.
func ptTailResults(path string, wanted map[string]bool) (map[string][2]int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errPtVerifyAbort
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, errPtVerifyAbort
	}
	const tail = 16 * 1024 * 1024
	skipFirst := false
	if st.Size() > tail {
		if _, err := f.Seek(st.Size()-tail, io.SeekStart); err != nil {
			return nil, errPtVerifyAbort
		}
		skipFirst = true
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, errPtVerifyAbort
	}
	if skipFirst {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return map[string][2]int{}, nil
		}
		data = data[i+1:]
	}
	found := map[string][2]int{}
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i+1], data[i+1:]
		} else {
			line, data = data, nil
		}
		if !bytes.Contains(line, []byte(`"tool_result"`)) {
			continue
		}
		hit := false
		for t := range wanted {
			if bytes.Contains(line, []byte(t)) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		if bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) || bytes.HasPrefix(line, []byte{0xFF, 0xFE}) || bytes.HasPrefix(line, []byte{0xFE, 0xFF}) ||
			(len(line) >= 4 && (line[0] == 0 || line[1] == 0)) || (len(line) == 2 && (line[0] == 0 || line[1] == 0)) {
			return nil, errPyJSONUnsure // json.detect_encoding picks another codec
		}
		if !utf8.Valid(line) {
			for i := 0; i+1 < len(line); i++ {
				if line[i] == 0xED && line[i+1] >= 0xA0 && line[i+1] <= 0xBF {
					return nil, errPyJSONUnsure // surrogatepass decodes it
				}
			}
			continue
		}
		rec, err := pyJSONLoads(string(line))
		if err == errPyJSONUnsure {
			return nil, err
		}
		if err != nil {
			continue
		}
		obj, isObj := rec.(pyObj)
		if !isObj {
			continue
		}
		msg, _ := pyObjGet(obj, "message")
		var content any
		if pyTruthyAny(msg) {
			mo, ok := msg.(pyObj)
			if !ok {
				return nil, errPtVerifyAbort // AttributeError: .get on a non-dict
			}
			content, _ = pyObjGet(mo, "content")
		}
		blocks, _ := content.([]any)
		for _, bv := range blocks {
			blk, ok := bv.(pyObj)
			if !ok {
				continue
			}
			if t, _ := pyObjGet(blk, "type"); t != "tool_result" {
				continue
			}
			idv, _ := pyObjGet(blk, "tool_use_id")
			switch idv.(type) {
			case []any, pyObj:
				return nil, errPtVerifyAbort // unhashable in a set lookup
			}
			id, isStr := idv.(string)
			if !isStr || !wanted[id] {
				continue
			}
			value, _ := pyObjGet(blk, "content")
			if list, ok := value.([]any); ok {
				var parts []string
				for _, it := range list {
					io, ok := it.(pyObj)
					if !ok {
						continue
					}
					if t, _ := pyObjGet(io, "type"); t != "text" {
						continue
					}
					tv, present := pyObjGet(io, "text")
					if !present {
						tv = ""
					}
					s, ok := tv.(string)
					if !ok {
						return nil, errPtVerifyAbort // join of a non-str
					}
					parts = append(parts, s)
				}
				value = strings.Join(parts, "\n")
			}
			if s, ok := value.(string); ok {
				m := 0
				if strings.Contains(s, "Full result archived") {
					m = 1
				}
				found[id] = [2]int{pyStrLen(s), m}
			}
		}
	}
	return found, nil
}

func ptVerdictFor(length int, marker bool, original, pointer int64) string {
	if marker || math.Abs(float64(length)-float64(pointer)) <= math.Max(100, float64(pointer)*0.1) {
		return "pointer"
	}
	if float64(length) >= 0.9*float64(original) {
		return "full"
	}
	return ""
}

// ptPlanVerify plans archive_verify.verify(trends_db, sid) and the
// rejection query after it: (verdicts to write, rejected, ok).
func ptPlanVerify(snap, sid string) ([]ptVerdict, bool, bool) {
	db, exists := pyConnectRO(filepath.Join(snap, "trends.db"), 500*time.Millisecond)
	if !exists {
		if _, err := os.Lstat(filepath.Join(snap, "trends.db")); err == nil {
			return nil, false, false // there but unreadable
		}
		return nil, false, true
	}
	defer db.close()
	if row, err := db.queryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='archive_verifications'"); err != nil {
		return nil, false, false
	} else if row == nil {
		return nil, false, true
	}
	rows, err := db.query("SELECT tool_use_id, original_chars, pointer_chars, transcript_path FROM archive_verifications"+
		" WHERE session_id=? AND verdict IS NULL ORDER BY logged_at LIMIT ?", sid, int64(50))
	if err != nil {
		return nil, false, false
	}
	var verdicts []ptVerdict
	newFull := map[string]bool{}
	if len(rows) > 0 {
		path, ok := rows[0][3].(string)
		if !ok {
			return nil, false, false
		}
		wanted := map[string]bool{}
		for _, r := range rows {
			id, ok := r[0].(string)
			if !ok {
				return nil, false, false
			}
			wanted[id] = true
		}
		found, err := ptTailResults(path, wanted)
		if err == errPyJSONUnsure {
			return nil, false, false
		}
		if err == nil {
			for _, r := range rows {
				id := r[0].(string)
				f, ok := found[id]
				if !ok {
					continue
				}
				orig, ok1 := r[1].(int64)
				ptr, ok2 := r[2].(int64)
				if !ok1 || !ok2 {
					return nil, false, false
				}
				if v := ptVerdictFor(f[0], f[1] == 1, orig, ptr); v != "" {
					verdicts = append(verdicts, ptVerdict{id, v})
					if v == "full" {
						newFull[id] = true
					}
				}
			}
		}
	}
	row, err := db.queryRow("SELECT 1 FROM archive_verifications WHERE session_id=? AND tool_name IN ('Grep', 'Glob') AND verdict='full' LIMIT 1", sid)
	if err != nil {
		return nil, false, false
	}
	rejected := row != nil
	if !rejected && len(newFull) > 0 {
		trows, err := db.query("SELECT tool_use_id, tool_name FROM archive_verifications WHERE session_id=?", sid)
		if err != nil {
			return nil, false, false
		}
		for _, r := range trows {
			id, _ := r[0].(string)
			tn, _ := r[1].(string)
			if newFull[id] && (tn == "Grep" || tn == "Glob") {
				rejected = true
			}
		}
	}
	return verdicts, rejected, true
}

func ptSafeSidBuiltin(sid string) string {
	if sid == "" {
		sid = "unknown"
	}
	var b strings.Builder
	n := 0
	for _, r := range sid {
		if n == 128 {
			break
		}
		if r < 0x80 && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// ptBuiltinJob is the planned builtin replacement tail.
type ptBuiltinJob struct {
	disabledMarker bool // the marker file exists: return before verify
	verdicts       []ptVerdict
	rejected       bool
	marker         string
	updated        pyObj // nil: build_builtin_updated_output returned None
	tokensSaved    int64
	eventType      string
	detail         string
	cost           float64
	rawTUID        string
	tool           string
	origChars      int
	repChars       int
	transcript     string // "" = falsy
	sid            string
}

// ptPlanBuiltin plans maybe_emit_builtin_replacement; nil job with ok=true
// means it returns before touching anything.
func ptPlanBuiltin(snap string, in map[string]any, tool, key, rawTUID, sid string, charCount int) (*ptBuiltinJob, bool) {
	if v := strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT"))); ptIn(v, "1", "true", "yes", "on") {
		return nil, true
	}
	supported, ok := ptVersionSupported(in)
	if !ok {
		return nil, false
	}
	if !supported {
		return nil, true
	}
	if ptExemptMaybeSet() {
		return nil, false
	}
	j := &ptBuiltinJob{sid: sid, tool: tool, rawTUID: rawTUID}
	j.marker = filepath.Join(snap, "tool-archive", ptSafeSidBuiltin(sid), ".builtin_compress_disabled")
	if isFileFollow(j.marker) {
		j.disabledMarker = true
		return j, true
	}
	if _, err := os.Lstat(j.marker); err == nil {
		return nil, false // a marker that is not a regular file
	}
	verdicts, rejected, ok := ptPlanVerify(snap, sid)
	if !ok {
		return nil, false
	}
	j.verdicts, j.rejected = verdicts, rejected
	if rejected {
		return j, true
	}
	// The ordered tool_response.
	if len(ptRawPayload) == 0 {
		return nil, false
	}
	doc, err := pyJSONLoads(string(ptRawPayload))
	if err != nil {
		return nil, false
	}
	top, ok := doc.(pyObj)
	if !ok {
		return nil, false
	}
	rv, _ := pyObjGet(top, "tool_response")
	raw, isObj := rv.(pyObj)
	if !isObj {
		return j, true // not a dict: build_builtin_updated_output returns None
	}
	ti, _ := in["tool_input"].(map[string]any)
	if ti == nil {
		ti = map[string]any{}
	}
	expand, ok := ptExpandCommand(key)
	if !ok {
		return nil, false
	}
	footer := fmt.Sprintf("\n\n[Full result archived (%s chars) — saved to disk, not lost.\nTo view the full archived result, run in Bash:\n    %s\n]",
		ptThousands(charCount), expand)
	updated, origChars, repChars, built, sure := ptBuildBuiltinOutput(tool, raw, ti, footer)
	if !sure {
		return nil, false
	}
	if !built {
		return j, true
	}
	j.updated, j.origChars, j.repChars = updated, origChars, repChars
	j.tokensSaved = max(0, int64(float64(origChars)/ptCodeCharsPerTok)-int64(float64(repChars)/ptCodeCharsPerTok))
	j.detail = fmt.Sprintf("replaced %s (%s chars -> %s chars)", tool, ptThousands(origChars), ptThousands(repChars))
	j.eventType = map[string]string{"Grep": "builtin_grep", "Glob": "builtin_glob"}[tool]
	if j.tokensSaved > 0 {
		cost, ok := ptSavingsCostPerMtok()
		if !ok {
			return nil, false
		}
		j.cost = cost
		if tp, present := in["transcript_path"]; present && pyTruthy(tp) {
			s, ok := tp.(string)
			if !ok {
				return nil, false
			}
			j.transcript = s
		}
	}
	return j, true
}

// ptRunVerify is archive_verify.verify's writes: _connect creates the table,
// the planned verdicts commit.
func ptRunVerify(snap, sid string, verdicts []ptVerdict) {
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 500*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec("PRAGMA busy_timeout=500"); err != nil {
		return
	}
	if _, err := db.exec(ptVerifySchema); err != nil || len(verdicts) == 0 {
		return
	}
	now := ptPyNowISO(time.Now())
	for _, v := range verdicts {
		if _, err := db.exec("UPDATE archive_verifications SET verdict=?, checked_at=? WHERE session_id=? AND tool_use_id=?",
			v.verdict, now, sid, v.tuid); err != nil {
			return
		}
	}
	_ = db.commit()
}

// ptRunVerifyRecord is archive_verify.record (transcript "" = falsy: no row).
func ptRunVerifyRecord(snap, sid, tuid, tool string, orig, rep int, transcript, detail string) {
	if sid == "" || tuid == "" || transcript == "" {
		return
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 500*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec("PRAGMA busy_timeout=500"); err != nil {
		return
	}
	if _, err := db.exec(ptVerifySchema); err != nil {
		return
	}
	row, err := db.queryRow("SELECT max(id) FROM savings_events WHERE event_type IN ('tool_archive','builtin_grep','builtin_glob') AND session_id=? AND detail=?",
		sid, detail)
	if err != nil {
		return
	}
	var eventID any
	if row != nil {
		eventID = row[0]
	}
	if _, err := db.exec("INSERT OR IGNORE INTO archive_verifications (tool_use_id, session_id, event_id, tool_name, original_chars, "+
		"pointer_chars, transcript_path, logged_at) VALUES (?,?,?,?,?,?,?,?)",
		tuid, sid, eventID, tool, int64(orig), int64(rep), transcript, ptPyNowISO(time.Now())); err != nil {
		return
	}
	_ = db.commit()
}

// run performs the tail; it returns the stdout envelope ("" = none).
func (j *ptBuiltinJob) run(r *ptRun) string {
	if j == nil || j.disabledMarker {
		return ""
	}
	ptRunVerify(r.snap, j.sid, j.verdicts)
	if j.rejected {
		if os.MkdirAll(filepath.Dir(j.marker), 0o777) == nil {
			if os.WriteFile(j.marker, []byte("disabled: host rejected builtin updatedToolOutput"+ptTextNewline()), 0o666) == nil {
				_ = os.Chmod(j.marker, 0o600)
			}
		}
		fmt.Fprintf(r.stderr, "[Token Optimizer] Built-in tool output replacement was rejected by the host in session %s; disabling for the rest of this session.\n", j.sid)
		return ""
	}
	if j.updated == nil {
		return ""
	}
	ptLogSavingsEvent(r.snap, j.eventType, j.tokensSaved, j.sid, j.detail, j.cost)
	if j.tokensSaved > 0 {
		ptRunVerifyRecord(r.snap, j.sid, j.rawTUID, j.tool, j.origChars, j.repChars, j.transcript, j.detail)
	}
	return pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "PostToolUse"}, {"updatedToolOutput", j.updated}}}}, true, false) + "\n"
}
