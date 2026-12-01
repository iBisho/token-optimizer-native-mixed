package main

// pt_quality_parse.go: the transcript parser of the due quality tick (slice
// B2, posttool-spec.md section 13), ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py:
// _parse_jsonl_for_quality (465-793) with its recovery tracker
// (_rec_track_tool_use / _rec_track_tool_result / _finalize_compaction_boundary
// / _recovery_window_metrics, 290-462), _hook_payload_text (275),
// _extract_user_text (128), _extract_tool_result_text and
// _tool_result_looks_failed (1942-1968), runtime._context_usage /
// _valid_context_usage / _context_token_count / _safe_int, and
// quality_checkpoint.save / restore / lines / ParseFailure.
//
// Read-only. It fills ptQualityData (pt_quality_score.go) and builds the
// "_quality_checkpoint" dict exactly as Python stores it in the quality cache.
// Whatever Python would crash on (a TypeError the parser does not catch,
// aborting the tick) or decode differently (invalid UTF-8 under
// errors="replace", JSON pyJSONLoads cannot judge, non-str ids and paths)
// panics with ptQUnsure: the whole tick goes to Python.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	ptQLineBytes       = 16 * 1024 * 1024 // transcript_stream.LINE_BYTES
	ptQLargeBytes      = 96 * 1024 * 1024 // transcript_stream.LARGE_BYTES
	ptQRecWindowCalls  = 20               // _RECOVERY_WINDOW_CALLS
	ptQRecMinMatched   = 10               // _RECOVERY_MIN_MATCHED_CALLS
	ptQRecPendingMax   = 100_000          // _RECOVERY_PENDING_MAX
	ptQRecEventsKept   = 40               // _RECOVERY_EVENTS_KEPT
	ptQCompletedMaxLen = 25
	ptQRecentSigsLen   = 50
)

var (
	ptQDecisionRe = mustPy(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
		`prefer|better to|should use|will use|picking|opting for|let's use|`+
		`using .+ over|settled on|sticking with)\b`, reI)
	ptQLoopNoticeRe    = mustPy(`\[Token Optimizer\] (?:Retry loop:|Loop:)`, 0)
	ptQRestoreNoticeRe = mustPy(`\[Token Optimizer\] Post-compact recovery \(`, 0)
	ptQCaptureNoticeRe = mustPy(`Captured .{0,70}checkpoint`, reI)
	ptQExitCodeRe      = mustPy(`(?:Exit code|exited with (?:code|status)|Process exited with code)\s*:?\s*([1-9]\d*)`, reI)
	ptQExpandRe        = mustPy(`(?:measure\.py|token.optimizer)[\s\S]{0,150}\bexpand\b|\bexpand\s+(?:toolu_|exec-|[a-f0-9]{12,})`, 0)
	ptQTestRunnerRe    = mustPy(`(?:\bpytest\b|\bunittest\b|\b(?:npm|pnpm|yarn|bun|cargo|go)\s+(?:run\s+)?test\b|\bnode\s+[^\n]*--test\b)`, 0)
	ptQToolFailureRe   = mustPy(`(`+
		`\btraceback\b|\bexception\b|\bfailed\b|\bfailure\b|\bfatal:|\berror:|`+
		`\bpermission denied\b|\bno such file or directory\b|\bcommand not found\b|`+
		`\bexit (?:code|status) [2-9]\d*\b|\bexited with code [2-9]\d*\b|\breturned non-zero\b|`+
		`\breturncode [2-9]\d*\b|\btimed out\b|\bsyntaxerror\b|\btypeerror\b|\bvalueerror\b|`+
		`\bassertionerror\b|\bnpm err!|\btests? failed\b`+
		`)`, reI)
	ptQToolSuccessCountRe = mustPy(`\b(?:0 failed|0 failures|0 errors|no failures|no errors)\b`, reI)
	ptQToolNonzeroFailRe  = mustPy(`\b[1-9]\d*\s+(?:failed|failures|errors)\b`, reI)
)

var ptQHookTextKeys = []string{"text", "content", "stdout", "systemMessage",
	"additionalContext", "hookSpecificOutput", "attachment", "message", "payload"}

// ---- small Python helpers ----------------------------------------------------------

// ptQOMap is a dict with str keys in insertion order (pop then re-insert
// moves a key to the end, as in Python).
type ptQOMap[V any] struct {
	keys []string
	vals []V
	live []bool
	pos  map[string]int
	n    int
}

func newPtQOMap[V any]() *ptQOMap[V] { return &ptQOMap[V]{pos: map[string]int{}} }

func (m *ptQOMap[V]) get(k string) (V, bool) {
	if i, ok := m.pos[k]; ok {
		return m.vals[i], true
	}
	var z V
	return z, false
}

func (m *ptQOMap[V]) set(k string, v V) {
	if i, ok := m.pos[k]; ok {
		m.vals[i] = v
		return
	}
	m.pos[k] = len(m.keys)
	m.keys = append(m.keys, k)
	m.vals = append(m.vals, v)
	m.live = append(m.live, true)
	m.n++
}

func (m *ptQOMap[V]) pop(k string) (V, bool) {
	i, ok := m.pos[k]
	if !ok {
		var z V
		return z, false
	}
	delete(m.pos, k)
	m.live[i] = false
	m.n--
	v := m.vals[i]
	var z V
	m.vals[i] = z
	return v, true
}

func (m *ptQOMap[V]) each(fn func(k string, v V)) {
	for i, k := range m.keys {
		if m.live[i] {
			fn(k, m.vals[i])
		}
	}
}

// ptQPyStr is str(v) for a decoded JSON value (repr for containers).
func ptQPyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ptQPyRepr(v)
}

// ptQPyRepr is repr(v) for a decoded JSON value.
func ptQPyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return pyReprStr(x)
	case float64:
		return pyFloatStr(x)
	case json.Number:
		if pyNumberIsInt(x) {
			return pyIntRepr(x)
		}
		return pyFloatStr(pyFloatOf(x))
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = ptQPyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = pyReprStr(kv.k) + ": " + ptQPyRepr(kv.v)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	ptQFail("repr of an unexpected type")
	return ""
}

// ptQGetStr is d.get(key, def) required to be a str (anything else makes
// Python's str operations raise).
func ptQGetStr(o pyObj, key, def string) string {
	v, ok := pyObjGet(o, key)
	if !ok {
		return def
	}
	s, isStr := v.(string)
	if !isStr {
		ptQFail("non-str " + key)
	}
	return s
}

// ptQLen is len(v) for a str, list or dict (anything else raises TypeError).
func ptQLen(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(pyStrLen(x))
	case []any:
		return int64(len(x))
	case pyObj:
		return int64(len(x))
	}
	ptQFail("len() of a non-sized value")
	return 0
}

// ptQWordCount is len(s.split()).
func ptQWordCount(s string) int { return len(strings.FieldsFunc(s, isPySpace)) }

// ptQDumpsCompactSorted is json.dumps(v, sort_keys=True, ensure_ascii=False,
// separators=(",", ":")).
func ptQDumpsCompactSorted(v any) string {
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			b.WriteByte('[')
			for i, e := range x {
				if i > 0 {
					b.WriteByte(',')
				}
				walk(e)
			}
			b.WriteByte(']')
		case pyObj:
			kvs := append(pyObj(nil), x...)
			sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].k < kvs[j].k })
			b.WriteByte('{')
			for i, kv := range kvs {
				if i > 0 {
					b.WriteByte(',')
				}
				pyDumpStr(&b, kv.k, false)
				b.WriteByte(':')
				walk(kv.v)
			}
			b.WriteByte('}')
		default:
			pyDumpTo(&b, v, false, true)
		}
	}
	walk(v)
	return b.String()
}

// ptQSafeInt is runtime._safe_int: int(float(value or 0)), 0 on
// TypeError/ValueError/OverflowError.
func ptQSafeInt(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	if s, ok := v.(string); ok {
		f, valid, sure := pyParseFloatStr(s)
		if !sure {
			ptQFail("float() of an unusual str")
		}
		if !valid {
			return 0
		}
		return ptQTruncFloat(f)
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return 0
	}
	return ptQTruncFloat(f)
}

// ptQTruncFloat is int(f) for _safe_int: inf/nan raise (0 there); values
// beyond int64 are refused (Python keeps the big int).
func ptQTruncFloat(f float64) int64 {
	if f != f || f-f != 0 {
		return 0 // nan: ValueError, inf: OverflowError
	}
	if f >= 9.2e18 || f <= -9.2e18 {
		ptQFail("int() beyond int64")
	}
	return pyTruncInt(f)
}

// ---- usage (runtime.py) ----------------------------------------------------------------

// ptQValidContextUsage is runtime._valid_context_usage.
func ptQValidContextUsage(u pyObj) bool {
	var values []any
	for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v, ok := pyObjGet(u, k); ok {
			values = append(values, v)
		}
	}
	if ptQSafeInt(ptQGet(u, "cache_creation_input_tokens", nil)) == 0 {
		nestedV := ptQGet(u, "cache_creation", pyObj{})
		nested, ok := nestedV.(pyObj)
		if !ok {
			return false
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			if v, ok := pyObjGet(nested, k); ok {
				values = append(values, v)
			}
			if _, ok := pyObjGet(u, k); !ptQTruthy(ptQGet(nested, k, nil)) && ok {
				values = append(values, ptQGet(u, k, nil))
			}
		}
	}
	for _, v := range values {
		if s, ok := v.(string); ok {
			f, valid, sure := pyParseFloatStr(s)
			if !sure {
				ptQFail("float() of an unusual str")
			}
			if !valid {
				return false
			}
			if !(f-f == 0) || f < 0 {
				return false
			}
			continue
		}
		switch x := v.(type) {
		case nil, []any, pyObj:
			return false
		case json.Number:
			if pyNumberIsInt(x) {
				var z big.Int
				z.SetString(string(x), 10)
				if z.Sign() < 0 {
					return false
				}
				if z.BitLen() > 1023 {
					return false // OverflowError
				}
				continue
			}
		}
		f, st := pyFloatAny(v)
		if st != pyFloatOK || !(f-f == 0) || f < 0 {
			return false
		}
	}
	return true
}

// ptQContextTokenCount is runtime._context_token_count.
func ptQContextTokenCount(v any) int64 {
	u, ok := v.(pyObj)
	if !ok {
		return 0
	}
	creation := ptQSafeInt(ptQGet(u, "cache_creation_input_tokens", nil))
	if creation == 0 {
		nested, ok := ptQGet(u, "cache_creation", nil).(pyObj)
		if !ok {
			nested = pyObj{}
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			x := ptQGet(nested, k, nil)
			if !ptQTruthy(x) {
				x = ptQGet(u, k, nil)
			}
			creation = ptQAddInt(creation, ptQSafeInt(x))
		}
	}
	return ptQAddInt(ptQAddInt(ptQSafeInt(ptQGet(u, "input_tokens", nil)), ptQSafeInt(ptQGet(u, "cache_read_input_tokens", nil))), creation)
}

func ptQAddInt(a, b int64) int64 {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		ptQFail("int overflow")
	}
	return s
}

// ptQContextUsage is runtime._context_usage.
func ptQContextUsage(u pyObj) any {
	if its, ok := ptQGet(u, "iterations", nil).([]any); ok {
		for i := len(its) - 1; i >= 0; i-- {
			it, ok := its[i].(pyObj)
			if !ok || ptQGet(it, "type", nil) != "message" {
				continue
			}
			if ptQValidContextUsage(it) && ptQContextTokenCount(it) > 0 {
				return it
			}
			break
		}
	}
	return u
}

// ---- record text ---------------------------------------------------------------------

// ptQExtractUserText is _extract_user_text.
func ptQExtractUserText(rec pyObj) string {
	msg := ptQGet(rec, "message", pyObj{})
	switch m := msg.(type) {
	case pyObj:
		switch c := ptQGet(m, "content", "").(type) {
		case string:
			return c
		case []any:
			return ptQJoinBlockTexts(c)
		}
	case string:
		return m
	}
	return ""
}

// ptQJoinBlockTexts is " ".join(b.get("text", "") if isinstance(b, dict)
// else str(b) for b in blocks).
func ptQJoinBlockTexts(blocks []any) string {
	parts := make([]string, len(blocks))
	for i, b := range blocks {
		if d, ok := b.(pyObj); ok {
			parts[i] = ptQGetStr(d, "text", "")
		} else {
			parts[i] = ptQPyStr(b)
		}
	}
	return strings.Join(parts, " ")
}

// ptQToolResultText is _extract_tool_result_text.
func ptQToolResultText(block pyObj) string {
	rc := ptQGet(block, "content", "")
	if l, ok := rc.([]any); ok {
		return ptQJoinBlockTexts(l)
	}
	return ptQPyStr(rc)
}

// ptQToolResultLooksFailed is _tool_result_looks_failed.
func ptQToolResultLooksFailed(block pyObj, text string) bool {
	if v, _ := pyObjGet(block, "is_error"); v == true {
		return true
	}
	t := pyStrip(text)
	if t == "" {
		return false
	}
	if pySearch(ptQToolSuccessCountRe, t) != nil && pySearch(ptQToolNonzeroFailRe, t) == nil {
		return false
	}
	return pySearch(ptQToolFailureRe, pyHead(t, 2000)) != nil
}

// ptQHookPayloadText is _hook_payload_text(node, depth).
func ptQHookPayloadText(node any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch x := node.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, v := range x {
			parts[i] = ptQHookPayloadText(v, depth+1)
		}
		return strings.Join(parts, "\n")
	case pyObj:
		var parts []string
		for _, k := range ptQHookTextKeys {
			if v, ok := pyObjGet(x, k); ok {
				parts = append(parts, ptQHookPayloadText(v, depth+1))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// ---- recovery tracker -------------------------------------------------------------------

// ptQCall is one tracked tool call (a dict shared by several tracker
// collections in Python; one pointer here).
type ptQCall struct {
	id               string
	line, seg        int64
	ts               any
	name, sig        string
	editVersion      int64
	testRunner       bool
	read, reread     int64
	rereadUnchanged  int64
	repeat           int64
	repeatAfterError int64
	expand           int64
	resultLine       any // None or int
	resultTS         any // None or the result record's timestamp
	errorN           int64
	shellNonzero     int64
	testErrorEdited  bool // the key exists (always True when set)
}

func (c *ptQCall) py() pyObj {
	o := pyObj{{"id", c.id}, {"line", c.line}, {"seg", c.seg}, {"ts", c.ts}, {"name", c.name},
		{"sig", c.sig}, {"edit_version", c.editVersion}, {"test_runner", c.testRunner},
		{"read", c.read}, {"reread", c.reread}, {"reread_unchanged", c.rereadUnchanged},
		{"repeat", c.repeat}, {"repeat_after_error", c.repeatAfterError}, {"expand", c.expand},
		{"result_line", c.resultLine}, {"result_ts", c.resultTS},
		{"error", c.errorN}, {"shell_nonzero", c.shellNonzero}}
	if c.testErrorEdited {
		o = append(o, pyKV{"test_error_edited", true})
	}
	return o
}

// ptQOpen is the open boundary dict (before _finalize_compaction_boundary).
type ptQOpen struct {
	boundaryID        string
	ordinal, line     int64
	ts                any
	trigger           any
	preTokens         any
	postTokens        any
	hostVersion       any
	model             any // None or str
	preSeg            int64
	preSegCalls       int64
	preTail           []*ptQCall
	postSegCalls      int64
	postCalls         []*ptQCall
	restoreTranscript bool
	restoreLine       any // None or int
	captureNotice     bool
	windowData        bool
}

func ptQCallList(cs []*ptQCall) []any {
	out := make([]any, len(cs))
	for i, c := range cs {
		out[i] = c.py()
	}
	return out
}

func (b *ptQOpen) py() pyObj {
	return pyObj{{"boundary_id", b.boundaryID}, {"ordinal", b.ordinal}, {"line", b.line}, {"ts", b.ts},
		{"trigger", b.trigger}, {"pre_tokens", b.preTokens}, {"post_tokens", b.postTokens},
		{"host_version", b.hostVersion}, {"model", b.model}, {"pre_seg", b.preSeg},
		{"pre_seg_calls", b.preSegCalls}, {"pre_tail", ptQCallList(b.preTail)},
		{"post_seg_calls", b.postSegCalls}, {"post_calls", ptQCallList(b.postCalls)},
		{"restore_transcript", b.restoreTranscript}, {"restore_line", b.restoreLine},
		{"capture_notice", b.captureNotice}, {"window_data", b.windowData}}
}

type ptQNotice struct {
	seg  int64
	kind string
	line int64
}

// ptQRec is the parser's _rec dict.
type ptQRec struct {
	pending      *ptQOMap[*ptQCall]
	completed    []*ptQCall // deque(maxlen=25)
	seg          int64
	segCompleted int64
	segIssued    int64
	recentSigs   []string // deque(maxlen=50)
	latestSig    *ptQOMap[*ptQCall]
	readVersions *ptQOMap[int64]
	versions     *ptQOMap[int64] // Counter
	boundaries   []pyObj
	open         *ptQOpen
	notices      []ptQNotice
	hookseen     []string // set of tuples, in insertion order (Python's order is hash-random)
	hookKeys     map[string][]any
}

func newPtQRec() *ptQRec {
	return &ptQRec{pending: newPtQOMap[*ptQCall](), latestSig: newPtQOMap[*ptQCall](),
		readVersions: newPtQOMap[int64](), versions: newPtQOMap[int64](), hookKeys: map[string][]any{}}
}

func (r *ptQRec) hookAdd(key []any) bool {
	k := ptQDumpsCompactSorted(key)
	if _, seen := r.hookKeys[k]; seen {
		return false
	}
	r.hookKeys[k] = key
	r.hookseen = append(r.hookseen, k)
	return true
}

// py is json.loads(json.dumps(rec)) (the checkpoint snapshot).
func (r *ptQRec) py() pyObj {
	pending := pyObj{}
	r.pending.each(func(k string, c *ptQCall) { pending = append(pending, pyKV{k, c.py()}) })
	latest := pyObj{}
	r.latestSig.each(func(k string, c *ptQCall) { latest = append(latest, pyKV{k, c.py()}) })
	ints := func(m *ptQOMap[int64]) pyObj {
		o := pyObj{}
		m.each(func(k string, v int64) { o = append(o, pyKV{k, v}) })
		return o
	}
	sigs := make([]any, len(r.recentSigs))
	for i, s := range r.recentSigs {
		sigs[i] = s
	}
	bs := make([]any, len(r.boundaries))
	for i, b := range r.boundaries {
		bs[i] = ptQDeepCopy(b)
	}
	var open any
	if r.open != nil {
		open = r.open.py()
	}
	notices := make([]any, len(r.notices))
	for i, n := range r.notices {
		notices[i] = pyObj{{"seg", n.seg}, {"kind", n.kind}, {"line", n.line}}
	}
	hs := make([]any, len(r.hookseen))
	for i, k := range r.hookseen {
		hs[i] = append([]any(nil), r.hookKeys[k]...)
	}
	return pyObj{{"pending", pending}, {"completed", ptQCallList(r.completed)}, {"seg", r.seg},
		{"seg_completed", r.segCompleted}, {"seg_issued", r.segIssued}, {"recent_sigs", sigs},
		{"latest_sig", latest}, {"read_versions", ints(r.readVersions)}, {"versions", ints(r.versions)},
		{"boundaries", bs}, {"open", open}, {"notices", notices}, {"hookseen", hs}}
}

// ptQDeepCopy copies the containers of a JSON value (a json round trip).
func ptQDeepCopy(v any) any {
	switch x := v.(type) {
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, ptQDeepCopy(kv.v)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = ptQDeepCopy(e)
		}
		return out
	}
	return v
}

func (r *ptQRec) versionOf(fp string) int64 {
	v, _ := r.versions.get(fp)
	return v
}

// ptQNormFilePath is os.path.normpath(fp if isabs(fp) else join(cwd or "",
// fp)) on Windows for the shapes this port follows: a drive-absolute path,
// or a relative one without a drive or root under an absolute (or empty) cwd.
func ptQNormFilePath(fp, cwd string) string {
	if strings.ContainsAny(fp, "\x00") || strings.HasPrefix(fp, `\\`) || strings.HasPrefix(fp, "//") {
		ptQFail("unusual file path")
	}
	driveAbs := len(fp) >= 3 && fp[1] == ':' && (fp[2] == '\\' || fp[2] == '/') && pyreIsASCIILetter(rune(fp[0]))
	if driveAbs {
		return filepath.Clean(fp)
	}
	if (len(fp) >= 2 && fp[1] == ':') || strings.HasPrefix(fp, `\`) || strings.HasPrefix(fp, "/") {
		ptQFail("drive-relative or rooted file path")
	}
	if cwd == "" {
		return filepath.Clean(fp)
	}
	if !(len(cwd) >= 3 && cwd[1] == ':' && (cwd[2] == '\\' || cwd[2] == '/') && pyreIsASCIILetter(rune(cwd[0]))) ||
		strings.ContainsAny(cwd, "\x00") {
		ptQFail("unusual cwd")
	}
	return filepath.Clean(cwd + `\` + fp)
}

// trackToolUse is _rec_track_tool_use(rec, block, idx, ts, cwd).
func (r *ptQRec) trackToolUse(block pyObj, idx int64, ts any, cwd string) {
	tidV := ptQGet(block, "id", nil)
	if !ptQTruthy(tidV) || int64(r.pending.n) >= ptQRecPendingMax {
		return
	}
	tid, ok := tidV.(string)
	if !ok {
		ptQFail("non-str tool_use id")
	}
	nameV := ptQGet(block, "name", nil)
	name := ""
	if ptQTruthy(nameV) {
		s, ok := nameV.(string)
		if !ok {
			ptQFail("non-str tool name")
		}
		name = s
	}
	inp, _ := ptQGet(block, "input", nil).(pyObj)
	if inp == nil {
		inp = pyObj{}
	}
	sum := sha256.Sum256([]byte(name + ptQDumpsCompactSorted(inp)))
	sig := hex.EncodeToString(sum[:])
	prev, _ := r.latestSig.get(sig)
	repeat := false
	for _, s := range r.recentSigs {
		if s == sig {
			repeat = true
			break
		}
	}
	fp := ""
	if name == "Read" || name == "Edit" || name == "Write" || name == "MultiEdit" {
		v, ok := pyObjGet(inp, "file_path")
		if !ok {
			v = ptQGet(inp, "path", "")
		}
		if ptQTruthy(v) {
			s, isStr := v.(string)
			if !isStr {
				ptQFail("non-str file_path")
			}
			fp = s
		}
	}
	if fp != "" {
		fp = ptQNormFilePath(fp, cwd)
	}
	isread := name == "Read" && fp != ""
	_, seen := r.readVersions.get(fp)
	reread := isread && seen
	unchanged := false
	if reread {
		rv, _ := r.readVersions.get(fp)
		unchanged = rv == r.versionOf(fp)
	}
	if isread {
		r.readVersions.set(fp, r.versionOf(fp))
	}
	if (name == "Edit" || name == "Write" || name == "MultiEdit") && fp != "" {
		r.versions.set(fp, r.versionOf(fp)+1)
		for _, p := range r.completed {
			if p.testRunner && p.errorN != 0 {
				p.testErrorEdited = true
			}
		}
	}
	var editVersion int64
	r.versions.each(func(_ string, v int64) { editVersion += v })
	cmd := ""
	if name == "Bash" || name == "bash" || name == "exec_command" {
		v := ptQGet(inp, "command", "")
		s, ok := v.(string)
		if !ok {
			ptQFail("non-str command")
		}
		cmd = s
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	call := &ptQCall{id: tid, line: idx, seg: r.seg, ts: ts, name: name, sig: sig, editVersion: editVersion,
		testRunner: pySearch(ptQTestRunnerRe, cmd) != nil,
		read:       b2i(isread), reread: b2i(reread), rereadUnchanged: b2i(unchanged), repeat: b2i(repeat),
		repeatAfterError: b2i(repeat && prev != nil && prev.errorN != 0 && prev.editVersion == editVersion),
		expand:           b2i(pySearch(ptQExpandRe, cmd) != nil)}
	r.pending.set(tid, call)
	r.segIssued++
	r.recentSigs = append(r.recentSigs, sig)
	if len(r.recentSigs) > ptQRecentSigsLen {
		r.recentSigs = r.recentSigs[1:]
	}
	r.latestSig.set(sig, call)
}

// trackToolResult is _rec_track_tool_result(rec, block, idx, ts).
func (r *ptQRec) trackToolResult(block pyObj, text string, idx int64, ts any) {
	tidV := ptQGet(block, "tool_use_id", nil)
	if !ptQTruthy(tidV) {
		return
	}
	tid, ok := tidV.(string)
	if !ok {
		ptQFail("non-str tool_use_id")
	}
	call, ok := r.pending.pop(tid)
	if !ok || call.seg != r.seg {
		return
	}
	call.resultLine = idx
	call.resultTS = ts
	call.errorN = 0
	if ptQTruthy(ptQGet(block, "is_error", nil)) {
		call.errorN = 1
	}
	call.shellNonzero = 0
	if pySearch(ptQExitCodeRe, pyHead(text, 4000)) != nil {
		call.shellNonzero = 1
	}
	r.completed = append(r.completed, call)
	if len(r.completed) > ptQCompletedMaxLen {
		r.completed = r.completed[1:]
	}
	r.segCompleted++
	if b := r.open; b != nil && call.seg == b.ordinal {
		b.postSegCalls++
		if len(b.postCalls) < 25 {
			b.postCalls = append(b.postCalls, call)
		}
	}
}

// windowMetrics is _recovery_window_metrics(calls, notices, seg, lo, hi).
func (r *ptQRec) windowMetrics(calls []*ptQCall, seg, lo, hi int64) pyObj {
	var loops, errs, testErr, shell, repeats, rae, reads, rereads, unch, exp int64
	for _, n := range r.notices {
		if n.kind == "loop" && n.seg == seg && lo <= n.line && n.line <= hi {
			loops++
		}
	}
	for _, c := range calls {
		errs += c.errorN
		if c.errorN != 0 && c.testErrorEdited {
			testErr++
		}
		shell += c.shellNonzero
		repeats += c.repeat
		rae += c.repeatAfterError
		reads += c.read
		rereads += c.reread
		unch += c.rereadUnchanged
		exp += c.expand
	}
	first, last := any(lo), any(hi)
	if len(calls) > 0 {
		first, last = calls[0].line, calls[len(calls)-1].line
	}
	return pyObj{{"calls", int64(len(calls))}, {"errors", errs}, {"test_errors_with_edits", testErr},
		{"shell_nonzero", shell}, {"repeats", repeats}, {"repeat_after_error", rae}, {"reads", reads},
		{"rereads", rereads}, {"rereads_unchanged", unch}, {"expansions", exp}, {"loop_notices", loops},
		{"first_line", first}, {"last_line", last}}
}

// finalize is _finalize_compaction_boundary(boundary, notices): the dict
// with pre_tail/post_calls popped and the window keys added.
func (e *ptQEnv) finalizeBoundary(r *ptQRec, b *ptQOpen) pyObj {
	m := min(int64(ptQRecWindowCalls), b.preSegCalls, b.postSegCalls)
	o := b.py()
	var pre, post, endEpoch any
	if m != 0 {
		pc := b.preTail
		if int64(len(pc)) > m {
			pc = pc[int64(len(pc))-m:]
		}
		if m < 0 {
			ptQFail("negative matched window")
		}
		qc := b.postCalls
		if int64(len(qc)) > m {
			qc = qc[:m]
		}
		if len(pc) == 0 || len(qc) == 0 {
			ptQFail("an empty matched window") // IndexError / max() of an empty sequence
		}
		pre = r.windowMetrics(pc, b.preSeg, pc[0].line, b.line-1)
		var postHi int64
		for i, c := range qc {
			v := c.line
			if rl, ok := c.resultLine.(int64); ok && rl != 0 {
				v = rl
			}
			if i == 0 || v > postHi {
				postHi = v
			}
		}
		post = r.windowMetrics(qc, b.ordinal, b.line+1, postHi)
		var best *float64
		for _, c := range qc {
			if ep := e.keepwarmEpoch(c.resultTS); ep != nil && (best == nil || *ep > *best) {
				best = ep
			}
		}
		if best != nil {
			endEpoch = *best
		}
	}
	var out pyObj
	for _, kv := range o {
		if kv.k != "pre_tail" && kv.k != "post_calls" {
			out = append(out, kv)
		}
	}
	out = append(out, pyKV{"matched_calls", m}, pyKV{"eligible", m >= ptQRecMinMatched},
		pyKV{"pre", pre}, pyKV{"post", post}, pyKV{"end_epoch", endEpoch})
	var tsEpoch any
	if ep := e.keepwarmEpoch(b.ts); ep != nil {
		tsEpoch = *ep
	}
	return append(out, pyKV{"ts_epoch", tsEpoch})
}

// keepwarmEpoch is cache_policy._keepwarm_iso_to_epoch(ts) (nil: None).
func (e *ptQEnv) keepwarmEpoch(ts any) *float64 {
	switch ts.(type) {
	case nil:
		return nil
	case bool, []any, pyObj:
		return nil // "True"/"False", or a repr starting with [ or {: never ISO
	}
	s := ptQPyStr(ts)
	v, st := e.isoEpoch(strings.ReplaceAll(s, "Z", "+00:00"), false)
	switch st {
	case ptQISOOK:
		return &v
	case ptQISOInvalid:
		return nil
	}
	if !strings.ContainsAny(s, "0123456789") {
		return nil // fromisoformat needs digits
	}
	ptQFail("timestamp shape this port does not judge")
	return nil
}

// ---- checkpoint (quality_checkpoint.py) ---------------------------------------------

type ptQTranscript struct {
	data     []byte
	dev, ino *big.Int
	size     int64
}

func (t *ptQTranscript) anchor(offset int64) string {
	from := max(0, offset-4096)
	n := min(offset, 4096)
	end := min(from+n, int64(len(t.data)))
	if from > end {
		from = end
	}
	sum := sha256.Sum256(t.data[from:end])
	return hex.EncodeToString(sum[:])
}

// save is quality_checkpoint.save(f, offset, rec, **values).
func (t *ptQTranscript) save(offset int64, r *ptQRec, idx, compactions, toolCalls int64, model, firstTS, lastTS any, cwd string) pyObj {
	return pyObj{{"idx", idx}, {"compactions", compactions}, {"tool_calls", toolCalls}, {"model", model},
		{"first_ts", firstTS}, {"last_ts", lastTS}, {"cwd", cwd}, {"offset", offset},
		{"device", json.Number(t.dev.String())}, {"inode", json.Number(t.ino.String())},
		{"anchor", t.anchor(offset)}, {"rec", r.py()}}
}

func ptQBigOf(v any) (*big.Int, bool) {
	n, ok := v.(json.Number)
	if !ok || !pyNumberIsInt(n) {
		return nil, false
	}
	var z big.Int
	if _, ok := z.SetString(string(n), 10); !ok {
		return nil, false
	}
	return &z, true
}

func ptQInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err == nil {
				return n
			}
		}
	}
	ptQFail("checkpoint value that is not an int")
	return 0
}

// restore is quality_checkpoint.restore(f, checkpoint): the tracker state
// and true, or false (the "seek(0), return None" path). A checkpoint whose
// shape differs from what save writes is refused (hand off).
func (t *ptQTranscript) restore(cp any) (*ptQRec, int64, bool) {
	c, ok := cp.(pyObj)
	if !ok {
		return nil, 0, false // TypeError on checkpoint['offset']
	}
	offV, ok := pyObjGet(c, "offset")
	if !ok {
		return nil, 0, false // KeyError
	}
	offset := ptQInt64(offV)
	devV, ok1 := pyObjGet(c, "device")
	inoV, ok2 := pyObjGet(c, "inode")
	if offset < 0 || offset > t.size {
		return nil, 0, false
	}
	if !ok1 {
		return nil, 0, false
	}
	dev, okd := ptQBigOf(devV)
	if !okd {
		ptQFail("checkpoint device that is not an int")
	}
	if dev.Cmp(t.dev) != 0 {
		return nil, 0, false
	}
	if !ok2 {
		return nil, 0, false
	}
	ino, oki := ptQBigOf(inoV)
	if !oki {
		ptQFail("checkpoint inode that is not an int")
	}
	if ino.Cmp(t.ino) != 0 {
		return nil, 0, false
	}
	anchor, ok := pyObjGet(c, "anchor")
	if !ok {
		return nil, 0, false
	}
	if s, isStr := anchor.(string); !isStr || s != t.anchor(offset) {
		return nil, 0, false
	}
	recV, ok := pyObjGet(c, "rec")
	if !ok {
		return nil, 0, false
	}
	return ptQRestoreRec(recV), offset, true
}

// ptQRestoreRec rebuilds the tracker from its JSON snapshot, re-linking the
// calls that appear in several collections (key (id, line), first wins).
func ptQRestoreRec(v any) *ptQRec {
	o, ok := v.(pyObj)
	want := []string{"pending", "completed", "seg", "seg_completed", "seg_issued", "recent_sigs", "latest_sig",
		"read_versions", "versions", "boundaries", "open", "notices", "hookseen"}
	if !ok || len(o) != len(want) {
		ptQFail("checkpoint rec of an unexpected shape")
	}
	for i, k := range want {
		if o[i].k != k {
			ptQFail("checkpoint rec of an unexpected shape")
		}
	}
	r := newPtQRec()
	calls := map[string]*ptQCall{}
	link := func(v any) *ptQCall {
		c := ptQCallOf(v)
		key := c.id + "\x00" + strconv.FormatInt(c.line, 10)
		if known, ok := calls[key]; ok {
			return known
		}
		calls[key] = c
		return c
	}
	pending, ok := o[0].v.(pyObj)
	if !ok {
		ptQFail("checkpoint pending")
	}
	for _, kv := range pending {
		r.pending.set(kv.k, link(kv.v))
	}
	comp, ok := o[1].v.([]any)
	if !ok {
		ptQFail("checkpoint completed")
	}
	if len(comp) > ptQCompletedMaxLen {
		comp = comp[len(comp)-ptQCompletedMaxLen:]
	}
	for _, c := range comp {
		r.completed = append(r.completed, link(c))
	}
	r.seg, r.segCompleted, r.segIssued = ptQInt64(o[2].v), ptQInt64(o[3].v), ptQInt64(o[4].v)
	sigs, ok := o[5].v.([]any)
	if !ok {
		ptQFail("checkpoint recent_sigs")
	}
	if len(sigs) > ptQRecentSigsLen {
		sigs = sigs[len(sigs)-ptQRecentSigsLen:]
	}
	for _, s := range sigs {
		str, ok := s.(string)
		if !ok {
			ptQFail("checkpoint sig")
		}
		r.recentSigs = append(r.recentSigs, str)
	}
	latest, ok := o[6].v.(pyObj)
	if !ok {
		ptQFail("checkpoint latest_sig")
	}
	for _, kv := range latest {
		r.latestSig.set(kv.k, link(kv.v))
	}
	for i, m := range []*ptQOMap[int64]{r.readVersions, r.versions} {
		d, ok := o[7+i].v.(pyObj)
		if !ok {
			ptQFail("checkpoint versions")
		}
		for _, kv := range d {
			m.set(kv.k, ptQInt64(kv.v))
		}
	}
	bs, ok := o[9].v.([]any)
	if !ok {
		ptQFail("checkpoint boundaries")
	}
	for _, b := range bs {
		d, ok := b.(pyObj)
		if !ok {
			ptQFail("checkpoint boundary")
		}
		r.boundaries = append(r.boundaries, d)
	}
	if o[10].v != nil {
		r.open = ptQOpenOf(o[10].v, link)
	}
	ns, ok := o[11].v.([]any)
	if !ok {
		ptQFail("checkpoint notices")
	}
	for _, n := range ns {
		d, ok := n.(pyObj)
		if !ok || len(d) != 3 || d[0].k != "seg" || d[1].k != "kind" || d[2].k != "line" {
			ptQFail("checkpoint notice")
		}
		kind, ok := d[1].v.(string)
		if !ok {
			ptQFail("checkpoint notice kind")
		}
		r.notices = append(r.notices, ptQNotice{ptQInt64(d[0].v), kind, ptQInt64(d[2].v)})
	}
	hs, ok := o[12].v.([]any)
	if !ok {
		ptQFail("checkpoint hookseen")
	}
	for _, h := range hs {
		l, ok := h.([]any)
		if !ok || len(l) < 2 {
			ptQFail("checkpoint hookseen item")
		}
		kind, ok := l[0].(string)
		if !ok {
			ptQFail("checkpoint hookseen kind")
		}
		key := []any{kind}
		for _, x := range l[1:] {
			key = append(key, ptQInt64(x))
		}
		r.hookAdd(key)
	}
	return r
}

var ptQCallKeys = []string{"id", "line", "seg", "ts", "name", "sig", "edit_version", "test_runner", "read",
	"reread", "reread_unchanged", "repeat", "repeat_after_error", "expand", "result_line", "result_ts",
	"error", "shell_nonzero"}

func ptQCallOf(v any) *ptQCall {
	d, ok := v.(pyObj)
	if !ok || (len(d) != len(ptQCallKeys) && len(d) != len(ptQCallKeys)+1) {
		ptQFail("checkpoint call of an unexpected shape")
	}
	for i, k := range ptQCallKeys {
		if d[i].k != k {
			ptQFail("checkpoint call of an unexpected shape")
		}
	}
	str := func(v any) string {
		s, ok := v.(string)
		if !ok {
			ptQFail("checkpoint call str")
		}
		return s
	}
	c := &ptQCall{id: str(d[0].v), line: ptQInt64(d[1].v), seg: ptQInt64(d[2].v), ts: d[3].v,
		name: str(d[4].v), sig: str(d[5].v), editVersion: ptQInt64(d[6].v)}
	tr, ok := d[7].v.(bool)
	if !ok {
		ptQFail("checkpoint test_runner")
	}
	c.testRunner = tr
	c.read, c.reread, c.rereadUnchanged = ptQInt64(d[8].v), ptQInt64(d[9].v), ptQInt64(d[10].v)
	c.repeat, c.repeatAfterError, c.expand = ptQInt64(d[11].v), ptQInt64(d[12].v), ptQInt64(d[13].v)
	if d[14].v != nil {
		c.resultLine = ptQInt64(d[14].v)
	}
	c.resultTS = d[15].v
	c.errorN, c.shellNonzero = ptQInt64(d[16].v), ptQInt64(d[17].v)
	if len(d) > len(ptQCallKeys) {
		if d[18].k != "test_error_edited" || d[18].v != true {
			ptQFail("checkpoint call of an unexpected shape")
		}
		c.testErrorEdited = true
	}
	return c
}

var ptQOpenKeys = []string{"boundary_id", "ordinal", "line", "ts", "trigger", "pre_tokens", "post_tokens",
	"host_version", "model", "pre_seg", "pre_seg_calls", "pre_tail", "post_seg_calls", "post_calls",
	"restore_transcript", "restore_line", "capture_notice", "window_data"}

func ptQOpenOf(v any, link func(any) *ptQCall) *ptQOpen {
	d, ok := v.(pyObj)
	if !ok || len(d) != len(ptQOpenKeys) {
		ptQFail("checkpoint open boundary of an unexpected shape")
	}
	for i, k := range ptQOpenKeys {
		if d[i].k != k {
			ptQFail("checkpoint open boundary of an unexpected shape")
		}
	}
	id, ok := d[0].v.(string)
	if !ok {
		ptQFail("checkpoint boundary_id")
	}
	if d[8].v != nil {
		if _, ok := d[8].v.(string); !ok {
			ptQFail("checkpoint model")
		}
	}
	bools := [3]bool{}
	for i, at := range []int{14, 16, 17} {
		b, ok := d[at].v.(bool)
		if !ok {
			ptQFail("checkpoint boundary flag")
		}
		bools[i] = b
	}
	list := func(v any) []*ptQCall {
		l, ok := v.([]any)
		if !ok {
			ptQFail("checkpoint boundary calls")
		}
		out := make([]*ptQCall, len(l))
		for i, c := range l {
			out[i] = link(c)
		}
		return out
	}
	var restoreLine any
	if d[15].v != nil {
		restoreLine = ptQInt64(d[15].v)
	}
	return &ptQOpen{boundaryID: id, ordinal: ptQInt64(d[1].v), line: ptQInt64(d[2].v), ts: d[3].v,
		trigger: d[4].v, preTokens: d[5].v, postTokens: d[6].v, hostVersion: d[7].v, model: d[8].v,
		preSeg: ptQInt64(d[9].v), preSegCalls: ptQInt64(d[10].v), preTail: list(d[11].v),
		postSegCalls: ptQInt64(d[12].v), postCalls: list(d[13].v), restoreTranscript: bools[0],
		restoreLine: restoreLine, captureNotice: bools[1], windowData: bools[2]}
}

// ---- the parser ------------------------------------------------------------------------

// parseJSONLForQuality is _parse_jsonl_for_quality(path, checkpoint). It
// returns the quality data, or reason != "" for a ParseFailure ("too_large",
// "unreadable"); ok=false hands the tick to Python.
func (e *ptQEnv) parseJSONLForQuality(path string, checkpoint any) (qd *ptQualityData, reason string, ok bool) {
	defer func() {
		if rec := recover(); rec != nil {
			if _, is := rec.(ptQUnsure); !is {
				panic(rec)
			}
			qd, reason, ok = nil, "", false
		}
	}()
	qd, reason = e.parseJSONLForQualityRaw(path, checkpoint)
	return qd, reason, true
}

func ptQReadTranscript(path string) (*ptQTranscript, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	dev, ino, size, ok := ptQFstat(f)
	if !ok {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return &ptQTranscript{data: data, dev: dev, ino: ino, size: size}, true
}

func (e *ptQEnv) parseJSONLForQualityRaw(path string, checkpoint any) (*ptQualityData, string) {
	t, ok := ptQReadTranscript(path)
	if !ok {
		return nil, "unreadable"
	}
	qd := &ptQualityData{}
	var contextTokens *pyNum
	var currentModel any // None or str
	rec := newPtQRec()
	var firstTS, lastTS any // None or str
	cwd := ""
	var idx, compactions, toolCalls int64
	var saved any
	var parsedOffset, windowOffset int64
	safePause := false
	toolNameByID := map[string]any{}
	pos := int64(0)

	if ptQTruthy(checkpoint) {
		if r, off, ok := t.restore(checkpoint); ok {
			c := checkpoint.(pyObj)
			must := func(k string) any {
				v, ok := pyObjGet(c, k)
				if !ok {
					ptQFail("checkpoint KeyError")
				}
				return v
			}
			rec = r
			idx = ptQInt64(must("idx"))
			compactions = ptQInt64(must("compactions"))
			toolCalls = ptQInt64(must("tool_calls"))
			currentModel = must("model")
			firstTS = must("first_ts")
			lastTS = must("last_ts")
			cwdV := must("cwd")
			s, isStr := cwdV.(string)
			if !isStr {
				ptQFail("checkpoint cwd")
			}
			cwd = s
			for _, v := range []any{currentModel, firstTS, lastTS} {
				if _, isStr := v.(string); v != nil && !isStr {
					ptQFail("checkpoint str value")
				}
			}
			parsedOffset = off
			windowOffset = off
			pos = off
		}
	}

	resetLists := func() {
		qd.Reads, qd.Writes, qd.ToolResults, qd.ToolResultMeta = nil, nil, nil, nil
		toolNameByID = map[string]any{}
		qd.SystemReminders, qd.Messages, qd.AgentDispatches, qd.Decisions = nil, nil, nil, nil
	}

	data := t.data
	for pos < int64(len(data)) {
		lineStart := pos
		nl := bytes.IndexByte(data[pos:], '\n')
		end := int64(len(data))
		if nl >= 0 {
			end = pos + int64(nl) + 1
		}
		pos = end
		raw := data[lineStart:end]
		if int64(len(raw)) > ptQLineBytes {
			continue // readline(max + 1) overflow: the rest of the line is skipped
		}
		if !utf8.Valid(raw) {
			ptQFail("transcript line that is not UTF-8 (errors=\"replace\")")
		}
		line := string(raw)
		v, err := pyJSONLoads(line)
		if err != nil {
			if err == errPyJSONUnsure {
				ptQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		record, isDict := v.(pyObj)
		if !isDict {
			continue
		}
		recType := ptQGet(record, "type", nil)
		ts := ptQGet(record, "timestamp", "")
		isSide := ptQTruthy(ptQGet(record, "isSidechain", nil))
		if recType == "tool_result" && !isSide {
			safePause = false
		}
		if ptQTruthy(ts) {
			s, isStr := ts.(string)
			if !isStr {
				ptQFail("non-str timestamp")
			}
			if firstTS == nil || s < firstTS.(string) {
				firstTS = s
			}
			if lastTS == nil || s > lastTS.(string) {
				lastTS = s
			}
		}
		if !isSide && cwd == "" {
			if s, ok := ptQGet(record, "cwd", nil).(string); ok && s != "" {
				cwd = s
			}
		}

		_, hasMD := pyObjGet(record, "compactMetadata")
		isCompact := recType == "system" && (ptQGet(record, "subtype", nil) == "compact_boundary" || hasMD)
		if isCompact && !isSide {
			windowOffset = lineStart
			saved = t.save(lineStart, rec, idx, compactions, toolCalls, currentModel, firstTS, lastTS, cwd)
			safePause = false
			compactions++
			if rec.open != nil {
				rec.boundaries = append(rec.boundaries, e.finalizeBoundary(rec, rec.open))
				if len(rec.boundaries) > ptQRecEventsKept {
					rec.boundaries = rec.boundaries[len(rec.boundaries)-ptQRecEventsKept:]
				}
			}
			md, _ := ptQGet(record, "compactMetadata", nil).(pyObj)
			if md == nil {
				md = pyObj{}
			}
			preSeg := rec.seg
			var preTail []*ptQCall
			for _, c := range rec.completed {
				if c.seg == preSeg {
					preTail = append(preTail, c)
				}
			}
			bid := ptQGet(record, "uuid", nil)
			boundaryID := "line-" + strconv.FormatInt(idx, 10)
			if ptQTruthy(bid) {
				boundaryID = ptQStr(bid)
			}
			rec.open = &ptQOpen{boundaryID: boundaryID, ordinal: compactions, line: idx, ts: ts,
				trigger: ptQGet(md, "trigger", nil), preTokens: ptQGet(md, "preTokens", nil),
				postTokens: ptQGet(md, "postTokens", nil), hostVersion: ptQGet(record, "version", nil),
				model: currentModel, preSeg: preSeg, preSegCalls: rec.segCompleted, preTail: preTail,
				windowData: true}
			rec.seg++
			rec.segCompleted = 0
			rec.segIssued = 0
			resetLists()
			contextTokens = nil
			switch pt := ptQGet(md, "postTokens", nil).(type) {
			case bool, json.Number, float64:
				n, _ := ptQNumOf(pt)
				contextTokens = &n
			}
			idx++
			continue
		}

		if !isSide && (recType == "attachment" || recType == "system" || recType == "progress") &&
			strings.Contains(line, "[Token Optimizer]") {
			if text := ptQHookPayloadText(record, 0); text != "" {
				if pySearch(ptQLoopNoticeRe, text) != nil && rec.hookAdd([]any{"loop", rec.seg, idx}) {
					rec.notices = append(rec.notices, ptQNotice{rec.seg, "loop", idx})
				}
				if pySearch(ptQRestoreNoticeRe, text) != nil {
					if rec.hookAdd([]any{"restore", rec.seg}) {
						rec.notices = append(rec.notices, ptQNotice{rec.seg, "restore", idx})
					}
					if rec.open != nil && rec.seg == rec.open.ordinal && rec.segIssued <= ptQRecWindowCalls {
						rec.open.restoreTranscript = true
						rec.open.restoreLine = idx
					}
				}
				if rec.open != nil && rec.seg == rec.open.ordinal && pySearch(ptQCaptureNoticeRe, text) != nil {
					rec.open.captureNotice = true
				}
			}
		}

		if recType == "system" {
			msg := ptQPyStr(ptQGet(record, "message", ""))
			if strings.Contains(msg, "system-reminder") {
				sum := sha256.Sum256([]byte(msg))
				qd.SystemReminders = append(qd.SystemReminders,
					ptQReminder{idx, hex.EncodeToString(sum[:])[:16], int64(pyStrLen(msg))})
			}
		}

		if recType == "user" {
			text := ptQExtractUserText(record)
			if !isSide {
				safePause = pyStrip(text) != "" && !ptQTruthy(ptQGet(record, "isMeta", nil))
			}
			qd.Messages = append(qd.Messages, ptQMessage{idx, "user", int64(pyStrLen(text)), ptQWordCount(text) > 10})
		}

		if recType == "assistant" {
			msg, _ := ptQGet(record, "message", pyObj{}).(pyObj)
			if msg == nil {
				msg = pyObj{}
			}
			if !isSide {
				sr := ptQGet(msg, "stop_reason", nil)
				safePause = sr == "end_turn" || sr == "stop_sequence"
			}
			var textLen int64
			substantive := false
			if usage, ok := ptQGet(msg, "usage", nil).(pyObj); ok {
				if tok := ptQContextTokenCount(ptQContextUsage(usage)); tok > 0 {
					n := pyI(tok)
					contextTokens = &n
				}
			}
			if m, ok := ptQGet(msg, "model", nil).(string); ok && m != "" {
				currentModel = m
			}
			if content, ok := ptQGet(msg, "content", []any{}).([]any); ok {
				for _, bv := range content {
					block, ok := bv.(pyObj)
					if !ok {
						continue
					}
					switch ptQGet(block, "type", nil) {
					case "text":
						txt := ptQGetStr(block, "text", "")
						textLen += int64(pyStrLen(txt))
						if ptQWordCount(txt) > 20 {
							substantive = true
						}
						if pySearch(ptQDecisionRe, txt) != nil {
							qd.Decisions = append(qd.Decisions, ptQDecision{idx, pyStrip(pyHead(txt, 200))})
						}
					case "tool_use":
						substantive = true
						toolCalls++
						toolName := ptQGet(block, "name", "")
						if tid := ptQGet(block, "id", ""); ptQTruthy(tid) {
							s, ok := tid.(string)
							if !ok {
								ptQFail("non-str tool_use id")
							}
							toolNameByID[s] = toolName
						}
						if !isSide {
							rec.trackToolUse(block, idx, ts, cwd)
						}
						switch toolName {
						case "Read", "Edit", "Write", "Task", "Agent":
							inp, ok := ptQGet(block, "input", pyObj{}).(pyObj)
							if !ok {
								ptQFail("tool input that is not a dict")
							}
							switch toolName {
							case "Task", "Agent":
								qd.AgentDispatches = append(qd.AgentDispatches,
									ptQDispatch{idx, ptQLen(ptQGet(inp, "prompt", "")), 0})
							default:
								p := ptQGet(inp, "file_path", "")
								if ptQTruthy(p) {
									s, ok := p.(string)
									if !ok {
										ptQFail("non-str file_path")
									}
									op := ptQFileOp{idx, s, ts}
									if toolName == "Read" {
										qd.Reads = append(qd.Reads, op)
									} else {
										qd.Writes = append(qd.Writes, op)
									}
								}
							}
						}
					}
				}
			}
			qd.Messages = append(qd.Messages, ptQMessage{idx, "assistant", textLen, substantive})
		}

		msgV, hasMsg := pyObjGet(record, "message")
		if !hasMsg {
			msgV = pyObj{}
		}
		isToolResults := recType == "tool_result"
		if !isToolResults && recType == "user" {
			if m, ok := msgV.(pyObj); ok {
				_, isList := ptQGet(m, "content", []any{}).([]any)
				isToolResults = isList
			}
		}
		if isToolResults {
			if m, ok := msgV.(pyObj); ok {
				if content, ok := ptQGet(m, "content", []any{}).([]any); ok {
					for _, bv := range content {
						block, ok := bv.(pyObj)
						if !ok || ptQGet(block, "type", nil) != "tool_result" {
							continue
						}
						text := ptQToolResultText(block)
						toolID := ptQGet(block, "tool_use_id", "")
						size := int64(pyStrLen(text))
						qd.ToolResults = append(qd.ToolResults, ptQToolResult{idx, toolID, size})
						if !isSide {
							rec.trackToolResult(block, text, idx, ts)
						}
						var toolName any = ""
						switch id := toolID.(type) {
						case string:
							if n, ok := toolNameByID[id]; ok {
								toolName = n
							}
						case []any, pyObj:
							ptQFail("unhashable tool_use_id")
						}
						qd.ToolResultMeta = append(qd.ToolResultMeta, pyObj{{"index", idx}, {"tool_id", toolID},
							{"tool_name", toolName}, {"size", size}, {"is_failure", ptQToolResultLooksFailed(block, text)}})
						if n := len(qd.AgentDispatches); n > 0 && qd.AgentDispatches[n-1].ResultSize == 0 {
							qd.AgentDispatches[n-1].ResultSize = size
						}
					}
				}
			}
		}
		idx++
	}
	if pos-windowOffset > ptQLargeBytes {
		return nil, "too_large"
	}
	if rec.open != nil {
		rec.boundaries = append(rec.boundaries, e.finalizeBoundary(rec, rec.open))
	}

	if len(qd.Messages) == 0 {
		r := "no_messages"
		qd.ParseReason = &r
	}
	qd.QualityCheckpoint = saved
	qd.ParsedFromOffset = parsedOffset
	qd.Compactions = compactions
	qd.ToolCalls = toolCalls
	qd.SafePause = safePause
	qd.TotalEntries = idx
	qd.ContextTokens = contextTokens
	if s, ok := currentModel.(string); ok {
		qd.Model = &s
	}
	qd.CompactionEvents = rec.boundaries
	if s, ok := firstTS.(string); ok && s != "" {
		qd.FirstTS = e.keepwarmEpoch(s)
	}
	if s, ok := lastTS.(string); ok && s != "" {
		qd.LastTS = e.keepwarmEpoch(s)
	}
	qd.ModelContextWindow = e.contextWindowForModelStr(qd.Model)
	return qd, ""
}
