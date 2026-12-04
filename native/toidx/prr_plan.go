package main

// prr_plan.go: read_cache.main() / handle_read for a PreToolUse:Read call, as a
// read-only plan. Nothing here writes; the plan looks at the payload, the
// environment, the files and the session store, follows the Python code
// branch by branch, and either returns the job prr_run.go performs or nil:
// the call goes to Python (with a reason in prrWhy) whenever a branch is not
// reproduced exactly. Branches reproduced: see prr_hook.go.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type prrKind int

const (
	prrNoop         prrKind = iota // nothing to do (the funnel row, when there is a fun)
	prrSuppress                    // critical context pressure: one stderr line
	prrBinary                      // a binary extension: maybe an ingestion warning
	prrContextBlock                // .contextignore: a deny with a savings row, no store
	prrStoreRun                    // the read-cache ledger flow
)

type prrOp int

const (
	prrOpFirst         prrOp = iota // first read of the file
	prrOpDuplicate                  // same tool_use_id twice
	prrOpChanged                    // changed file or an uncovered range
	prrOpNonblocking                // unchanged re-read Python lets through
	prrOpStructureDeny              // unchanged re-read answered with its structure map
	prrOpBlock                      // unchanged re-read blocked (mode=block)
	prrOpDelta                      // changed file answered with its diff
)

// prrEntry is a file_reads row as read_cache holds it.
type prrEntry struct {
	mtimeNS, sizeBytes, tokensEst, readCount int64
	ranges                                   [][2]int64
	contentHash                              any // nil or string
	lastAccess                               float64
	fingerprint, replType, structReason      string
	repeat                                   int64
	structConf                               float64
	lastToolUseID                            string
	deltaDebit                               int64
}

// prrCacheOp is what the changed-file branch does with cached_content.
type prrCacheOp int

const (
	prrCacheNone    prrCacheOp = iota
	prrCacheAfter              // upsert the fresh content, verify, clear on a mismatch
	prrCacheClear              // the new content is too big to keep
	prrCacheReread             // the cached row did not match: cache the current file
	prrCacheFirstDo            // first read: cache the content (entry already holds its hash)
)

type prrJob struct {
	kind     prrKind
	snap     string
	fun      *prrFunnel
	needStat bool // a redaction ran in the plan: the status file is due

	stderrLine string // prrSuppress
	stdoutJSON string // prrBinary

	// prrBinary and prrStoreRun
	sessionID string // the decision's session (agent id or session id)
	decision  pyObj  // extra keys of the decision line ("" decision = none)
	decName   string
	decReason string
	filePath  string

	// prrStoreRun
	sid        string
	cursor     string
	prevCursor any  // the compact_scan_cursor value read at plan time
	hadCursor  bool // ... and whether the row existed
	epoch      int64
	op         prrOp
	entry      *prrEntry
	cacheOp    prrCacheOp
	cacheText  string
	cacheHash  string
	exitName   string
	toolUseID  string
	shadow     *prrShadow
	savings    *prrSavings // the measured removal this deny logs
	comp       *ptCompressionEvent
	debitSav   *prrSavings // the reversal of a delta credit (emit_reread_debit)
	debitEv    *ptCompressionEvent
	codemap    *prrCodemapNote // codemap_ledger.note_read for this file (prr_codemap.go)
	hint       *prrHintClaim   // claim_hint_follow for this file (prr_hint.go)
	reset      *prrResetPlan   // a compaction boundary's context reset (prr_compact.go)
	handBack   bool            // the run could not do what the plan decided: Python takes the call
}

// prrDenyJSON is _emit_pretool_response("deny", reason, context).
func prrDenyJSON(reason, context string) string {
	out := pyObj{{"hookEventName", "PreToolUse"}, {"permissionDecision", "deny"}, {"permissionDecisionReason", reason}}
	if context != "" {
		out = append(out, pyKV{"additionalContext", context})
	}
	return pyDumps(pyObj{{"hookSpecificOutput", out}}, true, false)
}

func prrNo(reason string) *prrJob {
	prrHandOff(reason)
	return nil
}

// ---- small Python-semantics helpers --------------------------------------------

// prrIntArg is int(d.get(key, 0) or 0) with ValueError and TypeError mapped to
// 0; ok=false for what this port does not follow (a str that is not plain
// digits, an integer beyond int64).
func prrIntArg(v any) (int64, bool) {
	if !pyTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case bool:
		return 1, true
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(pyIntRepr(x), 10, 64)
			return n, err == nil
		}
		f := pyFloatOf(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 9e18 {
			return 0, false
		}
		return int64(f), true
	case string:
		if n, ok := pyParseIntStr(x); ok {
			return n, true
		}
		return 0, false
	}
	return 0, true // a non-empty list or object: TypeError
}

// prrLoadConfigFlag reads <dir>/config.json for _is_read_cache_disabled:
// off = read_cache_enabled is false, set = the key is present. ok=false when
// the file is one this port cannot read as json.loads would.
func prrLoadConfigFlag(p string) (off, set, ok bool) {
	if _, err := os.Stat(p); err != nil {
		return false, false, true // exists() is False
	}
	cfg, ok := loadJSONObject(p, 64<<20)
	if !ok {
		return false, false, false
	}
	v, present := cfg["read_cache_enabled"]
	b, isBool := v.(bool)
	return present && isBool && !b, present, true
}

// prrDisabled is read_cache._is_read_cache_disabled (a local host: the repo
// layer of project_config only reads in a cloud VM).
func prrDisabled(snap string) (disabled, ok bool) {
	if v, present := os.LookupEnv("TOKEN_OPTIMIZER_READ_CACHE"); present {
		return v == "0", true
	}
	for _, dir := range []string{snap, filepath.Join(snap, "read-cache")} {
		off, _, ok := prrLoadConfigFlag(filepath.Join(dir, "config.json"))
		if !ok {
			return false, false
		}
		if off {
			return true, true
		}
	}
	return false, true
}

// prrMode is the TOKEN_OPTIMIZER_READ_CACHE_MODE selection.
func prrMode() (string, bool) {
	v, present := os.LookupEnv("TOKEN_OPTIMIZER_READ_CACHE_MODE")
	if !present {
		return "soft_block", true
	}
	if !ptASCII(v) {
		return "", false
	}
	switch m := strings.ToLower(v); m {
	case "shadow", "warn", "soft_block", "block":
		return m, true
	}
	return "soft_block", true
}

// prrPressureCritical is `not context_pressure.should_inject(session_id=...,
// priority="token-saving")`: only a fill of 90% or more suppresses.
func prrPressureCritical(in map[string]any) (critical, ok bool) {
	v := in["session_id"]
	sid := ""
	if pyTruthy(v) {
		s, isStr := v.(string)
		if !isStr || !ptASCII(s) {
			return false, false
		}
		sid = s
	}
	home, ok := ptClaudeHome()
	if !ok {
		return false, false
	}
	name := "quality-cache.json"
	if sid != "" {
		var b strings.Builder
		for _, c := range sid {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
				b.WriteRune(c)
			}
		}
		safe := b.String()
		if safe == "" {
			safe = "unknown"
		}
		name = "quality-cache-" + safe + ".json"
	}
	raw, err := os.ReadFile(filepath.Join(home, "token-optimizer", name))
	if err != nil {
		return false, true // any error: normal
	}
	if !bytesValidUTF8(raw) {
		return false, true // UnicodeDecodeError: normal
	}
	parsed, err := pyJSONLoads(string(raw))
	if err == errPyJSONUnsure {
		return false, false
	}
	obj, isObj := parsed.(pyObj)
	if err != nil || !isObj {
		return false, true
	}
	fv, _ := pyObjGet(obj, "fill_pct")
	if !pyTruthyAny(fv) {
		return false, true // 0
	}
	switch x := fv.(type) {
	case bool:
		return false, true // 1.0
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return false, true // OverflowError: normal
		}
		return f >= 90, true
	case float64:
		return x >= 90, true // inf is a float literal Python reads too
	case string:
		return false, false // float(str)
	}
	return false, true // list / object: TypeError
}

// prrContextIgnored is _is_contextignored: hit=true when a pattern of the
// project or home .contextignore matches the path; ok=false when a pattern
// file or the match cannot be judged exactly.
func prrContextIgnored(filePath string) (hit, ok bool) {
	var patterns []string
	read := func(p string) bool {
		st, err := os.Stat(p)
		if err != nil {
			return true // exists() is False
		}
		if st.IsDir() {
			return true // read_text raises OSError, which is swallowed
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return true
		}
		if !bytesValidUTF8(data) {
			return false // UnicodeDecodeError is not swallowed
		}
		for _, line := range pySplitlines(string(data)) {
			line = pyStrip(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				patterns = append(patterns, line)
			}
		}
		return true
	}
	if !read(".contextignore") {
		return false, false
	}
	home, hok := ptClaudeHome()
	if !hok {
		return false, false
	}
	if !read(filepath.Join(home, ".contextignore")) {
		return false, false
	}
	if len(patterns) > 200 {
		patterns = patterns[:200]
	}
	name := prrBaseName(filePath)
	for _, pat := range patterns {
		m1, ok1 := ptFnmatch(filePath, pat)
		if !ok1 {
			return false, false
		}
		if m1 {
			return true, true
		}
		m2, ok2 := ptFnmatch(name, pat)
		if !ok2 {
			return false, false
		}
		if m2 {
			return true, true
		}
	}
	return false, true
}

var prrBinaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true, ".ico": true, ".webp": true, ".svg": true,
	".pdf": true, ".wasm": true, ".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".7z": true, ".rar": true,
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".o": true, ".a": true,
	".mp3": true, ".mp4": true, ".wav": true, ".avi": true, ".mov": true, ".mkv": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true, ".eot": true,
	".pyc": true, ".pyo": true, ".class": true, ".jar": true,
	".sqlite": true, ".db": true, ".sqlite3": true,
}

// prrThousands is format(n, ","), n >= 0.
func prrThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// prrBinaryFinding is detectors.pdf_ingestion.detect_pdf_ingestion_inline;
// the message is read_cache's context line.
func prrBinaryFinding(filePath, ext string, size int64) (msg string, tokens int64, found bool) {
	media := map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true, ".webp": true}
	docs := map[string]bool{".pdf": true, ".docx": true, ".xlsx": true, ".pptx": true}
	if !media[ext] && !docs[ext] || size < 1024 {
		return "", 0, false
	}
	sizeMB := float64(size) / (1024 * 1024)
	tpm := 1500.0
	if docs[ext] {
		tpm = 2500
	}
	est := int64(sizeMB * tpm)
	suggestion := "Consider extracting text content first, or describe what you need from this file."
	if ext == ".pdf" {
		suggestion = "Extract text first (`pdftotext`), read specific pages (pages: param), or summarize externally."
	}
	msg = "[Token Optimizer] " + prrBaseName(filePath) + " is a " + ext + " file (" +
		strconv.FormatFloat(sizeMB, 'f', 1, 64) + "MB, ~" + prrThousands(est) + " estimated tokens). " + suggestion
	return msg, est, true
}

func prrDecisionExtra(mode, language string, eligible bool, reasonCode string, offset, limit int64, replType any,
	fileTokens, replTokens, netSaved int64, fp any, repeat int64, saveCtx bool, confidence *float64) pyObj {
	o := pyObj{
		{"mode", mode}, {"actual_substitution", false}, {"eligible", eligible}, {"language", language},
		{"reason_code", reasonCode}, {"offset", offset}, {"limit", limit}, {"replacement_type", replType},
		{"file_tokens_est", fileTokens}, {"replacement_tokens_est", replTokens}, {"net_saved_tokens_est", netSaved},
		{"replacement_fingerprint", fp}, {"repeat_replacement_count", repeat},
		{"save_hook_additional_context_enabled", saveCtx},
	}
	if confidence != nil {
		o = append(o, pyKV{"confidence", *confidence})
	}
	return o
}

// ---- the store view --------------------------------------------------------------

type prrView struct {
	exists     bool
	hint       bool // an uncredited, fresh hint_serves row names this file
	hintKeys   []string
	cursor     any
	haveCursor bool
	epoch      int64
	entry      map[string]any
	cached     map[string]any
}

func prrNoTable(err error) bool { return err != nil && strings.Contains(err.Error(), "no such table") }

// prrReadView looks at the session store without creating or changing it.
func prrReadView(path, filePath string) (*prrView, bool) {
	v := &prrView{}
	db, exists := pyConnectRO(path, 50*time.Millisecond)
	if !exists {
		return v, !isFileFollow(path)
	}
	defer db.close()
	v.exists = true
	// claim_hint_follow credits an uncredited hint of THIS file served in the last 4 hours.
	row, err := db.queryRow("SELECT 1 FROM hint_serves WHERE credited = 0 AND served_at >= ? LIMIT 1", ptNow()-4*60*60)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	var hintOK bool
	if v.hint, v.hintKeys, hintOK = prrHintMatch(db, filePath, row != nil); !hintOK {
		return nil, false
	}
	row, err = db.queryRow("SELECT value FROM session_meta WHERE key = ?", "compact_scan_cursor")
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	if row != nil {
		v.cursor, v.haveCursor = row[0], true
	}
	row, err = db.queryRow("SELECT value FROM session_meta WHERE key = ?", "reset_epoch")
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	if row != nil && row[0] != nil {
		switch x := row[0].(type) {
		case string:
			n, ok := pyParseIntStr(x)
			if !ok {
				return nil, false // a corrupt epoch: the guarded write drops
			}
			v.epoch = n
		case int64:
			v.epoch = x
		default:
			return nil, false
		}
	}
	m, err := db.queryRowMap("SELECT * FROM file_reads WHERE file_path = ?", filePath)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	v.entry = m
	m, err = db.queryRowMap("SELECT * FROM cached_content WHERE file_path = ?", filePath)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	v.cached = m
	return v, true
}

// prrEntryFromRow is get_file_entry + _ensure_entry_defaults for a row whose
// columns hold what the schema says; ok=false otherwise.
func prrEntryFromRow(row map[string]any) (*prrEntry, bool) {
	e := &prrEntry{}
	iv := func(k string, nullOK bool) (int64, bool) {
		switch x := row[k].(type) {
		case int64:
			return x, true
		case nil:
			return 0, nullOK
		}
		return 0, false
	}
	sv := func(k string, nullOK bool) (string, bool) {
		switch x := row[k].(type) {
		case string:
			return x, true
		case nil:
			return "", nullOK
		}
		return "", false
	}
	var ok bool
	if e.mtimeNS, ok = iv("mtime_ns", false); !ok {
		return nil, false
	}
	if e.sizeBytes, ok = iv("size_bytes", false); !ok {
		return nil, false
	}
	if e.tokensEst, ok = iv("tokens_est", false); !ok {
		return nil, false
	}
	if e.readCount, ok = iv("read_count", false); !ok {
		return nil, false
	}
	if e.repeat, ok = iv("repeat_replacement_count", true); !ok {
		return nil, false
	}
	if e.deltaDebit, ok = iv("delta_debit_tokens", true); !ok {
		return nil, false
	}
	switch x := row["content_hash"].(type) {
	case nil:
	case string:
		e.contentHash = x
	default:
		return nil, false
	}
	switch x := row["last_access"].(type) {
	case float64:
		e.lastAccess = x
	case int64:
		e.lastAccess = float64(x)
	default:
		return nil, false
	}
	switch x := row["last_structure_confidence"].(type) {
	case float64:
		e.structConf = x
	case int64:
		e.structConf = float64(x)
	case nil:
	default:
		return nil, false
	}
	if e.fingerprint, ok = sv("last_replacement_fingerprint", false); !ok {
		return nil, false
	}
	if e.replType, ok = sv("last_replacement_type", false); !ok {
		return nil, false
	}
	if e.structReason, ok = sv("last_structure_reason", false); !ok {
		return nil, false
	}
	if e.lastToolUseID, ok = sv("last_tool_use_id", true); !ok {
		return nil, false
	}
	switch x := row["ranges_seen"].(type) {
	case string:
		if x != "" {
			v, err := pyJSONLoads(x)
			if err == errPyJSONUnsure {
				return nil, false
			}
			if err == nil {
				list, isList := v.([]any)
				if !isList {
					return nil, false
				}
				for _, item := range list {
					pair, isPair := item.([]any)
					if !isPair || len(pair) != 2 {
						return nil, false
					}
					a, ok1 := pair[0].(json.Number)
					b, ok2 := pair[1].(json.Number)
					if !ok1 || !ok2 || !pyNumberIsInt(a) || !pyNumberIsInt(b) {
						return nil, false
					}
					ai, err1 := strconv.ParseInt(pyIntRepr(a), 10, 64)
					bi, err2 := strconv.ParseInt(pyIntRepr(b), 10, 64)
					if err1 != nil || err2 != nil {
						return nil, false
					}
					e.ranges = append(e.ranges, [2]int64{ai, bi})
				}
			}
		}
	default:
		return nil, false
	}
	return e, true
}

func (e *prrEntry) rangesJSON() string {
	list := make([]any, 0, len(e.ranges))
	for _, r := range e.ranges {
		list = append(list, []any{r[0], r[1]})
	}
	return pyDumps(list, true, false)
}

// resetReplacement is _reset_replacement_state.
func (e *prrEntry) resetReplacement() {
	e.fingerprint, e.replType, e.repeat, e.structReason, e.structConf = "", "", 0, "", 0.0
}

// ---- the plan --------------------------------------------------------------------

func prrHookContextSaved() bool {
	v := strings.ToLower(pyStrip(os.Getenv("CLAUDE_CODE_SAVE_HOOK_ADDITIONAL_CONTEXT")))
	switch v {
	case "", "0", "false", "no":
		return false
	}
	return true
}

// prrPlan decides; nil means "hand off" (prrWhy says why).
func prrPlan(data []byte) *prrJob {
	if !ptLocalHost() {
		return prrNo("not_local")
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		return prrNo("snap_dir")
	}
	disabled, ok := prrDisabled(snap)
	if !ok {
		return prrNo("config")
	}
	if disabled {
		return &prrJob{kind: prrNoop}
	}
	mode, ok := prrMode()
	if !ok {
		return prrNo("mode")
	}
	in, ok := ptParsePayload(data)
	if !ok {
		return prrNo("payload")
	}
	if len(in) == 0 {
		return &prrJob{kind: prrNoop}
	}
	if tn, isStr := in["tool_name"].(string); !isStr || tn != "Read" {
		if pyTruthy(in["tool_name"]) {
			return prrNo("tool_name") // _log_unexpected_tool
		}
		return &prrJob{kind: prrNoop}
	}
	critical, ok := prrPressureCritical(in)
	if !ok {
		return prrNo("pressure")
	}
	if critical {
		return &prrJob{kind: prrSuppress, stderrLine: "[Token Optimizer] Suppressed read_cache (context pressure: critical)\n"}
	}

	// handle_read
	sessionStr, ok1 := pyStrOrEmpty(in, "session_id")
	agentStr, ok2 := pyStrOrEmpty(in, "agent_id")
	toolUseStr, ok3 := pyStrOrEmpty(in, "tool_use_id")
	if !ok1 || !ok2 || !ok3 {
		return prrNo("payload")
	}
	job := &prrJob{snap: snap, fun: newPrrFunnel(sessionStr, agentStr, toolUseStr, mode)}

	var ti map[string]any
	if tiV, present := in["tool_input"]; !present {
		ti = map[string]any{}
	} else if m, isMap := tiV.(map[string]any); isMap {
		ti = m
	} else {
		return prrNo("tool_input") // AttributeError
	}
	rawV := ti["file_path"]
	if !pyTruthy(rawV) {
		job.kind = prrNoop
		return job
	}
	raw, isStr := rawV.(string)
	if !isStr {
		return prrNo("tool_input")
	}
	filePath, ok := ptResolveExisting(raw)
	if !ok {
		filePath, ok = prrResolveMissing(raw) // prr_gone.go: a file that is not there (any more)
	}
	if !ok {
		return prrNo("path")
	}
	sid, ok := prrStoreID(in)
	if !ok {
		return prrNo("session_id")
	}
	offset, ok1 := prrIntArg(ti["offset"])
	limit, ok2 := prrIntArg(ti["limit"])
	if !ok1 || !ok2 {
		return prrNo("range")
	}
	ext, ok := prrSuffix(filePath)
	if !ok {
		return prrNo("suffix")
	}
	language, ok := ptStructureLanguage(filePath)
	if !ok {
		return prrNo("suffix")
	}
	saveCtx := prrHookContextSaved()

	job.filePath, job.sessionID = filePath, sid
	if hit, ok := prrContextIgnored(filePath); !ok {
		return prrNo("contextignore")
	} else if hit {
		// A fully denied read: the file's tokens are saved (0 when it cannot be stat'ed).
		job.kind = prrContextBlock
		job.fun.exit("contextignore")
		var tokens int64
		if st, err := os.Stat(filePath); err == nil {
			tokens = ptTokensFromBytes(st.Size())
		}
		name := prrBaseName(filePath)
		sv, ok := prrPlanSavings("contextignore_block", tokens, sid, name)
		if !ok {
			return nil
		}
		job.savings = sv
		job.decName, job.decReason = "block", "contextignore"
		job.decision = prrDecisionExtra(mode, language, false, "contextignore", offset, limit, nil, tokens, 0, tokens, nil, 0, saveCtx, nil)
		job.stdoutJSON = prrDenyJSON("Blocked by .contextignore: "+name, "")
		if !prrNeedRedaction(job) { // _emit_pretool_response loads the custom redaction state
			return nil
		}
		return job
	}

	if prrBinaryExts[ext] {
		job.kind = prrBinary
		job.fun.exit("binary")
		st, err := os.Stat(filePath)
		if err != nil {
			return job
		}
		msg, tokens, found := prrBinaryFinding(filePath, ext, st.Size())
		if !found {
			return job
		}
		job.decName, job.decReason = "allow", "binary_ingestion_warning"
		job.decision = prrDecisionExtra(mode, language, false, "binary_ingestion", offset, limit, nil, tokens, 0, 0, nil, 0, saveCtx, nil)
		job.stdoutJSON = pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "PreToolUse"}, {"additionalContext", msg}}}}, true, false)
		if !prrNeedRedaction(job) { // _emit_pretool_response loads the custom redaction state
			return nil
		}
		return job
	}

	// _codemap("note_read"): a pending code-map lookup records the read.
	note, ok := prrPlanCodemap(snap, filePath)
	if !ok {
		return prrNo("codemap_pending")
	}
	job.codemap = note
	if !ptSessionIDOK(sid) {
		return prrNo("session_id")
	}
	return prrPlanStore(job, in, mode, language, saveCtx, filePath, sid, offset, limit, toolUseStr)
}

// prrStoreID is str(agent_id or session_id or "unknown").
func prrStoreID(in map[string]any) (string, bool) {
	for _, k := range []string{"agent_id", "session_id"} {
		if v := in[k]; pyTruthy(v) {
			s, ok := pyStrScalar(v)
			return s, ok
		}
	}
	return "unknown", true
}

func prrNeedRedaction(job *prrJob) bool {
	job.needStat = true
	if !ptRedactStatusSure() {
		prrHandOff(ptRedactStatusWhy())
		return false
	}
	return true
}

func prrPlanStore(job *prrJob, in map[string]any, mode, language string, saveCtx bool, filePath, sid string, offset, limit int64, toolUseID string) *prrJob {
	job.kind = prrStoreRun
	job.sid = sid
	store := newPtStore(job.snap, sid)
	view, ok := prrReadView(store.dbPath, filePath)
	if !ok {
		return prrNo("store_view")
	}
	if view.hint && !prrPlanHint(job, view, filePath) { // claim_hint_follow (prr_hint.go)
		return nil
	}
	// Compaction scan and the reset a boundary triggers (prr_compact.go).
	if tv := in["transcript_path"]; pyTruthy(tv) {
		transcript, isStr := tv.(string)
		if !isStr {
			return prrNo("transcript")
		}
		cursor, found, ok := prrScanCompaction(view.cursor, view.haveCursor, transcript)
		if !ok {
			return prrNo("compact_scan")
		}
		job.cursor = cursor
		job.prevCursor, job.hadCursor = view.cursor, view.haveCursor
		if found {
			prrPlanReset(job, view, in)
		}
	}
	job.epoch = view.epoch

	delta, ok := ptV5Flag("v5_delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", true)
	if !ok {
		return prrNo("flag")
	}
	now := ptNow()
	st, err := os.Stat(filePath)
	if err != nil {
		return prrPlanGone(job, view, mode, language, saveCtx, filePath, offset, limit, toolUseID, err) // prr_gone.go
	}

	if view.entry == nil {
		return prrPlanFirst(job, mode, language, saveCtx, filePath, offset, limit, toolUseID, delta, st, now)
	}
	e, ok := prrEntryFromRow(view.entry)
	if !ok {
		return prrNo("entry_shape")
	}
	job.fun.state = prrBoolp(true)
	// A repeated tool-use id is the same call, not a reread.
	if toolUseID != "" && e.lastToolUseID == toolUseID {
		job.op = prrOpDuplicate
		job.exitName = "duplicate_tool_use"
		job.decName, job.decReason = "allow", "same_tool_use_id"
		job.decision = prrDecisionExtra(mode, language, false, "same_tool_use_id", offset, limit, nil, e.tokensEst, 0, 0, nil, 0, saveCtx, nil)
		return job
	}
	e.lastToolUseID = toolUseID

	mtimeMatch := e.mtimeNS == st.ModTime().UnixNano()
	sizeMatch := e.sizeBytes == st.Size()
	ranges := e.ranges
	if len(ranges) == 0 {
		ranges = [][2]int64{{0, 0}}
	}
	covered := false
	for _, r := range ranges {
		if r[0] == 0 && r[1] == 0 {
			covered = true
			break
		}
		if offset >= r[0] {
			if r[1] == 0 {
				covered = true
				break
			}
			if limit > 0 && offset+limit <= r[0]+r[1] {
				covered = true
				break
			}
		}
	}
	job.fun.mtime, job.fun.size, job.fun.covered = prrBoolp(mtimeMatch), prrBoolp(sizeMatch), prrBoolp(covered)
	postDelta := mtimeMatch && sizeMatch && e.replType == "delta_served"
	if !(mtimeMatch && sizeMatch && covered) || postDelta {
		return prrPlanChanged(job, view, e, mode, language, saveCtx, filePath, offset, limit, delta, st, ranges, mtimeMatch, sizeMatch, postDelta, now)
	}
	return prrPlanRedundant(job, e, mode, language, saveCtx, filePath, offset, limit, st, now)
}

// prrPlanFirst is the entry-is-None branch of _handle_read_impl.
func prrPlanFirst(job *prrJob, mode, language string, saveCtx bool, filePath string, offset, limit int64, toolUseID string, delta bool, st os.FileInfo, now float64) *prrJob {
	job.fun.state = prrBoolp(false)
	job.fun.exit("first_read")
	job.op = prrOpFirst
	tokens := ptTokensFromBytes(st.Size())
	e := &prrEntry{mtimeNS: st.ModTime().UnixNano(), sizeBytes: st.Size(), ranges: [][2]int64{{offset, limit}}, tokensEst: tokens,
		readCount: 1, lastAccess: now, lastToolUseID: toolUseID}
	size := st.Size()
	var deltaContent, cachedContent *string // delta_content and entry["cached_content"]
	if delta && offset == 0 && limit == 0 && ptDeltaEligible(filePath) {
		fc, fst, ok := ptTextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		deltaContent = &fc
		size = fst.Size()
		tokens = ptTokensFromBytes(fst.Size())
		e.mtimeNS, e.sizeBytes, e.tokensEst = fst.ModTime().UnixNano(), fst.Size(), tokens
		if len(fc) <= ptMaxContentCacheBytes {
			if !prrNeedRedaction(job) {
				return nil
			}
			safe, ok := redactCredentials(fc, false)
			if !ok {
				return prrNo("redact")
			}
			cachedContent = &safe
			e.contentHash = ptSHA256Hex(safe)
			job.cacheOp, job.cacheText, job.cacheHash = prrCacheFirstDo, safe, ptSHA256Hex(safe)
		}
	}
	e.resetReplacement()
	job.entry = e
	// _try_big_noncode_read: default off; on, a 40 KiB..10 MiB whole-file read may be previewed.
	big, ok := ptV5Flag("v5_big_noncode_read", "TOKEN_OPTIMIZER_BIG_NONCODE_READ", false)
	if !ok {
		return prrNo("flag")
	}
	if big && (mode == "soft_block" || mode == "block") && offset == 0 && limit == 0 && size >= 40*1024 && size <= 10*1024*1024 {
		return prrNo("big_noncode")
	}
	// _first_read_compress: a structure-supported whole file of 16 KiB..2 MiB is summarized.
	shadow, ok := ptV5Flag("v5_first_read_shadow", "TOKEN_OPTIMIZER_FIRST_READ_SHADOW", true)
	if !ok {
		return prrNo("flag")
	}
	if shadow && offset == 0 && limit == 0 && size >= 16*1024 && size <= 2*1024*1024 {
		supported, ok := prrStructureSupported(filePath)
		if !ok {
			return prrNo("structure_support")
		}
		if supported {
			// entry.get("cached_content") or delta_content, else the file read afresh
			var content *string
			switch {
			case cachedContent != nil && *cachedContent != "":
				content = cachedContent
			case deltaContent != nil && *deltaContent != "":
				content = deltaContent
			}
			if !prrPlanShadow(job, content, filePath, language, size, toolUseID) {
				return nil
			}
		}
	}
	job.decName, job.decReason = "allow", "first_read"
	job.decision = prrDecisionExtra(mode, language, false, "first_read", offset, limit, nil, tokens, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrPlanChanged is the metadata_or_range branch.
func prrPlanChanged(job *prrJob, view *prrView, e *prrEntry, mode, language string, saveCtx bool, filePath string, offset, limit int64,
	delta bool, st os.FileInfo, ranges [][2]int64, mtimeMatch, sizeMatch, postDelta bool, now float64) *prrJob {
	job.fun.exit("metadata_or_range")
	job.op = prrOpChanged
	cur := st
	whole := offset == 0 && limit == 0
	oldHash, oldContent := "", ""
	if delta && view.cached != nil {
		h, hok := view.cached["content_hash"].(string)
		c, cok := view.cached["content"].(string)
		if !hok || !cok {
			return prrNo("cached_shape")
		}
		oldHash, oldContent = h, c
	}
	cacheAfter := false
	if delta && whole && !mtimeMatch && oldHash != "" && oldContent != "" && ptDeltaEligible(filePath) {
		fc, fst, ok := ptTextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		cur = fst
		if !prrNeedRedaction(job) {
			return nil
		}
		safe, ok := redactCredentials(fc, false)
		if !ok {
			return prrNo("redact")
		}
		if newHash := ptSHA256Hex(safe); newHash != oldHash {
			if len(safe) <= ptMaxContentCacheBytes {
				job.cacheOp, job.cacheText, job.cacheHash = prrCacheAfter, safe, newHash
			} else {
				job.cacheOp = prrCacheClear
			}
			cacheAfter = true
			// A redacted snapshot cannot safely describe a raw file change.
			if safe == fc && !strings.Contains(oldContent, "[CREDENTIAL REDACTED:") {
				name := prrBaseName(filePath)
				if d := prrComputeDelta(oldContent, safe, name); d != nil {
					oldTokens, deltaTokens := ptEstimateTokens(fc), ptEstimateTokens(d.text)
					// a diff no smaller than the file would cost more than a full re-read
					if deltaTokens < oldTokens && len(d.text) < len(fc) {
						return prrPlanDeltaServe(job, e, d, mode, language, saveCtx, filePath, offset, limit, cur, newHash, name, oldTokens, deltaTokens, now)
					}
				}
			}
		}
	}
	fileChanged := !(mtimeMatch && sizeMatch)
	reason := "new_range"
	switch {
	case fileChanged:
		reason = "file_modified"
	case postDelta:
		reason = "post_delta_reread"
	}
	e.mtimeNS, e.sizeBytes = cur.ModTime().UnixNano(), cur.Size()
	if fileChanged {
		e.ranges = [][2]int64{{offset, limit}}
	} else {
		have := false
		for _, r := range ranges {
			if r[0] == offset && r[1] == limit {
				have = true
			}
		}
		if !have {
			ranges = append(append([][2]int64(nil), ranges...), [2]int64{offset, limit})
		}
		if len(ranges) > 20 {
			ranges = ranges[len(ranges)-20:]
		}
		e.ranges = ranges
	}
	e.tokensEst = ptTokensFromBytes(cur.Size())
	e.readCount++
	e.lastAccess = now
	if !cacheAfter && delta && whole {
		// the elif chain: a cached row that already carries the entry's hash needs nothing
		match := view.cached != nil && e.contentHash != nil && view.cached["content_hash"] == e.contentHash
		if !match && ptDeltaEligible(filePath) {
			// current_stat is reassigned here, but the entry already holds the old one
			fc, _, ok := ptTextRead(filePath)
			if !ok {
				return prrNo("read")
			}
			if len(fc) <= ptMaxContentCacheBytes {
				if !prrNeedRedaction(job) {
					return nil
				}
				safe, ok := redactCredentials(fc, false)
				if !ok {
					return prrNo("redact")
				}
				job.cacheOp, job.cacheText, job.cacheHash = prrCacheReread, safe, ptSHA256Hex(safe)
				e.contentHash = job.cacheHash
			}
		}
	}
	if reason == "post_delta_reread" && whole && e.deltaDebit > 0 {
		// emit_reread_debit: the host paid the full read the delta was meant to avoid
		if !ptCompressionLogSure() {
			return prrNo("redact")
		}
		name := prrBaseName(filePath)
		debit := e.deltaDebit
		e.deltaDebit = 0
		sv, ok := prrPlanSavings("delta_read_reread", debit, job.sid, name+": full reread after delta")
		if !ok {
			return nil
		}
		job.debitSav = sv
		job.debitEv = &ptCompressionEvent{feature: "delta_read_reread", sessionID: job.sid, commandPattern: "Read:" + name, tier: "measured",
			verified: true, qualityPreserved: true, detail: "full reread after delta", compressedTokens: debit}
	}
	e.resetReplacement()
	job.entry = e
	job.decName, job.decReason = "allow", reason
	job.decision = prrDecisionExtra(mode, language, false, reason, offset, limit, nil, e.tokensEst, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrPlanDeltaServe is delta_serve.serve_delta: the changed file is answered
// with its compact diff; the row keeps its ranges and token estimate and is
// marked delta_served so the next read reaches the host.
func prrPlanDeltaServe(job *prrJob, e *prrEntry, d *prrDeltaResult, mode, language string, saveCtx bool, filePath string, offset, limit int64,
	cur os.FileInfo, newHash, name string, oldTokens, deltaTokens int64, now float64) *prrJob {
	if !ptCompressionLogSure() {
		return prrNo("redact")
	}
	net := max(0, oldTokens-deltaTokens)
	e.mtimeNS, e.sizeBytes = cur.ModTime().UnixNano(), cur.Size()
	e.contentHash = newHash
	e.deltaDebit = net
	e.readCount++
	e.lastAccess = now
	e.resetReplacement()
	e.replType = "delta_served"
	detail := "+" + strconv.Itoa(d.added) + "/-" + strconv.Itoa(d.removed)
	sv, ok := prrPlanSavings("delta_read", net, job.sid, name+":"+detail)
	if !ok {
		return nil
	}
	job.op = prrOpDelta
	job.entry = e
	job.savings = sv
	job.comp = &ptCompressionEvent{feature: "delta_read", sessionID: job.sid, commandPattern: "Read:" + name, tier: "measured",
		verified: true, qualityPreserved: true, detail: detail, originalTokens: oldTokens, compressedTokens: deltaTokens}
	job.decName, job.decReason = "block", "delta_read_"+strconv.FormatInt(e.readCount, 10)
	job.decision = prrDecisionExtra(mode, language, true, "delta_diff", offset, limit, "delta", oldTokens, deltaTokens, net,
		newHash[:16], 0, saveCtx, nil)
	job.decision = pyObjSet(job.decision, "actual_substitution", true)
	job.stdoutJSON = prrDenyJSON(name+" was edited; showing diff (+"+strconv.Itoa(d.added)+"/-"+strconv.Itoa(d.removed)+
		" lines) instead of full re-read. If the host refuses Edit because no full Read succeeded, read the file once more.", d.text)
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}

// prrPlanRedundant is the unchanged-and-covered branch.
func prrPlanRedundant(job *prrJob, e *prrEntry, mode, language string, saveCtx bool, filePath string, offset, limit int64, st os.FileInfo, now float64) *prrJob {
	e.readCount++
	e.lastAccess = now
	tokens := e.tokensEst
	var summary *prrSummary
	reason := "unsupported_language"
	eligible := false
	supported, ok := prrStructureSupported(filePath)
	if !ok {
		return prrNo("structure_support")
	}
	if supported {
		content, _, ok := ptTextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		summary, ok = prrSummarize(filePath, content, offset, limit, tokens, int64(len(content)))
		if !ok {
			return prrNo("structure_parse")
		}
		reason = summary.reason
		if summary.eligible {
			switch {
			case summary.confidence < 0.75:
				reason = "low_confidence"
			case saveCtx && pyStrLen(summary.text) > prrStrictCap(summary):
				reason = "hook_context_cap"
			default:
				eligible = true // _summarize_redundant_read says "ok"
			}
		}
	}
	job.fun.structure(eligible, reason)
	name := prrBaseName(filePath)
	readReason := "redundant_read_" + strconv.FormatInt(e.readCount, 10)
	// codemap_reread.try_outline can serve an outline for a declined summary.
	if !eligible {
		switch reason {
		case "structure_over_cap", "low_confidence", "fallback_digest", "low_signal_structure", "hook_context_cap", "generated_like":
			if mode == "soft_block" && offset == 0 && limit == 0 && tokens >= 1500 {
				return prrNo("codemap_outline")
			}
		}
	}
	conf := 0.0
	var replType, fp any
	var replTokens int64
	if summary != nil {
		conf, replType, fp, replTokens = summary.confidence, summary.replacementType, summary.fingerprint, summary.tokens
	}
	switch {
	case mode == "shadow" || mode == "warn" || (mode == "soft_block" && !eligible):
		job.fun.exit("nonblocking")
		job.op = prrOpNonblocking
		decision := "allow"
		if mode == "warn" {
			decision = "warn"
		}
		e.structReason, e.structConf = reason, conf
		job.entry = e
		job.decName, job.decReason = decision, readReason
		job.decision = prrDecisionExtra(mode, language, eligible, reason, offset, limit, replType, tokens, replTokens,
			max(0, tokens-replTokens), fp, 0, saveCtx, &conf)
		return job
	case eligible:
		return prrPlanStructureDeny(job, e, summary, mode, language, saveCtx, filePath, offset, limit, tokens, name, readReason)
	}
	// mode == "block", no structure map: the whole re-read is blocked (the escape
	// hatch counts denials in memory only, so it never lets a read through here)
	job.op = prrOpBlock
	job.entry = e
	netSaved := max(0, tokens-10)
	sv, ok := prrPlanSavings("redundant_block", netSaved, job.sid, name+":"+readReason)
	if !ok {
		return nil
	}
	job.savings = sv
	job.decName, job.decReason = "block", readReason
	job.decision = prrDecisionExtra(mode, language, false, reason, offset, limit, nil, tokens, 10, netSaved, nil, 0, saveCtx, &conf)
	job.stdoutJSON = prrDenyJSON(name+" is unchanged and already in context; redundant reread blocked. You can still Edit this file or Read a specific range.", "")
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}

// prrPlanStructureDeny is the eligible-structure branch: the re-read is denied
// and answered with the structure map (a short reason alone from the second time).
func prrPlanStructureDeny(job *prrJob, e *prrEntry, summary *prrSummary, mode, language string, saveCtx bool, filePath string,
	offset, limit, tokens int64, name, readReason string) *prrJob {
	// the structure-map beta telemetry logs one more row: not ported
	if _, set := os.LookupEnv("TOKEN_OPTIMIZER_STRUCTURE_MAP"); set {
		return prrNo("structure_beta")
	}
	beta, ok := ptV5Flag("v5_structure_map_beta", "TOKEN_OPTIMIZER_STRUCTURE_MAP", false)
	if !ok || beta {
		return prrNo("structure_beta")
	}
	job.fun.exit("structure_eligible")
	repeat := int64(1)
	if summary.fingerprint == e.fingerprint {
		repeat = e.repeat + 1
	}
	e.fingerprint, e.replType, e.repeat, e.structReason, e.structConf = summary.fingerprint, summary.replacementType, repeat, "ok", summary.confidence
	var context string
	replTokens := int64(10)
	reason := name + " is unchanged and already in context; using " + summary.replacementType + " view."
	if repeat == 1 {
		replTokens = summary.tokens
		context = "[Token Optimizer] " + name + " is unchanged (already read this session).\n" +
			"Using " + summary.replacementType + " view (~" + prrThousands(max(0, tokens-summary.tokens)) + " tokens saved).\n" +
			"You can still Edit this file directly, or Read a specific range (offset/limit) for full content.\n\n" + summary.text
		limitChars := 2600
		if saveCtx {
			limitChars = 1000
		}
		if pyStrLen(context) > limitChars {
			context, replTokens = "", 10
		}
	} else {
		reason = "[Token Optimizer] " + name + " is unchanged, already in context, and was already summarized in this session. You can still Edit this file or Read a specific range."
	}
	netSaved := max(0, tokens-replTokens)
	sv, ok := prrPlanSavings("structure_map", netSaved, job.sid, name+":"+summary.replacementType+":repeat="+strconv.FormatInt(repeat, 10))
	if !ok {
		return nil
	}
	job.op = prrOpStructureDeny
	job.entry = e
	job.savings = sv
	job.decName, job.decReason = "block", readReason
	conf := summary.confidence
	job.decision = prrDecisionExtra(mode, language, true, "structure_map_repeat_"+strconv.FormatInt(repeat, 10), offset, limit,
		summary.replacementType, tokens, replTokens, netSaved, summary.fingerprint, repeat, saveCtx, &conf)
	job.decision = pyObjSet(job.decision, "actual_substitution", true)
	job.stdoutJSON = prrDenyJSON(reason, context)
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}
