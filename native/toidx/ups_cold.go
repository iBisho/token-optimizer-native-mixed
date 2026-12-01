package main

// ups_cold.go: the cold-session guard of the UserPromptSubmit runner
// (_measure/cold_guard.py evaluate, Windows branch: no setitimer, so the last
// assistant usage comes from _bounded_last_usage, the final 1 MiB of the
// transcript).
//
// Only the decision "pass" is native, and only when it has no side effect:
// every path that would warn, hold the prompt or write a marker (an idle gap
// of an hour or more on a context of 300K or more that was not told yet)
// hands the hook to Python, which also owns the price card, the marker
// publish and the checkpoint of the "ask" mode.

import (
	"crypto/sha256"
	"encoding/hex"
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
// assistant row of the final 1 MiB with a non-empty usage.
func upsColdLastUsage(path string) (usage pyObj, ts any, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, nil, false
	}
	start := max(0, size-upsColdTailBytes)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, nil, false
	}
	buf := make([]byte, upsColdTailBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, nil, false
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
		model := upsPyOr(ptQGet(msg, "model", nil), ptQGet(row, "model", nil))
		if !isU || len(u) == 0 || model == "<synthetic>" {
			continue
		}
		return u, upsPyOr(ptQGet(row, "timestamp", nil), ptQGet(row, "ts", nil)), true
	}
	return nil, nil, false
}

// upsColdGuardPass reports that cold_guard.evaluate returns {"kind": "pass"}
// without touching anything; it hands off (ptQFail) when it might not.
func (e *ptQEnv) upsColdGuardPass(in map[string]any, now time.Time) bool {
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
		return true
	}
	if _, has := in["agent_id"]; has {
		return true
	}
	if _, has := os.LookupEnv("TOKEN_OPTIMIZER_KEEPWARM_PING"); has {
		return true
	}
	if !sidIsStr || !upsSessionIDRe.MatchString(sid) {
		return true
	}
	mode := "warn"
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_COLD_GUARD"); set && (v == "off" || v == "warn" || v == "ask") {
		mode = v
	} else if s, isS := e.readConfigFlag("cold_guard_mode", "warn").(string); isS && (s == "off" || s == "warn" || s == "ask") {
		mode = s
	}
	if mode == "off" {
		return true
	}

	// _transcript: the confined path must be projects/<project>/<session>.jsonl.
	tp, isTP := in["transcript_path"].(string)
	if !isTP {
		if in["transcript_path"] == nil || !pyTruthy(in["transcript_path"]) {
			return true // Path(None) raises TypeError: no transcript
		}
		ptQFail("transcript_path of an unusual type")
	}
	if tp == "" {
		return true
	}
	path, ok := e.confineTranscriptPath(tp)
	if !ok {
		return true
	}
	projects, err := filepath.EvalSymlinks(filepath.Join(e.claudeDir, "projects"))
	if err != nil {
		projects = filepath.Join(e.claudeDir, "projects")
	}
	if !samePath(filepath.Dir(filepath.Dir(path)), projects) || filepath.Base(path) != sid+".jsonl" {
		return true
	}

	usage, ts, found := upsColdLastUsage(path)
	if !found {
		return true // context 0 < 300K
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
		return true
	}
	idle := float64(now.UnixNano())/1e9 - last
	if idle < upsColdHour {
		return true
	}
	// Idle for an hour on a big context: told already for this gap?
	sum := sha256.Sum256([]byte(sid))
	marker := ptQReadJSON(filepath.Join(dir, hex.EncodeToString(sum[:])+".json"), false)
	if marker.state == ptQFileOK {
		if o, isO := marker.v.(pyObj); isO {
			if gk, isS := ptQGet(o, "gap_key", nil).(string); isS && gk == ts.(string) {
				return true
			}
		}
	}
	ptQFail("cold session: the guard warns or holds this prompt")
	return false
}
