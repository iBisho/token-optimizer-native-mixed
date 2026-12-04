package main

// ups_resume_credit.go: continuity._log_resume_lean_savings, the savings a lean
// resume books (event "resume_lean": the cold `--resume` reload the lean
// block replaced). Python books it while the block is built, before the
// once-per-session dedup, and it never raises.
//
// Native: the decisions that write nothing. The target was credited before
// (one credit per target session, ever) or the avoided context is not larger
// than the shared prefix plus the block. A credit that must be written
// (rate card of the exact model, the INSERT) is ups_resume_book.go's job.

import (
	"bytes"
	"os"
	"time"
)

const (
	upsResumeSharedPrefix = 30000 // _RESUME_LEAN_SHARED_PREFIX_TOKENS
	upsResumeTailBytes    = 4_000_000
)

// upsResumeAlreadyCredited is _resume_lean_already_credited(sid_safe): a
// resume_lean row of the target exists. A trends.db that does not exist yet
// answers False; one _init_trends_db would still migrate hands off.
func (e *ptQEnv) upsResumeAlreadyCredited(sidSafe string) (credited, haveDB bool) {
	path, ok := e.trendsDB()
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	if !ptQExists(path) {
		return false, false
	}
	if !e.trendsReady() {
		ptQFail("trends.db that _init_trends_db would still migrate")
	}
	db, ok := pyConnectRO(path, 5*time.Second)
	if !ok {
		ptQFail("trends.db this port cannot open")
	}
	defer db.close()
	row, err := db.queryRow("SELECT 1 FROM savings_events WHERE event_type='resume_lean' "+
		"AND (session_id = ? OR session_uuid = ?) LIMIT 1", sidSafe, sidSafe)
	if err != nil {
		return false, true // sqlite3.Error: False
	}
	return row != nil, true
}

// upsSplitLines is bytes.splitlines(): \n, \r and \r\n end a line.
func upsSplitLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\n':
			out = append(out, data[start:i])
			start = i + 1
		case '\r':
			out = append(out, data[start:i])
			if i+1 < len(data) && data[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

// upsLastTurnContext is _transcript_last_turn(sid_safe)'s context_tokens:
// the last non-sidechain assistant row of the transcript's final 4 MB with a
// positive context. ok=false is Python's None (no transcript, no such row, an
// OSError).
func (e *ptQEnv) upsLastTurnContext(sidSafe string) (int64, bool) {
	path := e.upsSessionTranscript(sidSafe)
	if path == "" {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, false
	}
	size := st.Size()
	var data []byte
	buf := make([]byte, 0, min(size, upsResumeTailBytes))
	if size > upsResumeTailBytes {
		if _, err := f.Seek(size-upsResumeTailBytes, 0); err != nil {
			return 0, false
		}
	}
	rd := make([]byte, 1<<16)
	for {
		n, err := f.Read(rd)
		buf = append(buf, rd[:n]...)
		if err != nil {
			break
		}
	}
	data = buf
	if size > upsResumeTailBytes { // f.readline(): drop the partial line at the seek point
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	lines := upsSplitLines(data)
	for i := len(lines) - 1; i >= 0; i-- {
		raw := lines[i]
		if !bytes.Contains(raw, []byte(`"usage"`)) || !bytes.Contains(raw, []byte(`"assistant"`)) {
			continue
		}
		if !utf8Valid(raw) || bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || bytes.IndexByte(raw, 0) >= 0 {
			ptQFail("transcript line json.loads(bytes) may decode differently")
		}
		v, err := pyJSONLoads(string(raw))
		if err == errPyJSONUnsure {
			ptQFail("transcript JSON this port cannot judge")
		}
		if err != nil {
			continue
		}
		d, isObj := v.(pyObj)
		if !isObj || ptQGet(d, "type", nil) != "assistant" || ptQTruthy(ptQGet(d, "isSidechain", nil)) {
			continue
		}
		var msg pyObj
		if m := ptQGet(d, "message", nil); ptQTruthy(m) {
			o, isO := m.(pyObj)
			if !isO {
				continue
			}
			msg = o
		}
		var usage pyObj
		if u := ptQGet(msg, "usage", nil); ptQTruthy(u) {
			o, isO := u.(pyObj)
			if !isO {
				continue
			}
			usage = o
		}
		ctx := ptQContextTokenCount(ptQContextUsage(usage))
		if ctx <= 0 {
			continue
		}
		return ctx, true
	}
	return 0, false
}

// upsCheckResumeCredit plans _log_resume_lean_savings(target, block): it
// returns when Python writes nothing and hands off when it would write a row.
func (e *ptQEnv) upsCheckResumeCredit(target, block string) {
	sidSafe := ptSanitizeSessionID(target)
	if sidSafe == "" {
		return
	}
	if credited, _ := e.upsResumeAlreadyCredited(sidSafe); credited {
		return
	}
	leanTokens := ptEstimateTokens(block)
	ctx, ok := e.upsLastTurnContext(sidSafe)
	if !ok {
		ptQFail("resume credit from the checkpoint working set (session store)")
	}
	if ctx-upsResumeSharedPrefix-leanTokens <= 0 {
		return
	}
	ptQFail("resume_lean savings credit that must be written")
}
