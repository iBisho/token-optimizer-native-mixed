package main

// pt_cat.go: Step 3 of bash_compress_hook (pipe_file_compress.hook_try_cat_reread):
// a bare unranged `cat <file>` of a file the session already read in full and
// that is unchanged becomes a short note (archived original + pointer); any
// other bare cat records the full read in file_reads so a later one can be
// proven. A transcript compaction boundary (the context reset) hands off.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ptParseUnrangedCat is pipe_file_compress.parse_unranged_cat: (path, is
// cat, ok).
func ptParseUnrangedCat(command, cwd string) (string, bool, bool) {
	toks := ptTokenizeShell(command)
	if len(toks) == 0 {
		return "", false, true
	}
	for _, t := range toks {
		if !t.quoted && (ptCompoundWords[t.s] || t.s == "|" || t.s == "|&") {
			return "", false, true
		}
	}
	var stmts [][]ptShTok
	var cur []ptShTok
	for _, t := range toks {
		if !t.quoted && (t.s == "&&" || t.s == ";") {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
				cur = nil
			}
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	if len(stmts) == 0 {
		return "", false, true
	}
	base, ok := ptCatBaseDir(cwd)
	if !ok {
		return "", false, false
	}
	var remaining [][]string
	for _, st := range stmts {
		clean, ok := ptStripSafeRedirects(st)
		if !ok {
			return "", false, true
		}
		if len(remaining) == 0 && ptIsHarmlessPrefix(clean) {
			if len(clean) == 2 && clean[0] == "cd" {
				p, found, ok := ptResolveBashPath(clean[1], base)
				if !ok {
					return "", false, false
				}
				if !found {
					return "", false, true
				}
				base = p
			}
			continue
		}
		remaining = append(remaining, clean)
	}
	if len(remaining) != 1 {
		return "", false, true
	}
	cat := ptStripEnvAndGitC(remaining[0])
	if len(cat) < 2 || cat[0] != "cat" {
		return "", false, true
	}
	args := cat[1:]
	if args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 {
		return "", false, true
	}
	target := args[0]
	if target == "" || target == "-" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, "*?[") ||
		strings.HasPrefix(target, "/dev/") {
		return "", false, true
	}
	p, found, ok := ptResolveBashPath(target, base)
	if !ok {
		return "", false, false
	}
	return p, found, true
}

// ---- read_cache._scan_for_compaction --------------------------------------------

var ptCompactMarkers = [][]byte{[]byte("compact_boundary"), []byte("isCompactSummary"), []byte("microcompact_boundary"),
	[]byte("clear_tool_uses"), []byte("client_cut_tool_uses")}

func ptHasCompactMarker(b []byte) bool {
	for _, m := range ptCompactMarkers {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

// ptNonnegInt is compact_markers._nonneg_int; ok=false for values whose int()
// this port does not follow (a str, a float, a container).
func ptNonnegInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil, bool:
		return 0, true
	case json.Number:
		if !pyNumberIsInt(x) {
			return 0, false
		}
		n, err := strconv.ParseInt(pyIntRepr(x), 10, 64)
		if err != nil {
			return 0, false
		}
		return max(0, n), true
	}
	return 0, false
}

// ptCompactBoundary reports whether a transcript line is a compaction or
// eviction row (compact_markers.compact_boundary_id(...) is not None).
func ptCompactBoundary(line []byte) (bool, bool) {
	if !ptHasCompactMarker(line) {
		return false, true
	}
	if !bytesValidUTF8(line) {
		return false, false // errors="replace" decoding not followed
	}
	v, err := pyJSONLoads(string(line))
	if err == errPyJSONUnsure {
		return false, false
	}
	if err != nil {
		return false, true
	}
	row, ok := v.(pyObj)
	if !ok {
		return false, true
	}
	typ, _ := pyObjGet(row, "type")
	sub, _ := pyObjGet(row, "subtype")
	ics, _ := pyObjGet(row, "isCompactSummary")
	if typ == "system" && (sub == "compact_boundary" || sub == "microcompact_boundary") || ics == true {
		return true, true
	}
	msg, _ := pyObjGet(row, "message")
	mo, ok := msg.(pyObj)
	if !ok {
		return false, true
	}
	cmv, _ := pyObjGet(mo, "context_management")
	cm, ok := cmv.(pyObj)
	if !ok {
		return false, true
	}
	cut, _ := pyObjGet(cm, "client_cut_tool_uses")
	c, ok := ptNonnegInt(cut)
	if !ok {
		return false, false
	}
	var uses, tokens int64
	if edits, ok := pyObjGet(cm, "applied_edits"); ok {
		if list, ok := edits.([]any); ok {
			for _, e := range list {
				eo, ok := e.(pyObj)
				if !ok {
					continue
				}
				t, _ := pyObjGet(eo, "type")
				ts, isStr := t.(string)
				if !isStr && pyTruthyAny(t) {
					return false, false // str() of a non-str type
				}
				if !strings.HasPrefix(ts, "clear_tool_uses") {
					continue
				}
				u, _ := pyObjGet(eo, "cleared_tool_uses")
				k, _ := pyObjGet(eo, "cleared_input_tokens")
				un, ok1 := ptNonnegInt(u)
				kn, ok2 := ptNonnegInt(k)
				if !ok1 || !ok2 {
					return false, false
				}
				uses += un
				tokens += kn
			}
		}
	}
	return c > 0 || uses > 0 || tokens > 0, true
}

func bytesValidUTF8(b []byte) bool { return strings.ToValidUTF8(string(b), "�") == string(b) }

// ptPlanCompactScan plans _scan_for_compaction(store, transcript): the
// cursor JSON to store ("" = unchanged); found=true when a boundary appears
// (the caller hands off: the context reset is not ported).
func ptPlanCompactScan(rawCursor any, haveCursor bool, transcript string) (string, bool, bool) {
	st, err := os.Stat(transcript)
	if err != nil || !st.Mode().IsRegular() {
		return "", false, true
	}
	size := st.Size()
	// _load_compact_cursor
	var paths pyObj
	var seen []any
	var cm pyObj
	if haveCursor {
		if s, ok := rawCursor.(string); ok && s != "" {
			v, err := pyJSONLoads(s)
			if err == errPyJSONUnsure {
				return "", false, false
			}
			if cur, ok := v.(pyObj); err == nil && ok {
				pv, _ := pyObjGet(cur, "paths")
				if po, ok := pv.(pyObj); ok {
					for _, kv := range po {
						n, ok := kv.v.(json.Number)
						if !ok || !pyNumberIsInt(n) {
							return "", false, false // int() of a non-int: not followed
						}
						i, err := strconv.ParseInt(pyIntRepr(n), 10, 64)
						if err != nil {
							return "", false, false
						}
						paths = append(paths, pyKV{kv.k, json.Number(strconv.FormatInt(max(0, i), 10))})
					}
				} else if _, legacy := pyObjGet(cur, "path"); legacy {
					return "", false, false // the pre-map single-slot shape
				}
				sv, _ := pyObjGet(cur, "seen")
				if sl, ok := sv.([]any); ok {
					for _, x := range sl {
						if s, ok := x.(string); ok {
							seen = append(seen, s)
						}
					}
				} else if pyTruthyAny(sv) {
					return "", false, false
				}
				cv, _ := pyObjGet(cur, "cm")
				if co, ok := cv.(pyObj); ok {
					for _, kv := range co {
						l, ok := kv.v.([]any)
						if !ok || len(l) != 3 {
							continue
						}
						var w []any
						for _, x := range l {
							n, ok := x.(json.Number)
							if !ok || !pyNumberIsInt(n) {
								return "", false, false
							}
							i, err := strconv.ParseInt(pyIntRepr(n), 10, 64)
							if err != nil {
								return "", false, false
							}
							w = append(w, json.Number(strconv.FormatInt(max(0, i), 10)))
						}
						cm = append(cm, pyKV{kv.k, w})
					}
				}
			}
		}
	}
	offset := int64(0)
	if v, ok := pyObjGet(paths, transcript); ok {
		offset, _ = strconv.ParseInt(string(v.(json.Number)), 10, 64)
	}
	if offset > size {
		offset = 0
	}
	if offset == size {
		return "", false, true
	}
	if size-offset > 64<<20 {
		return "", false, false // Python's 0.25 s scan budget may stop early
	}
	f, err := os.Open(transcript)
	if err != nil {
		return "", false, true // OSError: False
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", false, true
	}
	data, err := io.ReadAll(io.LimitReader(f, size-offset))
	if err != nil {
		return "", false, true
	}
	cut := bytes.LastIndexByte(data, '\n')
	pos := offset
	if cut >= 0 {
		complete := data[:cut+1]
		if ptHasCompactMarker(complete) {
			for _, line := range bytes.Split(complete, []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				b, ok := ptCompactBoundary(line)
				if !ok {
					return "", false, false
				}
				if b {
					// Any boundary id: either new (invalidates) or already seen
					// (needs the seen/watermark bookkeeping): hand off both.
					return "", true, true
				}
			}
		}
		pos += int64(len(complete))
	}
	if pos == offset {
		return "", false, true
	}
	// paths.pop(path); paths[path] = pos; evict the oldest beyond 32.
	var np pyObj
	for _, kv := range paths {
		if kv.k != transcript {
			np = append(np, kv)
		}
	}
	np = append(np, pyKV{transcript, json.Number(strconv.FormatInt(pos, 10))})
	for len(np) > 32 {
		ev := np[0].k
		np = np[1:]
		var nc pyObj
		for _, kv := range cm {
			if kv.k != ev {
				nc = append(nc, kv)
			}
		}
		cm = nc
	}
	if len(seen) > 256 {
		seen = seen[len(seen)-256:]
	}
	if np == nil {
		np = pyObj{}
	}
	if seen == nil {
		seen = []any{}
	}
	payload := pyObj{{"v", 2}, {"paths", np}, {"seen", seen}}
	if len(cm) > 0 {
		payload = append(payload, pyKV{"cm", cm})
	}
	return pyDumps(payload, true, false), false, true
}

// ---- the cat job -------------------------------------------------------------------

type ptCatJob struct {
	storeID     string
	cursor      string // set_meta(compact_scan_cursor) ("" = no write)
	store       bool   // SessionStore(store_id) is opened
	upsert      []any  // the file_reads row to record (nil = none)
	archive     bool
	sid, key    string
	candidate   string // emitted output ("" = not_read_only/cat_file_read)
	stdout      string
	logCommand  string
	removedToks int64
}

// ptCatPlan plans hook_try_cat_reread; isCat=false when the command is not a
// bare unranged cat (the hook goes on to its next gate).
func ptCatPlan(in map[string]any, command, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv, storeID string) (*ptCatJob, bool, bool) {
	cwdV := in["cwd"]
	cwd := ""
	if pyTruthy(cwdV) {
		s, ok := cwdV.(string)
		if !ok {
			return nil, false, false
		}
		cwd = s
	}
	if _, isCat, ok := ptParseUnrangedCat(command, cwd); !ok {
		return nil, false, false
	} else if !isCat {
		return nil, false, true
	}
	j := &ptCatJob{storeID: storeID, stdout: stdout}
	strOf := func(k string) (string, bool) {
		v := in[k]
		if !pyTruthy(v) {
			return "", true
		}
		s, ok := v.(string)
		return s, ok
	}
	transcript, ok1 := strOf("transcript_path")
	tuid, ok2 := strOf("tool_use_id")
	if !ok1 || !ok2 {
		return nil, false, false
	}
	// try_bash_reread_unchanged
	if sessionEnv == "" || storeID == "" {
		return j, true, true
	}
	if (exitCode != nil && exitNonZero) || pyStrip(stderr) != "" {
		return j, true, true
	}
	if stdout == "" || strings.Contains(stdout, "\x00") || pyStrLen(stdout) < 500 || len(pySplitlines(stdout)) < 15 {
		return j, true, true
	}
	fp, found, ok := ptParseUnrangedCat(command, cwd)
	if !ok {
		return nil, false, false
	}
	if !found || fp == "" || ptCatPathUnusable(fp) || transcript == "" {
		return j, true, true
	}
	if tst, err := os.Stat(transcript); err != nil || !tst.Mode().IsRegular() {
		return j, true, true
	}
	st, err := os.Stat(fp)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 500 {
		return j, true, true
	}
	if !ptSessionIDOK(storeID) {
		return nil, false, false
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		return nil, false, false
	}
	j.store = true
	store := newPtStore(snap, storeID)
	var rawCursor any
	haveCursor := false
	db, exists := pyConnectRO(store.dbPath, 50*time.Millisecond)
	if exists {
		defer db.close()
		if row, err := db.queryRow("SELECT value FROM session_meta WHERE key = ?", "compact_scan_cursor"); err == nil && row != nil {
			rawCursor, haveCursor = row[0], true
		}
	}
	cursor, foundBoundary, ok := ptPlanCompactScan(rawCursor, haveCursor, transcript)
	if !ok || foundBoundary {
		if foundBoundary {
			ptHandOff("bash_cat_compaction")
		}
		return nil, false, false // a compaction boundary: reset_context_state is not ported
	}
	j.cursor = cursor
	real, ok := ptResolveExisting(fp)
	if !ok {
		return nil, false, false
	}
	var entry map[string]any
	lookup := func(p string) (map[string]any, bool) {
		if !exists {
			return nil, true
		}
		m, err := db.queryRowMap("SELECT * FROM file_reads WHERE file_path = ?", p)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return nil, true
			}
			return nil, false
		}
		return m, true
	}
	if entry, ok = lookup(fp); !ok {
		return nil, false, false
	}
	if entry == nil && real != fp {
		if entry, ok = lookup(real); !ok {
			return nil, false, false
		}
	}
	now := ptNow()
	proves, ok := ptCatEntryProves(entry, st, tuid, now)
	if !ok {
		return nil, false, false
	}
	if !proves {
		readCount := int64(0)
		if entry != nil {
			n, ok := pyColInt(entry["read_count"])
			if entry["read_count"] != nil && !ok {
				return nil, false, false
			}
			readCount = n
		}
		j.upsert = []any{fp, st.ModTime().UnixNano(), st.Size(), "[[0, 0]]", ptTokensFromBytes(st.Size()), readCount + 1,
			nil, now, "", "", int64(0), "", 0.0, tuid, int64(0)}
		return j, true, true
	}
	lines := len(pySplitlines(stdout))
	note := fmt.Sprintf("[Token Optimizer: %s (%d lines, lines 1-%d, %d bytes) is unchanged since your earlier full read in this session.]",
		filepath.Base(fp), lines, lines, st.Size())
	// archive_and_wrap(command, stdout, note, session_id=sid)
	sid := sessionEnv
	if !ptSessionIDOK(sid) {
		return nil, false, false
	}
	vis, eg := ptVisRegex(), ptEmitGateRegex()
	if vis == nil || eg == nil {
		return nil, false, false
	}
	j.archive, j.sid = true, sid
	j.key = ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ptExpandCommand(j.key)
	if !ok {
		return nil, false, false
	}
	if _, ok := redactCredentials(stdout, false); !ok {
		return nil, false, false
	}
	wrapped := ptEnforceBaselineSafe(vis, ptBuildArchivePointer(note, pyStrLen(stdout), expand), stdout, true,
		ptBuildArchivePointer("", pyStrLen(stdout), expand), false, 2206)
	j.candidate = ptGateOrNone(eg, stdout, wrapped, "bash_reread_unchanged", "Bash", command, exitCode, true)
	if j.candidate == "" {
		return j, true, true
	}
	red, ok := redactCredentials(command, false)
	if !ok {
		return nil, false, false
	}
	j.logCommand = pyHead(red, 100)
	j.removedToks = max(0, ptTokensOf(stdout)-ptTokensOf(j.candidate))
	if !ptCompressionLogSure() {
		return nil, false, false
	}
	return j, true, true
}

// ptCatEntryProves is _entry_proves_full_unchanged_in_context; ok=false
// when a stored value is one int()/float()/json.loads would read differently.
func ptCatEntryProves(entry map[string]any, st os.FileInfo, tuid string, now float64) (bool, bool) {
	if entry == nil {
		return false, true
	}
	num := func(k string) (int64, bool) {
		v := entry[k]
		if v == nil {
			return 0, true
		}
		return pyColInt(v)
	}
	mt, ok1 := num("mtime_ns")
	sz, ok2 := num("size_bytes")
	if !ok1 || !ok2 {
		return false, false
	}
	if mt != st.ModTime().UnixNano() || sz != st.Size() {
		return false, true
	}
	if tuid != "" && entry["last_tool_use_id"] == any(tuid) {
		return false, true
	}
	full := false
	if rs, ok := entry["ranges_seen"].(string); ok && rs != "" {
		v, err := pyJSONLoads(rs)
		if err == errPyJSONUnsure {
			return false, false
		}
		if list, ok := v.([]any); err == nil && ok {
			for _, r := range list {
				if pair, ok := r.([]any); ok && len(pair) == 2 && pyIntZero(pair[0]) && pyIntZero(pair[1]) {
					full = true
				}
			}
		}
	} else if entry["ranges_seen"] != nil && entry["ranges_seen"] != "" {
		return false, false
	}
	if !full {
		return false, true
	}
	if rt := entry["last_replacement_type"]; rt != nil && rt != "" {
		return false, true
	}
	la, ok := ptColFloat(entry["last_access"])
	if entry["last_access"] == nil {
		la, ok = 0, true
	}
	if !ok {
		return false, false
	}
	if la <= 0 || now-la > 3600 {
		return false, true
	}
	return true, true
}

// pyIntZero: v == 0 for a JSON number (0, 0.0, false).
func pyIntZero(v any) bool {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err == nil && f == 0
	case bool:
		return !x
	case float64:
		return x == 0
	}
	return false
}

// run performs the store writes and the archive; it returns the emitted
// output ("" = the not_read_only/cat_file_read row).
func (j *ptCatJob) run(r *ptRun, covSID string) string {
	if j == nil {
		return ""
	}
	if j.store {
		s := newPtStore(r.snap, j.storeID)
		if db, err := s.connect(); err == nil {
			if j.cursor != "" {
				if _, err := db.exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", j.cursor); err == nil {
					_ = db.commit()
				}
			}
			if j.upsert != nil {
				if _, err := db.exec(ptFileReadsUpsertSQL, j.upsert...); err == nil {
					_ = db.commit()
				} else {
					_ = db.rollback()
				}
			}
		}
		s.close()
	}
	if !j.archive {
		return ""
	}
	r.redactStatus()
	if !ptArchiveOriginal(r.snap, j.sid, j.key, j.stdout) || j.candidate == "" {
		return ""
	}
	ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: "bash_reread_unchanged", sessionID: covSID, commandPattern: j.logCommand,
		tier: "measured", verified: true, qualityPreserved: true,
		originalTokens: ptEstimateTokens(j.stdout), compressedTokens: ptEstimateTokens(j.candidate)})
	return j.candidate
}

const ptFileReadsUpsertSQL = `INSERT INTO file_reads
               (file_path, mtime_ns, size_bytes, ranges_seen, tokens_est,
                read_count, content_hash, last_access,
                last_replacement_fingerprint, last_replacement_type,
                repeat_replacement_count, last_structure_reason,
                last_structure_confidence, last_tool_use_id, delta_debit_tokens)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 mtime_ns=excluded.mtime_ns,
                 size_bytes=excluded.size_bytes,
                 ranges_seen=excluded.ranges_seen,
                 tokens_est=excluded.tokens_est,
                 read_count=excluded.read_count,
                 content_hash=excluded.content_hash,
                 last_access=excluded.last_access,
                 last_replacement_fingerprint=excluded.last_replacement_fingerprint,
                 last_replacement_type=excluded.last_replacement_type,
                 repeat_replacement_count=excluded.repeat_replacement_count,
                 last_structure_reason=excluded.last_structure_reason,
                 last_structure_confidence=excluded.last_structure_confidence,
                 last_tool_use_id=excluded.last_tool_use_id,
                 delta_debit_tokens=excluded.delta_debit_tokens
            `
