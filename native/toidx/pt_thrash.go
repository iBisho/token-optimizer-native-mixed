package main

// pt_thrash.go: thrash_guard.check (posttool-spec.md section 8). The plan
// computes everything that does not need the store (normalised command,
// hashes, the redacted command, the failure verdict, the inline-script and
// truncating-filter flags); run() does the BEGIN IMMEDIATE read-modify-write.

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

const (
	ptStreakThreshold = 3
	ptRepeatAfter     = 3
	ptStaleSeconds    = 1800.0
	ptInlineMinChars  = 300
)

type ptThrashRegexps struct {
	opener, closing, numericErr *regexp2.Regexp
	stderrPats                  []*regexp2.Regexp
}

var (
	ptThrashOnce sync.Once
	ptThrashRe   *ptThrashRegexps
)

func ptThrashRegex() *ptThrashRegexps {
	ptThrashOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptThrashRegexps{
			opener:     c(`<<-?\s*['"]?(\w+)['"]?`, 0),
			closing:    c(`\n(\w+)(?=\n|$)`, 0),
			numericErr: c(`^\s*(?:error|fatal)\s*:\s*[-+]?[\d.]+(?:e[-+]?\d+)?\s*$`, reI),
		}
		for _, p := range []struct {
			s  string
			fl int
		}{
			{`\berror\s*:`, reI}, {`\bfatal\s*:`, reI}, {`\bpanic\s*:`, reI}, {`\bFAILED\b`, 0}, {`\bTraceback\b`, 0},
			{`\bfehler\s*:`, reI}, {`\berreur\s*:`, reI}, {`\berrore\s*:`, reI}, {`\bошибка\s*:`, reI},
			{`错误\s*[:：]`, 0}, {`錯誤\s*[:：]`, 0}, {`エラー\s*[:：]`, 0}, {`오류\s*[:：]`, 0},
		} {
			r.stderrPats = append(r.stderrPats, c(p.s, p.fl))
		}
		if firstErr == nil {
			ptThrashRe = r
		}
	})
	return ptThrashRe
}

type ptHeredoc struct {
	start, end int // rune offsets of the whole heredoc span
	opener     string
	body       string
}

// ptFindHeredocs is thrash_guard._find_all_heredocs over runes.
func ptFindHeredocs(re *ptThrashRegexps, command string) []ptHeredoc {
	rs := []rune(command)
	openers := pyFindAll(re.opener, command)
	if len(openers) == 0 {
		return nil
	}
	type cl struct{ closePos, matchEnd int }
	closing := map[string][]cl{}
	for _, m := range pyFindAll(re.closing, command) {
		delim, _, _, _ := pyreGroup(m, 1)
		after := m.Index + m.Length
		end := after
		if after < len(rs) && rs[after] == '\n' {
			end = after + 1
		}
		closing[delim] = append(closing[delim], cl{m.Index, end})
	}
	var out []ptHeredoc
	consumed := 0
	for _, m := range openers {
		if m.Index < consumed {
			continue
		}
		delim, _, _, _ := pyreGroup(m, 1)
		lineEnd := -1
		for i := m.Index + m.Length; i < len(rs); i++ {
			if rs[i] == '\n' {
				lineEnd = i
				break
			}
		}
		if lineEnd == -1 {
			continue
		}
		cands := closing[delim]
		if len(cands) == 0 {
			continue
		}
		idx := sort.Search(len(cands), func(i int) bool { return cands[i].closePos >= lineEnd })
		if idx >= len(cands) {
			continue
		}
		c := cands[idx]
		out = append(out, ptHeredoc{m.Index, c.matchEnd, string(rs[m.Index:lineEnd]), string(rs[lineEnd+1 : c.closePos])})
		consumed = c.matchEnd
	}
	return out
}

// ptNormalizeCommand is _normalize_command.
func ptNormalizeCommand(re *ptThrashRegexps, command string) string {
	hds := ptFindHeredocs(re, command)
	if len(hds) == 0 {
		return pyStrip(command)
	}
	rs := []rune(command)
	var b strings.Builder
	last := 0
	for _, h := range hds {
		b.WriteString(string(rs[last:h.start]))
		b.WriteString(h.opener)
		last = h.end
	}
	b.WriteString(string(rs[last:]))
	return pyStrip(b.String())
}

// ptSanitizeLabel is _sanitize_label.
func ptSanitizeLabel(command string) string {
	l := pyHead(command, 60)
	l = strings.ReplaceAll(l, "`", "'")
	l = strings.ReplaceAll(l, "\n", " ")
	return strings.ReplaceAll(l, "\r", " ")
}

var errShlex = errors.New("shlex ValueError")

// ptShlexSplit is shlex.split(s) (posix, no comments).
func ptShlexSplit(s string) ([]string, error) {
	var out []string
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	const (
		stWS  = 0
		stA   = 1
		stSQ  = '\''
		stDQ  = '"'
		stEsc = '\\'
	)
	state, escaped := rune(stWS), rune(0)
	var tok strings.Builder
	quoted := false
	emit := func() {
		out = append(out, tok.String())
		tok.Reset()
		quoted = false
	}
	for _, r := range s {
		switch state {
		case stWS:
			switch {
			case isWS(r):
			case r == '\\':
				escaped, state = stA, stEsc
			case r == '\'' || r == '"':
				state = r
			default:
				tok.WriteRune(r)
				state = stA
			}
		case stSQ, stDQ:
			quoted = true
			switch {
			case r == state:
				state = stA
			case r == '\\' && state == stDQ:
				escaped, state = state, stEsc
			default:
				tok.WriteRune(r)
			}
		case stEsc:
			if (escaped == stSQ || escaped == stDQ) && r != '\\' && r != escaped {
				tok.WriteRune('\\')
			}
			tok.WriteRune(r)
			state = escaped
		case stA:
			switch {
			case isWS(r):
				state = stWS
				if tok.Len() > 0 || quoted {
					emit()
				}
			case r == '\'' || r == '"':
				state = r
			case r == '\\':
				escaped, state = stA, stEsc
			default:
				tok.WriteRune(r)
			}
		}
	}
	switch state {
	case stSQ, stDQ:
		return nil, errShlex
	case stEsc:
		return nil, errShlex
	}
	if tok.Len() > 0 || quoted {
		emit()
	}
	return out, nil
}

// ptEndsWithTruncatingFilter is _ends_with_truncating_filter.
func ptEndsWithTruncatingFilter(command string) bool {
	trimmed := strings.TrimRightFunc(command, isPySpace)
	parts := strings.Split(trimmed, "|")
	last := pyStrip(parts[len(parts)-1])
	toks, err := ptShlexSplit(last)
	if err != nil || len(toks) == 0 {
		return false
	}
	cmd := toks[0]
	if i := strings.LastIndex(cmd, "/"); i >= 0 {
		cmd = cmd[i+1:]
	}
	switch cmd {
	case "tail", "head", "wc":
		return true
	case "grep", "egrep", "fgrep":
		for _, t := range toks[1:] {
			if !strings.HasPrefix(t, "-") || strings.HasPrefix(t, "--") {
				continue
			}
			cluster := t[1:]
			if cluster == "" || strings.Trim(cluster, "cm0123456789") != "" {
				continue
			}
			return true // only c, m and digits, at least one: a count or a cap
		}
	}
	return false
}

// ptTextHasFailure is _text_has_failure (anchored=False).
func ptTextHasFailure(re *ptThrashRegexps, text string) bool {
	for _, line := range pySplitlines(text) {
		if pyMatch(re.numericErr, line) != nil {
			continue
		}
		for _, p := range re.stderrPats {
			if pySearch(p, line) != nil {
				return true
			}
		}
	}
	return false
}

var ptFailureHints = []string{":", "Traceback", "FAILED", "Error", "error", "fatal", "panic", "Fehler", "erreur", "errore"}

// ptLooksLikeFailure is thrash_guard._looks_like_failure (combined_output
// False); ok=false when the scanned text holds characters the Python re
// layer cannot judge exactly.
func ptLooksLikeFailure(re *ptThrashRegexps, stdout, stderr string, exitCode *int64, exitNonZero, redirected bool) (bool, bool) {
	if exitCode != nil {
		return exitNonZero, true
	}
	if stderr == "" && stdout == "" {
		return false, true
	}
	potential := false
	for _, text := range []string{stderr, map[bool]string{true: stdout, false: ""}[redirected]} {
		if text != "" && rdContainsAny(text, ptFailureHints) {
			potential = true
			break
		}
	}
	if !potential {
		return false, true
	}
	check := func(t string) (bool, bool) {
		if pyCaseRisky(t) || pyUnicodeRisky(t) {
			return false, false
		}
		return ptTextHasFailure(re, t), true
	}
	if stderr != "" {
		hit, ok := check(stderr)
		if !ok || hit {
			return hit, ok
		}
	}
	if stdout != "" && redirected {
		return check(stdout)
	}
	return false, true
}

// ptThrashJob is one planned thrash_guard.check call.
type ptThrashJob struct {
	storeID, sessionID string
	cmdHash, outHash   string
	safeCommand        string
	isFail             bool
	hasInline          bool
	truncating         bool
}

// ptThrashPlan: job=nil with ok=true means check() returns None before
// touching the store.
func ptThrashPlan(command, output, stderr string, exitCode *int64, exitNonZero bool, storeID, sessionID string) (*ptThrashJob, bool) {
	if command == "" || output == "" || utf8.RuneCountInString(output) < 2 {
		return nil, true
	}
	if sessionID == "" {
		return nil, true
	}
	if !ptSessionIDOK(sessionID) {
		if strings.HasSuffix(sessionID, "\n") && ptSessionIDOK(strings.TrimSuffix(sessionID, "\n")) {
			return nil, false // `$` accepts a trailing newline: an odd store name, not reproduced
		}
		return nil, true
	}
	identity := storeID
	if identity == "" {
		identity = sessionID
	}
	if !ptSessionIDOK(identity) {
		if strings.HasSuffix(identity, "\n") {
			return nil, false
		}
		return nil, true
	}
	re := ptThrashRegex()
	if re == nil || pyUnicodeRisky(command) {
		return nil, false
	}
	normalized := ptNormalizeCommand(re, command)
	safe, ok := redactCredentials(normalized, true)
	if !ok {
		return nil, false
	}
	isFail, ok := ptLooksLikeFailure(re, output, stderr, exitCode, exitNonZero, strings.Contains(command, "2>&1"))
	if !ok {
		return nil, false
	}
	hasInline := false
	if hds := ptFindHeredocs(re, command); len(hds) > 0 {
		hasInline = pyStrLen(hds[0].body) >= ptInlineMinChars
	}
	return &ptThrashJob{
		storeID: identity, sessionID: sessionID,
		cmdHash: ptSHA256Hex(normalized), outHash: ptSHA256Hex(output),
		safeCommand: pyHead(safe, 500), isFail: isFail, hasInline: hasInline,
		truncating: ptEndsWithTruncatingFilter(command),
	}, true
}

// colIntOr is int(v or 0) for a column value.
func colIntOr(v any) int64 {
	if !ptColTruthy(v) {
		return 0
	}
	n, _ := pyColInt(v)
	return n
}

func colIntOrNone(v any) *int64 {
	if v == nil {
		return nil
	}
	n, _ := pyColInt(v)
	return &n
}

func colFloatOr(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	}
	return 0
}

func nullable(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// run is the store part of check(); it returns the nudge ("" = None).
func (j *ptThrashJob) run(r *ptRun) (nudge string) {
	if j == nil {
		return ""
	}
	r.redactStatus()
	now := ptNow()
	store := newPtStore(r.snap, j.storeID)
	activity := store
	if j.storeID != j.sessionID {
		activity = newPtStore(r.snap, j.sessionID)
		defer activity.close()
	}
	defer store.close()
	if db, err := store.connect(); err == nil {
		_ = db.begin("BEGIN IMMEDIATE")
	}
	db, err := store.connect()
	if err != nil {
		return ""
	}
	cols := []string{"command_hash", "command_text", "output_hash", "streak", "nudged_streak", "last_ts",
		"fail_streak", "fail_nudged_streak", "inline_run_count", "inline_nudged_count"}
	row, err := db.queryRow("SELECT "+strings.Join(cols, ", ")+" FROM command_run_streaks WHERE command_hash = ?", j.cmdHash)
	if err != nil {
		return ""
	}
	prior := map[string]any{}
	if row != nil {
		for i, c := range cols {
			prior[c] = row[i]
		}
	}
	hasPrior := row != nil
	fresh := !hasPrior || now-colFloatOr(prior["last_ts"]) > ptStaleSeconds
	sameOut := hasPrior && prior["output_hash"] == any(j.outHash)
	workspaceChanged := false
	if hasPrior && !fresh && sameOut {
		if adb, err := activity.connect(); err == nil {
			if row, err := adb.queryRow("SELECT 1 FROM activity_log WHERE tool_bucket = 'edit' AND timestamp > ? LIMIT 1",
				colFloatOr(prior["last_ts"])); err == nil && row != nil {
				workspaceChanged = true
			}
		}
	}
	var streak int64 = 1
	var nudged *int64
	if hasPrior && sameOut && !fresh && !workspaceChanged {
		streak = colIntOr(prior["streak"]) + 1
		nudged = colIntOrNone(prior["nudged_streak"])
	}
	threshold := int64(ptStreakThreshold)
	if j.truncating {
		threshold = 2 * ptStreakThreshold
	}
	fireIdentical := streak >= threshold && (nudged == nil || streak >= *nudged+ptRepeatAfter)

	failThreshold := ptEnvIntOr("TOKEN_OPTIMIZER_FAIL_STREAK_THRESHOLD", 3)
	inlineThreshold := ptEnvIntOr("TOKEN_OPTIMIZER_INLINE_SCRIPT_THRESHOLD", 8)
	var failStreak int64
	var failNudged *int64
	switch {
	case fresh:
		if j.isFail {
			failStreak = 1
		}
	case !j.isFail:
	case sameOut:
	default:
		failStreak = colIntOr(prior["fail_streak"]) + 1
		failNudged = colIntOrNone(prior["fail_nudged_streak"])
	}
	fireBurn := failStreak >= failThreshold && !fireIdentical && (failNudged == nil || failStreak >= *failNudged+failThreshold)

	var inline int64
	var inlineNudged *int64
	if fresh || !j.hasInline {
		if j.hasInline {
			inline = 1
		}
	} else {
		inline = colIntOr(prior["inline_run_count"]) + 1
		inlineNudged = colIntOrNone(prior["inline_nudged_count"])
	}
	fireInline := j.hasInline && inline >= inlineThreshold && !fireIdentical && !fireBurn &&
		(inlineNudged == nil || inline >= *inlineNudged+inlineThreshold)

	nudgedOut, failNudgedOut, inlineNudgedOut := nudged, failNudged, inlineNudged
	if fireIdentical {
		nudgedOut = &streak
	}
	if fireBurn {
		failNudgedOut = &failStreak
	}
	if fireInline {
		inlineNudgedOut = &inline
	}
	if store.overSizeCap() {
		if _, err := db.exec("DELETE FROM command_run_streaks WHERE command_hash = ?", j.cmdHash); err == nil {
			_ = db.commit()
		}
		// upsert returns early; check() still formats a nudge.
	} else {
		if _, err := db.exec(`INSERT OR REPLACE INTO command_run_streaks
               (command_hash, command_text, output_hash, streak,
                nudged_streak, last_ts, fail_streak, fail_nudged_streak,
                inline_run_count, inline_nudged_count)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            `, j.cmdHash, pyHead(j.safeCommand, 500), j.outHash, streak, nullable(nudgedOut), now,
			failStreak, nullable(failNudgedOut), inline, nullable(inlineNudgedOut)); err != nil {
			return ""
		}
		if err := db.commit(); err != nil {
			return ""
		}
	}
	label := ptSanitizeLabel(j.safeCommand)
	switch {
	case fireIdentical:
		return fmt.Sprintf("[Token Optimizer: `%s` has run %d times this session with byte-identical output. "+
			"Before running again, state what you expect to differ; prefer a targeted edit over rewriting the whole file.]", label, streak)
	case fireBurn:
		return fmt.Sprintf("[Token Optimizer: `%s` has failed %d times this session with different output. "+
			"Re-running it will likely fail again; consider changing the approach, or state plainly what is blocking you.]", label, failStreak)
	case fireInline:
		return fmt.Sprintf("[Token Optimizer: `%s` has been run %d times this session with an inline script; "+
			"save the script to a file and run that file instead, so it is not re-sent every turn.]", label, inline)
	}
	return ""
}

// ptEnvIntOr is int(os.environ.get(name, default)) at import time; a value
// int() rejects would make the module import fail (the guard then does
// nothing): ptThrashEnvOK refuses those before planning.
func ptEnvIntOr(name string, def int64) int64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	n, _ := pyParseIntStr(v)
	return n
}

// ptThrashEnvOK: the two tunables parse as Python ints (else thrash_guard
// fails to import and check() is never called: not reproduced).
func ptThrashEnvOK() bool {
	for _, k := range []string{"TOKEN_OPTIMIZER_FAIL_STREAK_THRESHOLD", "TOKEN_OPTIMIZER_INLINE_SCRIPT_THRESHOLD"} {
		if v, ok := os.LookupEnv(k); ok {
			if _, good := pyParseIntStr(v); !good {
				return false
			}
		}
	}
	return true
}
