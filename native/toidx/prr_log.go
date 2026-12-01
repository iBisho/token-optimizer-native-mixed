package main

// prr_log.go: the two telemetry files the Read hook appends to, byte for byte
// as Python writes them:
//
//   - <snap>/read-cache/decisions/<session>.jsonl (read_cache._log_decision):
//     json.dumps(entry, sort_keys=True), one line per decision;
//   - <snap>/diagnostics/structure_funnel.jsonl (_measure/structure_funnel):
//     json.dumps(row, separators=(",", ":")), one line per hook call that has a
//     session and a tool-use id.
//
// Both are opened in text mode "a", so on Windows each "\n" is written as
// "\r\n".

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func prrNewline() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}

// prrAppendLine is os.open(O_WRONLY|O_CREAT|O_APPEND, 0o600) + a text-mode
// write of line + "\n". Errors are the caller's to swallow.
func prrAppendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + prrNewline())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// prrSafeID is re.sub(r"[^a-zA-Z0-9_-]", "", s) or "unknown".
func prrSafeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// prrLogDecision is read_cache._log_decision: extra holds the keyword
// arguments (the line sorts every key).
func prrLogDecision(snap, decision, filePath, reason, sessionID string, extra pyObj) {
	entry := pyObj{{"ts", ptNow()}, {"decision", decision}, {"file", filePath}, {"reason", reason}, {"session", sessionID}}
	for _, kv := range extra {
		entry = pyObjSet(entry, kv.k, kv.v)
	}
	dir := filepath.Join(snap, "read-cache", "decisions")
	if err := pyMkdir(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLine(filepath.Join(dir, prrSafeID(sessionID)+".jsonl"), pyDumps(entry, true, true))
}

// prrFunnel is _measure.structure_funnel.Funnel (hashed ids, tri-state fields).
type prrFunnel struct {
	sessionKey, agentKey, toolKey string
	state                         *bool
	mtime, size, covered          *bool
	structElig                    *bool
	structReason                  *string
	exitReason                    *string
	mode                          string
	outputEmitted, eventWritten   bool
}

func prrFunnelKey(v string) string {
	if v == "" {
		return ""
	}
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func newPrrFunnel(sessionID, agentID, toolUseID, mode string) *prrFunnel {
	return &prrFunnel{sessionKey: prrFunnelKey(sessionID), agentKey: prrFunnelKey(agentID), toolKey: prrFunnelKey(toolUseID), mode: mode}
}

func prrBoolp(b bool) *bool        { return &b }
func prrStrp(s string) *string     { return &s }
func (f *prrFunnel) exit(s string) { f.exitReason = &s }

// structure is Funnel.structure(eligible, reason): a reason outside the
// funnel's set is recorded as "other".
func (f *prrFunnel) structure(eligible bool, reason string) {
	f.structElig = prrBoolp(eligible)
	switch reason {
	case "ok", "unsupported_language", "partial_range_not_supported", "empty_file", "below_min_tokens", "over_ast_caps",
		"generated_like", "ast_parse_failed", "structure_over_cap", "fallback_digest", "low_signal_structure",
		"too_large_to_parse", "parse_error", "no_keys", "no_headings", "no_structure", "unreadable":
	default:
		reason = "other"
	}
	f.structReason = &reason
}

func (f *prrFunnel) line() string {
	b := func(p *bool) string {
		switch {
		case p == nil:
			return "null"
		case *p:
			return "true"
		}
		return "false"
	}
	s := func(p *string) string {
		if p == nil {
			return "null"
		}
		return pyDumps(*p, true, false)
	}
	t := func(v bool) string {
		if v {
			return "true"
		}
		return "false"
	}
	var sb strings.Builder
	sb.WriteString(`{"timestamp":` + pyRepr(ptNow()))
	sb.WriteString(`,"session_id":` + pyDumps(f.sessionKey, true, false))
	sb.WriteString(`,"agent_id":` + pyDumps(f.agentKey, true, false))
	sb.WriteString(`,"tool_use_id":` + pyDumps(f.toolKey, true, false))
	sb.WriteString(`,"hook_entered":true`)
	sb.WriteString(`,"state_found":` + b(f.state))
	sb.WriteString(`,"mtime_match":` + b(f.mtime))
	sb.WriteString(`,"size_match":` + b(f.size))
	sb.WriteString(`,"range_covered":` + b(f.covered))
	sb.WriteString(`,"structure_eligible":` + b(f.structElig))
	sb.WriteString(`,"structure_reason":` + s(f.structReason))
	sb.WriteString(`,"exit_reason":` + s(f.exitReason))
	sb.WriteString(`,"mode":` + pyDumps(f.mode, true, false))
	sb.WriteString(`,"output_emitted":` + t(f.outputEmitted))
	sb.WriteString(`,"event_written":` + t(f.eventWritten) + `}`)
	return sb.String()
}

// finish is Funnel.finish() with the structure_funnel.append sink.
func (f *prrFunnel) finish(snap string) {
	if f.sessionKey == "" || f.toolKey == "" {
		return
	}
	dir := filepath.Join(snap, "diagnostics")
	if err := pyMkdir(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLine(filepath.Join(dir, "structure_funnel.jsonl"), f.line())
}
