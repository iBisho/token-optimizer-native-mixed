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

// upsLastTurn is _transcript_last_turn(sid_safe)'s (context_tokens, model, age_seconds).
type upsLastTurn struct {
	ctx     int64
	model   string // _normalize_model_name(message.model), "" for None
	age     float64
	haveAge bool
}

var upsTurnTimeRe = mustPy(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}$`, 0)

// upsLastTurnOf is _transcript_last_turn(sid_safe): the last non-sidechain
// assistant row of the transcript's final 4 MB with a positive context.
// ok=false is Python's None (no transcript, no such row, an OSError).
func (e *ptQEnv) upsLastTurnOf(sidSafe string) (upsLastTurn, bool) {
	path := e.upsSessionTranscript(sidSafe)
	if path == "" {
		return upsLastTurn{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return upsLastTurn{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return upsLastTurn{}, false
	}
	size := st.Size()
	var data []byte
	buf := make([]byte, 0, min(size, upsResumeTailBytes))
	if size > upsResumeTailBytes {
		if _, err := f.Seek(size-upsResumeTailBytes, 0); err != nil {
			return upsLastTurn{}, false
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
		turn := upsLastTurn{ctx: ctx}
		if mv := ptQGet(msg, "model", nil); mv != nil {
			if _, isStr := mv.(string); !isStr {
				ptQFail("message.model of an unusual type")
			}
			turn.model = ptQNormalizeModelName(mv)
		}
		if ts := ptQGet(d, "timestamp", nil); ptQTruthy(ts) {
			s, isStr := ts.(string)
			if !isStr {
				ptQFail("timestamp of an unusual type")
			}
			if len(s) >= 19 && ptQASCII(s[:19]) {
				head := s[:19]
				if pyMatch(upsTurnTimeRe, head) == nil {
					ptQFail("timestamp shape strptime may read differently")
				}
				// Transcript timestamps are UTC; an impossible date is a ValueError (no age).
				if at, err := time.Parse("2006-01-02T15:04:05", head); err == nil {
					turn.age = max(0.0, e.now.UTC().Sub(at).Seconds())
					turn.haveAge = true
				}
			} else if !ptQASCII(s) {
				ptQFail("timestamp with non-ASCII characters")
			}
		}
		return turn, true
	}
	return upsLastTurn{}, false
}

// upsCheckResumeCredit plans _log_resume_lean_savings(target, block, receiver):
// nil when Python writes nothing, the row it books otherwise.
func (e *ptQEnv) upsCheckResumeCredit(target, block, receiver string) *upsResumeBook {
	sidSafe := ptSanitizeSessionID(target)
	if sidSafe == "" {
		return nil
	}
	if credited, _ := e.upsResumeAlreadyCredited(sidSafe); credited {
		return nil
	}
	leanTokens := ptEstimateTokens(block)
	turn, ok := e.upsLastTurnOf(sidSafe)
	if !ok {
		ptQFail("resume credit from the checkpoint working set (session store)")
	}
	saved := turn.ctx - upsResumeSharedPrefix - leanTokens
	if saved <= 0 {
		return nil
	}
	return e.upsPlanResumeBook(sidSafe, receiver, saved, turn)
}
