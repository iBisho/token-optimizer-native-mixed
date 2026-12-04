package main

// ups_cold.go: the cold-session guard of the UserPromptSubmit runner
// (_measure/cold_guard.py evaluate, Windows branch: no setitimer, so the last
// assistant usage comes from _bounded_last_usage, the final 1 MiB of the
// transcript).
//
// Native: "pass" (no side effect) and "warn" (an idle gap of an hour or more
// on a context of 300K or more that was not told yet: the systemMessage, the
// marker publish under its lease and the compression event, ups_cold_warn.go).
// The "ask" mode (a checkpoint captured in a worker process, a held prompt)
// stays with Python.

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	upsColdMinContext = 300_000
	upsColdHour       = 3600
	upsColdRetention  = 14 * 86400
	upsColdTailBytes  = 1024 * 1024
)

var (
	upsSessionIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	upsColdMarkerRe = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)
)

// upsPyOr is `a or b or c`: the first truthy value, else the last.
func upsPyOr(vals ...any) any {
	var last any
	for _, v := range vals {
		last = v
		if pyTruthy(v) {
			return v
		}
	}
	return last
}

// upsColdPrune is _prune's scan: a marker older than the retention window
// would be removed under a lease, which Python does. Hands off then.
func upsColdPrune(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := float64(now.UnixNano())/1e9 - upsColdRetention
	for _, en := range entries {
		if !upsColdMarkerRe.MatchString(en.Name()) {
			continue
		}
		li, err := os.Lstat(filepath.Join(dir, en.Name()))
		if err != nil || !li.Mode().IsRegular() {
			continue
		}
		if float64(li.ModTime().UnixNano())/1e9 < cutoff {
			ptQFail("cold-guard marker older than the retention window (pruned under a lease)")
		}
	}
}

// upsColdLastUsage is _bounded_last_usage(path): the last main-session
// assistant row of the final 1 MiB with a non-empty usage, with its model
// (message.model or row.model) and timestamp.
func upsColdLastUsage(path string) (usage pyObj, model any, ts any, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, nil, nil, false
	}
	start := max(0, size-upsColdTailBytes)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, nil, nil, false
	}
	buf := make([]byte, upsColdTailBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, nil, nil, false
	}
	lines := strings.Split(string(buf[:n]), "\n")
	if start > 0 {
		lines = lines[1:]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !utf8.ValidString(line) || strings.HasPrefix(line, "\xef\xbb\xbf") || strings.ContainsRune(line, 0) {
			ptQFail("transcript line json.loads(bytes) may decode differently")
		}
		v, err := pyJSONLoads(line)
		if err != nil {
			if err == errPyJSONUnsure {
				ptQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		row, isDict := v.(pyObj)
		if !isDict {
			continue
		}
		if ptQTruthy(ptQGet(row, "isSidechain", nil)) || ptQTruthy(ptQGet(row, "agentId", nil)) || ptQTruthy(ptQGet(row, "teamName", nil)) {
			continue
		}
		msg, isMsg := ptQGet(row, "message", nil).(pyObj)
		if ptQGet(row, "type", nil) != "assistant" || !isMsg {
			continue
		}
		u, isU := ptQGet(msg, "usage", nil).(pyObj)
		m := upsPyOr(ptQGet(msg, "model", nil), ptQGet(row, "model", nil))
		if !isU || len(u) == 0 || m == "<synthetic>" {
			continue
		}
		return u, m, upsPyOr(ptQGet(row, "timestamp", nil), ptQGet(row, "ts", nil)), true
	}
	return nil, nil, nil, false
}

// upsColdGuard is cold_guard.evaluate on this port: nil is {"kind": "pass"}
// without touching anything, a *upsColdWarn the "warn" decision; it hands off
// (ptQFail) when Python might do something else (the "ask" mode, ask-mode
// marker history, state it cannot read).
func (e *ptQEnv) upsColdGuard(in map[string]any, now time.Time) *upsColdWarn {
	snap, ok := ptSnapshotDir()
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	dir := filepath.Join(snap, "cold-guard")
	upsColdPrune(dir, now)

	prompt := upsPyOr(in["prompt"], in["current_prompt"], in["user_prompt"])
	sid, sidIsStr := in["session_id"].(string)
	text, isStr := prompt.(string)
	if !isStr || pyStrip(text) == "" || strings.HasPrefix(pyLstrip(text), "/") {
		return nil
	}
	if _, has := in["agent_id"]; has {
		return nil
	}
	if _, has := os.LookupEnv("TOKEN_OPTIMIZER_KEEPWARM_PING"); has {
		return nil
	}
	if !sidIsStr || !upsSessionIDRe.MatchString(sid) {
		return nil
	}
	mode := "warn"
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_COLD_GUARD"); set && (v == "off" || v == "warn" || v == "ask") {
		mode = v
	} else if s, isS := e.readConfigFlag("cold_guard_mode", "warn").(string); isS && (s == "off" || s == "warn" || s == "ask") {
		mode = s
	}
	if mode == "off" {
		return nil
	}

	// _transcript: the confined path must be projects/<project>/<session>.jsonl.
	tp, isTP := in["transcript_path"].(string)
	if !isTP {
		if in["transcript_path"] == nil || !pyTruthy(in["transcript_path"]) {
			return nil // Path(None) raises TypeError: no transcript
		}
		ptQFail("transcript_path of an unusual type")
	}
	if tp == "" {
		return nil
	}
	path, ok := e.upsConfineTranscript(tp)
	if !ok {
		return nil
	}
	projects, ok := upsResolveNonStrict(filepath.Join(e.claudeDir, "projects"))
	if !ok {
		ptQFail("projects directory that does not resolve")
	}
	if !samePath(filepath.Dir(filepath.Dir(path)), projects) || filepath.Base(path) != sid+".jsonl" {
		return nil
	}

	usage, model, ts, found := upsColdLastUsage(path)
	if !found {
		return nil // context 0 < 300K
	}
	context := ptQContextTokenCount(usage)
	var last float64
	haveLast := false
	if ts != nil {
		s, isS := ts.(string)
		if !isS {
			ptQFail("timestamp of an unusual type")
		}
		ep, st := e.isoEpoch(strings.ReplaceAll(s, "Z", "+00:00"), false)
		switch st {
		case ptQISOOK:
			last, haveLast = ep, true
		case ptQISOUnsure:
			ptQFail("timestamp this port cannot parse")
		}
	}
	if context < upsColdMinContext || !haveLast {
		return nil
	}
	idle := float64(now.UnixNano())/1e9 - last
	if idle < upsColdHour {
		return nil
	}
	// Idle for an hour on a big context: told already for this gap?
	marker := upsColdMarkerPath(dir, sid)
	cur := ptQReadJSON(marker, false)
	switch cur.state {
	case ptQFileMissing:
	case ptQFileOK:
		o, isO := cur.v.(pyObj)
		if !isO {
			ptQFail("cold-guard marker that is not a dict")
		}
		if gk, isS := ptQGet(o, "gap_key", nil).(string); isS && gk == ts.(string) {
			return nil
		}
		if upsColdHasBlocks(o) {
			ptQFail("cold-guard marker with ask-mode history")
		}
	default:
		ptQFail("cold-guard marker this port cannot read")
	}
	if mode == "ask" {
		ptQFail("cold guard ask mode: checkpoint capture in a worker process")
	}
	return e.upsPlanColdWarn(dir, marker, sid, filepath.Base(filepath.Dir(path)), ts.(string), model, usage, context, idle, now)
}
