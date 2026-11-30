package main

// pt_archive_big.go: archive_result for results of 4096+ characters: Read,
// PowerShell, Bash, Agent (durability metadata only), Grep/Glob (replaced
// through builtin_tool_compress, pt_builtin.go) and MCP tools (replaced
// with a preview and pointer, the tripwire in pt_mcp.go). A Bash result
// reaches here natively only when bash_compress itself is native. The full
// redacted result goes to <snap>/tool-archive/<sid>/<key>.json plus a
// manifest line under the session lease, a tool_outputs row through the
// spool, and for large Agent/Task results an opportunity row in trends.db;
// a due retention pass runs here too (cleanupIfDue). Results over 5 MB (the
// redact-then-cut truncation) go to Python (posttool-spec.md section 4).

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	ptArchivePreview   = 1500
	ptIndexMaxBytes    = 256 * 1024
	ptIndexMarker      = "\n[... index truncated ...]\n"
	ptCleanupMarginS   = 5.0
	ptAgentMinChars    = 8 * 1024
	ptAgentHeadTail    = 2000
	ptCodeCharsPerTok  = 3.3
	ptArchiveKeyMaxLen = 128
)

// ptIntEnv is archive_result._int_env.
func ptIntEnv(name string, def int64) int64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	n, good := pyParseIntStr(v)
	if !good || n < 0 {
		return def
	}
	return n
}

// ptSafeArchiveKey is _safe_archive_key.
func ptSafeArchiveKey(id string) string {
	if pyStrLen(id) <= ptArchiveKeyMaxLen && id != "" {
		ok := true
		for i := 0; i < len(id); i++ {
			c := id[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				ok = false
				break
			}
		}
		if ok {
			return id
		}
	}
	return "h" + ptSHA256Hex(id)[:24]
}

// ptStructureLanguage is structure_map.detect_structure_language; ok=false
// when PurePath.suffix might differ from this port (a trailing dot).
func ptStructureLanguage(p string) (string, bool) {
	name := p
	seps := "/"
	if runtime.GOOS == "windows" {
		seps = `/\`
		if len(name) >= 2 && name[1] == ':' {
			name = name[2:]
		}
	}
	name = strings.TrimRight(name, seps)
	if i := strings.LastIndexAny(name, seps); i >= 0 {
		name = name[i+1:]
	}
	if strings.HasSuffix(name, ".") || name == "" {
		return "unknown", !strings.HasSuffix(name, ".")
	}
	suffix := ""
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		suffix = strings.ToLower(name[i:])
	}
	switch suffix {
	case ".py":
		return "python", true
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript", true
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript", true
	case ".md":
		return "markdown", true
	case ".json":
		return "json", true
	case ".yaml", ".yml":
		return "yaml", true
	case ".toml":
		return "toml", true
	}
	return "unknown", true
}

func ptIsExtend(r rune, have bool) bool {
	if !have {
		return false
	}
	if unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
		return true
	}
	return r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF || r >= 0x1F3FB && r <= 0x1F3FF || r >= 0xE0020 && r <= 0xE007F
}

func ptIsRI(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// ptPreviewSlice is _preview_slice(text, 1500); ok=false when a character
// near the cut is one whose mark category may differ between Unicode versions.
func ptPreviewSlice(text string) (string, bool) {
	rs := []rune(text)
	end := min(ptArchivePreview, len(rs))
	breaks := func(end int) bool {
		prev := rs[end-1]
		nxt, have := rune(0), end < len(rs)
		if have {
			nxt = rs[end]
		}
		if prev == 0x200D || (have && nxt == 0x200D) {
			return true
		}
		if ptIsExtend(nxt, have) {
			return true
		}
		if ptIsRI(prev) {
			run := 0
			for i := end - 1; i >= 0 && ptIsRI(rs[i]); i-- {
				run++
			}
			if run%2 == 1 {
				return true
			}
		}
		return false
	}
	for end > 0 && breaks(end) {
		if end < len(rs) && pyreVersionRiskyRune(rs[end]) {
			return "", false
		}
		end--
	}
	if end < len(rs) && (pyreVersionRiskyRune(rs[end]) || !ptRuneStable(rs[end])) {
		return "", false
	}
	return string(rs[:end]), true
}

// ptRuneStable: the character is assigned in Go's tables (a newer CPython
// could call an unassigned one a combining mark).
func ptRuneStable(r rune) bool {
	return r < 0x80 || unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z,
		unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs)
}

// ptBoundIndex is session_store._bound_tool_output_index.
func ptBoundIndex(text string) (string, int) {
	if len(text) <= ptIndexMaxBytes {
		return text, 0
	}
	head := ptIndexMaxBytes / 2
	tailBudget := ptIndexMaxBytes - head - len(ptIndexMarker)
	h := strings.ToValidUTF8(text[:head], "")
	t := ""
	if tailBudget > 0 {
		t = strings.ToValidUTF8(text[len(text)-tailBudget:], "")
	}
	return h + ptIndexMarker + t, 1
}

// ptArchiveJob is one planned archive write.
type ptArchiveJob struct {
	sid, tool, key string
	meta           pyObj
	safeResponse   string
	charCount      int
	tokenEst       int64
	toolType       string
	commandOrPath  string
	sourceFile     any // str or nil
	language       any
	outputHash     string
	preview        string
	insertRow      bool
	agentOrig      int64 // >0: log the agent-result opportunity
	agentWould     int64
	cleanupEvery   int64
	roots          []string
	builtin        *ptBuiltinJob // Grep/Glob: maybe_emit_builtin_replacement (pt_builtin.go)
	mcp            *ptMCPJob     // MCP tools: tripwire and updatedMCPToolOutput (pt_mcp.go)
}

// ptArchiveBigPlan plans archive_result for text of 4096+ characters.
// job=nil with ok=true: archive_result returns without writing.
func ptArchiveBigPlan(in map[string]any, tool, text string, now time.Time) (*ptArchiveJob, bool) {
	tuidV, sidV := in["tool_use_id"], in["session_id"]
	if !pyTruthy(tuidV) || !pyTruthy(sidV) {
		return nil, true // "Missing tool_use_id or session_id" (quiet)
	}
	tuid, ok1 := tuidV.(string)
	sid, ok2 := sidV.(string)
	if !ok1 || !ok2 || !ptSessionIDOK(sid) {
		return nil, false
	}
	if customRedactionInPlay() || !ptRedactStatusSure() {
		ptHandOff(ptRedactStatusWhy())
		return nil, false
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		return nil, false
	}
	// The retention pass (run by cleanupIfDue when due) walks every archive root.
	interval := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_CLEANUP_INTERVAL_SECONDS", 60)
	roots, ok := ptArchiveRoots()
	if !ok {
		return nil, false
	}
	archiveDir := filepath.Join(snap, "tool-archive", sid)
	if ast, err := os.Lstat(archiveDir); err == nil {
		if ast.Mode()&os.ModeSymlink != 0 || !ast.IsDir() {
			return nil, false
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	key := ptSafeArchiveKey(tuid)
	charCount := pyStrLen(text)
	if charCount > ptArchiveMaxSize {
		ptHandOff("archive_5mb")
		return nil, false // the 5MB truncation (redact past the cap, then cut) is not ported
	}
	var mcp *ptMCPJob
	var argsHash any
	if strings.Contains(tool, "__") {
		m, ok := ptPlanMCPPre(snap, in, tool, sid)
		if !ok {
			return nil, false
		}
		if m.blocked {
			// The tripwire demoted this tool: decide's writes, no archive.
			return &ptArchiveJob{mcp: m}, true
		}
		mcp, argsHash = m, m.argsHash
	}
	tokenEst := int64(float64(charCount) / ptCodeCharsPerTok)
	meta := pyObj{{"tool_name", tool}, {"tool_use_id", key}, {"args_hash", argsHash}, {"chars", charCount},
		{"original_chars", charCount}, {"tokens_est", tokenEst}, {"truncated", false},
		{"timestamp", rdPyISOUTC(now)}, {"archived_from", "PostToolUse"}}
	if key != tuid {
		r, ok := redactCredentials(tuid, false)
		if !ok {
			return nil, false
		}
		meta = append(meta, pyKV{"tool_use_id_raw", r})
	}
	safe, ok := redactCredentials(text, false)
	if !ok {
		return nil, false
	}
	job := &ptArchiveJob{sid: sid, tool: tool, key: key, meta: meta, safeResponse: safe, charCount: charCount,
		tokenEst: tokenEst, cleanupEvery: interval, roots: roots, mcp: mcp}
	if mcp != nil && !mcp.planReplace(snap, in, key, tuid, safe, charCount) {
		return nil, false
	}
	if tool == "Agent" || tool == "Task" {
		if charCount >= ptAgentMinChars {
			head := pyHead(text, ptAgentHeadTail)
			tail := ""
			if charCount > ptAgentHeadTail {
				tail = pyTail(text, ptAgentHeadTail)
			}
			orig := int64(float64(charCount) / ptCodeCharsPerTok)
			would := int64(float64(pyStrLen(head+tail)) / ptCodeCharsPerTok)
			if orig > 0 && would < orig {
				job.agentOrig, job.agentWould = orig, would
				if !ptCompressionLogSure() {
					return nil, false
				}
			}
		}
	}
	// The tool_outputs row (inside Python's try: any failure skips the row).
	ti := map[string]any{}
	if v, present := in["tool_input"]; present {
		d, ok := v.(map[string]any)
		if !ok {
			// .get on a non-dict raises inside Python's try: no tool_outputs row.
			if err := job.attachBuiltin(snap, in, tool, key, tuid, sid, charCount); err != nil {
				return nil, false
			}
			return job, true
		}
		ti = d
	}
	cmdV := ti["command"]
	cmd, isCmd := "", false
	if pyTruthy(cmdV) {
		s, ok := cmdV.(string)
		if !ok {
			return nil, false
		}
		cmd, isCmd = s, true
	}
	cop := tool
	if isCmd {
		cop = cmd
	} else if fv := ti["file_path"]; pyTruthy(fv) {
		s, ok := fv.(string)
		if !ok {
			return nil, false
		}
		cop = s
	}
	safeCop, ok := redactCredentials(cop, isCmd)
	if !ok {
		return nil, false
	}
	if strings.Contains(tool, "__") {
		job.toolType = "mcp"
	} else {
		job.toolType = strings.ToLower(tool)
		if job.toolType != tool && !ptASCII(tool) {
			return nil, false
		}
	}
	job.commandOrPath = pyHead(safeCop, 500)
	job.outputHash = ptSHA256Hex(pyHead(safe, 10000))[:16]
	if fv := ti["file_path"]; pyTruthy(fv) {
		s, _ := fv.(string) // a non-str was refused above (cop) unless a command won
		if _, isStr := fv.(string); !isStr {
			return nil, false
		}
		red, ok := redactCredentials(s, false)
		if !ok {
			return nil, false
		}
		lang, ok := ptStructureLanguage(red)
		if !ok {
			return nil, false
		}
		job.sourceFile, job.language = pyHead(red, 500), lang
	}
	preview, ok := ptPreviewSlice(safe)
	if !ok {
		return nil, false
	}
	job.preview = preview
	job.insertRow = true
	if err := job.attachBuiltin(snap, in, tool, key, tuid, sid, charCount); err != nil {
		return nil, false
	}
	return job, true
}

var errPtHandOff = errors.New("hand off")

// attachBuiltin plans the Grep/Glob replacement tail.
func (j *ptArchiveJob) attachBuiltin(snap string, in map[string]any, tool, key, tuid, sid string, charCount int) error {
	if tool != "Grep" && tool != "Glob" {
		return nil
	}
	bj, ok := ptPlanBuiltin(snap, in, tool, key, tuid, sid, charCount)
	if !ok {
		return errPtHandOff
	}
	j.builtin = bj
	return nil
}

func ptASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// ptTouch is Path.touch(mode=0o600, exist_ok=True).
func ptTouch(p string) error {
	now := time.Now()
	if err := os.Chtimes(p, now, now); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// ptUnsafeEntry: path exists and is a symlink or has more than one link.
func ptUnsafeEntry(p string) bool {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeSymlink != 0 || ptNlink(p, st) > 1
}

// ptTextNewline is "\n" as a text-mode file writes it.
func ptTextNewline() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}

// run writes the archive; it returns the builtin replacement envelope ("" = none).
func (j *ptArchiveJob) run(r *ptRun) string {
	if j == nil {
		return ""
	}
	if j.mcp != nil && j.mcp.runDecide(r) {
		return ""
	}
	r.redactStatus()
	archiveDir := filepath.Join(r.snap, "tool-archive", j.sid)
	// _ensure_private_archive_dir
	if st, err := os.Lstat(archiveDir); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
		return ""
	}
	if err := pyMkdir(archiveDir, 0o700); err != nil {
		return ""
	}
	if err := os.Chmod(archiveDir, 0o700); err != nil {
		return ""
	}
	lock := newPtLease(filepath.Join(r.snap, "tool-archive", ".locks", j.sid+".lease"), 0.075, false)
	if !lock.acquire() {
		return ""
	}
	ok := func() bool {
		defer lock.release()
		marker := filepath.Join(archiveDir, ".active")
		if err := ptTouch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(archiveDir, j.key+".json")
		if ptUnsafeEntry(entry) {
			return false
		}
		body := pyDumps(append(append(pyObj(nil), j.meta...), pyKV{"response", j.safeResponse}), true, false)
		tmp, err := os.CreateTemp(archiveDir, "."+filepath.Base(entry)+".*.tmp")
		if err != nil {
			return false
		}
		tmpName := tmp.Name()
		if _, err := tmp.WriteString(body); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return false
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return false
		}
		_ = os.Chmod(tmpName, 0o600)
		if err := os.Rename(tmpName, entry); err != nil {
			os.Remove(tmpName)
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(archiveDir, "manifest.jsonl")
		if ptUnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyDumps(j.meta, true, false) + ptTextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !ok {
		return ""
	}
	j.cleanupIfDue(r)
	// archive_entry_exists after the retention pass.
	est, err := os.Lstat(filepath.Join(archiveDir, j.key+".json"))
	entryExists := err == nil && est.Mode().IsRegular()
	if j.agentOrig > 0 {
		ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: "agent_result_skeleton", sessionID: j.sid,
			commandPattern: "agent", tier: "opportunity", detail: "would-be head+tail; harm_proxy=39.1%",
			originalTokens: j.agentOrig, compressedTokens: j.agentWould})
	}
	if j.insertRow {
		index, idxTrunc := ptBoundIndex(j.safeResponse)
		s := newPtStore(r.snap, j.sid)
		_ = s.enqueue(pyObj{{"kind", "tool_output"}, {"values", []any{
			j.key, j.tool, j.toolType, j.commandOrPath, j.outputHash, j.charCount, j.tokenEst, j.preview,
			ptNow(), j.sourceFile, j.language, "PostToolUse", index, 0, idxTrunc,
		}}})
		s.close()
	}
	if !entryExists {
		return ""
	}
	if j.mcp != nil {
		return j.mcp.run(r)
	}
	return j.builtin.run(r)
}

// cleanupIfDue is _cleanup_archives_if_due.
func (j *ptArchiveJob) cleanupIfDue(r *ptRun) {
	lock := newPtLease(filepath.Join(r.snap, ".archive-cleanup.lease"), 0, true)
	if !lock.acquire() {
		return
	}
	defer lock.release()
	marker := filepath.Join(r.snap, ".archive-cleanup.last")
	if st, err := os.Stat(marker); err == nil && j.cleanupEvery > 0 &&
		ptNow()-float64(st.ModTime().UnixNano())/1e9 < float64(j.cleanupEvery) {
		return
	}
	if err := pyMkdir(filepath.Dir(marker), 0o700); err != nil {
		return
	}
	if err := ptTouch(marker); err != nil {
		return
	}
	ptCleanupOldArchives(j.roots, j.sid)
}

// ---- compression_log -----------------------------------------------------------

type ptCompressionEvent struct {
	feature, sessionID, commandPattern, tier, detail string
	originalTokens, compressedTokens                 int64
	verified, qualityPreserved                       bool
}

const ptCompressionSchema = `
CREATE TABLE IF NOT EXISTS compression_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    session_id TEXT,
    session_uuid TEXT,
    feature TEXT NOT NULL,
    command_pattern TEXT,
    original_tokens INTEGER DEFAULT 0,
    compressed_tokens INTEGER DEFAULT 0,
    compression_ratio REAL DEFAULT 0.0,
    quality_preserved INTEGER DEFAULT 1,
    verified INTEGER DEFAULT 0,
    detail TEXT,
    model TEXT,
    tier TEXT
);
`

// ptCompressionLogSure: the redactions inside log_compression_event are
// certain (no custom patterns, status file path known).
func ptCompressionLogSure() bool { return !customRedactionInPlay() && ptRedactStatusSure() }

// ptLogCompressionEvent is compression_log.log_compression_event with
// explicit token counts.
func ptLogCompressionEvent(snap string, ev ptCompressionEvent) {
	ratio := 0.0
	if ev.originalTokens > 0 {
		ratio, _ = strconv.ParseFloat(strconv.FormatFloat(1.0-float64(ev.compressedTokens)/float64(ev.originalTokens), 'f', 4, 64), 64)
	}
	// session_id / command_pattern are always str in the callers ported here
	// (possibly ""); detail is None when not given.
	var feature, session, cmd, detail any = ev.feature, ev.sessionID, ev.commandPattern, nil
	red := func(s string) (string, bool) { return redactCredentials(s, false) }
	okAll := true
	if ev.feature != "" {
		f, ok := red(ev.feature)
		okAll = okAll && ok
		feature = f
	}
	if ev.sessionID != "" {
		s, ok := red(ev.sessionID)
		okAll = okAll && ok
		session = s
	}
	if ev.commandPattern != "" {
		c, ok := red(ev.commandPattern)
		okAll = okAll && ok
		cmd = c
	}
	if ev.detail != "" {
		d, ok := red(ev.detail)
		okAll = okAll && ok
		detail = d
	}
	if !okAll {
		feature, session, cmd, detail = "unknown", nil, nil, nil
	}
	tier := ev.tier
	switch tier {
	case "measured", "estimated", "opportunity":
	default:
		tier = "estimated"
	}
	var uuid any
	if s, ok := session.(string); ok && ptIsUUID(s) {
		switch s {
		case "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			uuid = s
		}
	}
	model := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SESSION_MODEL"))
	if model == "" {
		model = "unknown"
	}
	if err := pyMkdir(snap, 0o700); err != nil {
		return
	}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := pyConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	for _, st := range []string{"PRAGMA busy_timeout=50", "PRAGMA synchronous=NORMAL"} {
		if _, err := db.exec(st); err != nil {
			return
		}
	}
	if err := db.script(ptCompressionSchema); err != nil {
		return
	}
	rows, err := db.query("PRAGMA table_info(compression_events)")
	if err != nil {
		return
	}
	cols := map[string]bool{}
	for _, row := range rows {
		if n, ok := row[1].(string); ok {
			cols[n] = true
		}
	}
	if !cols["tier"] {
		if _, err := db.exec("ALTER TABLE compression_events ADD COLUMN tier TEXT"); err != nil {
			return
		}
	}
	hasOrigin := cols["origin"]
	if !hasOrigin {
		if _, err := db.exec("ALTER TABLE compression_events ADD COLUMN origin TEXT"); err == nil {
			hasOrigin = true
		}
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	vals := []any{ptPyNowISO(time.Now()), session, uuid, feature, cmd, ev.originalTokens, ev.compressedTokens, ratio,
		b2i(ev.qualityPreserved), b2i(ev.verified), detail, model, tier}
	sql := "INSERT INTO compression_events " +
		"(timestamp, session_id, session_uuid, feature, command_pattern, original_tokens, " +
		"compressed_tokens, compression_ratio, quality_preserved, verified, detail, model, tier"
	if hasOrigin {
		sql += ", origin) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
		vals = append(vals, "local")
	} else {
		sql += ") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	}
	if _, err := db.exec(sql, vals...); err != nil {
		return
	}
	if err := db.commit(); err != nil {
		return
	}
	for _, suf := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suf); err == nil {
			_ = os.Chmod(dbPath+suf, 0o600)
		}
	}
}
