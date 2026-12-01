package main

// pt_quality_messages.go: what quality_cache does after its first cache
// write (quality_archive.py 5411-5590) for the PostToolUse tick: the fill and
// tool-call warnings, the fresh-session and /compact nudges, the loop warning
// (_maybe_loop_warning / _check_realtime_loops, 4493-4553 and 5083-5145), the
// context-size advisory, the second cache write, the context_pressure gate,
// nudge_followthrough.record_emitted and the systemMessage on stdout; then the
// progressive and quality/milestone checkpoints (4260-4402).
//
// Ported here: everything a session under 300K live-context tokens can reach
// (the size-based nudges, the advisory and its shadow log all need >= 300K)
// and checkpoint ticks that capture nothing. A tick that would fire a
// size-based message or capture a checkpoint (continuity.compact_capture)
// hands off until those are ported.

import (
	"os"
	"strconv"
	"strings"
)

const (
	ptQNudgeCooldownS     = 300
	ptQNudgeSessionCap    = 3
	ptQSizeNudgeMinTokens = 300_000
	ptQLoopSessionCap     = 2
	ptQLoopLastMessages   = 4
	ptQAdvisoryMaxAgeS    = 300
)

// ptQTickMessages is the decided outcome of the post-write part.
type ptQTickMessages struct {
	result      pyObj              // result after the nudge/warning bookkeeping
	secondWrite bool               // `if system_messages or fresh_msg`
	stdout      string             // the print(), with its newline ("" for none)
	stderr      string             // context_pressure.log_suppression
	events      []*ptQPlannedEvent // trends compression events to insert
	checkpoints func()             // the progressive / quality / milestone checkpoints, run after the print
	markers     []ptQMarkerOp      // once-per-session markers to claim / write
	nudges      []ptQNudgeRow      // nudge_events rows (record_emitted)
}

// ptQAbsTokens is _absolute_context_tokens's {"tokens", "window", "source"} (nil = None).
type ptQAbsTokens struct {
	tokens int64
	window *int64 // nil: None
	source string
}

// absoluteContextTokens is _absolute_context_tokens(quality_data, session_id).
func (e *ptQEnv) absoluteContextTokens(qd *ptQualityData, sessionID string) *ptQAbsTokens {
	var window *int64
	if qd.ModelContextWindow != nil && *qd.ModelContextWindow > 0 {
		window = qd.ModelContextWindow
	}
	f := ptQReadJSON(e.cacheDir+string(os.PathSeparator)+"live-fill.json", false)
	if f.state == ptQFileOK {
		live, ok := f.v.(pyObj)
		if !ok {
			ptQFail("live-fill.json that is not a dict")
		}
		var age *float64
		if ts := ptQGet(live, "timestamp", nil); ptQTruthy(ts) {
			v, st := pyFloatAny(ts)
			if st == pyFloatOK {
				a := float64(e.now.UnixNano())/1e9 - v/1000.0
				age = &a
			} else {
				age = nil // TypeError/ValueError: the host tier is skipped
				goto transcript
			}
		}
		{
			liveSID := ptSanitizeSessionID(ptQPyStr(ptQOr(ptQGet(live, "session_id", nil), "")))
			wantSID := ptSanitizeSessionID(sessionID)
			tokens, isNum := ptQNumOf(ptQGet(live, "context_tokens", nil))
			if age != nil && 0 <= *age && *age < ptQAdvisoryMaxAgeS && wantSID != "" && liveSID == wantSID &&
				isNum && pyGT(tokens, pyI(0)) {
				var w pyNum
				hasW := window != nil
				if hasW {
					w = pyI(*window)
				}
				pct, pctNum := ptQNumOf(ptQGet(live, "used_percentage", nil))
				if !hasW && pctNum && pyGT(pct, pyI(0)) && pyLE(pct, pyI(100)) {
					w = pyI(pyRound0(pyDivN(tokens, pyDivN(pct, pyFl(100.0)))))
					hasW = true
				}
				if hasW && pyGT(w, pyI(0)) && pyLE(tokens, pyMulN(w, pyFl(1.02))) {
					win := ptQIntTrunc(w)
					return &ptQAbsTokens{ptQIntTrunc(tokens), &win, "host-live"}
				}
				return nil
			}
		}
	} else if f.state == ptQFileBadUTF8 {
		// a ValueError: caught, the transcript tier follows
	}
transcript:
	if qd.ContextTokens != nil && window != nil && pyGT(*qd.ContextTokens, pyI(0)) {
		if pyLE(*qd.ContextTokens, pyMulN(pyI(*window), pyFl(1.02))) {
			return &ptQAbsTokens{ptQIntTrunc(*qd.ContextTokens), window, "transcript"}
		}
		return nil
	}
	return nil
}

func ptQOr(v, def any) any {
	if ptQTruthy(v) {
		return v
	}
	return def
}

func ptQIntTrunc(n pyNum) int64 {
	if n.isF {
		if n.f != n.f || n.f-n.f != 0 || n.f >= 9.2e18 || n.f <= -9.2e18 {
			ptQFail("int() of a huge or non-finite float")
		}
		return pyTruncInt(n.f)
	}
	return n.i
}

// checkRealtimeLoops is _check_realtime_loops(quality_data): the best
// warning's (type, confidence, count), or ok=false for none.
func ptQCheckRealtimeLoops(qd *ptQualityData) (string, float64, int64, bool) {
	type warning struct {
		kind  string
		conf  float64
		count int64
	}
	var warns []warning
	var userMsgs []ptQMessage
	for _, m := range qd.Messages {
		if m.Role == "user" && m.Substantive {
			userMsgs = append(userMsgs, m)
		}
	}
	if len(userMsgs) >= ptQLoopLastMessages {
		recent := userMsgs[len(userMsgs)-ptQLoopLastMessages:]
		var total, maxLen int64
		for _, m := range recent {
			total += m.TextLen
			maxLen = max(maxLen, m.TextLen)
		}
		if maxLen > 0 {
			avg := float64(total) / float64(len(recent))
			all := true
			for _, m := range recent {
				d := float64(m.TextLen) - avg
				if d < 0 {
					d = -d
				}
				if !(d/max(avg, 1) < 0.2) {
					all = false
					break
				}
			}
			if avg > 50 && all {
				warns = append(warns, warning{"message_loop", 0.7, int64(len(recent))})
			}
		}
	}
	if meta := qd.ToolResultMeta; len(meta) >= 3 {
		recent := meta
		if len(recent) > 5 {
			recent = recent[len(recent)-5:]
		}
		counts := map[string]int64{}
		var order []string
		nShort := 0
		for _, item := range recent {
			if !ptQTruthy(ptQGet(item, "is_failure", nil)) {
				continue
			}
			size, ok := ptQNumOf(ptQGet(item, "size", int64(0)))
			if !ok || !pyLT(size, pyI(400)) {
				continue
			}
			nShort++
			name := ptQOr(ptQGet(item, "tool_name", nil), "unknown")
			key, ok := name.(string)
			if !ok {
				ptQFail("non-str tool_name in a loop check")
			}
			if counts[key] == 0 {
				order = append(order, key)
			}
			counts[key]++
		}
		if nShort >= 3 {
			var most int64
			for _, k := range order {
				most = max(most, counts[k])
			}
			if most >= 3 {
				warns = append(warns, warning{"retry_churn", 0.75, most})
			}
		}
	}
	if len(warns) == 0 {
		return "", 0, 0, false
	}
	best := warns[0]
	for _, w := range warns[1:] {
		if w.conf > best.conf {
			best = w
		}
	}
	return best.kind, best.conf, best.count, true
}

// planTickMessages decides the post-write part of quality_cache for plan p.
func (e *ptQEnv) planTickMessages(p *ptQCachePlan) ptQTickMessages {
	result := ptQDeepCopy(p.result).(pyObj)
	var msgs []string
	set := func(k string, v any) { result = pyObjSet(result, k, v) }

	for _, w := range [][2]string{{"fill_warning", "_last_fill_warn_level"}, {"tool_call_warning", "_last_tool_call_warn_level"}} {
		warn, ok := ptQGet(result, w[0], nil).(pyObj)
		if !ok {
			continue
		}
		level := ptQGet(warn, "level", nil)
		if level != "WARNING" && level != "CRITICAL" {
			continue
		}
		if prev, has := pyObjGet(p.prev, w[1]); has && prev == level {
			continue
		}
		set(w[1], level)
		msg, isStr := ptQGet(warn, "message", nil).(string)
		if !isStr {
			ptQFail("non-str warning message")
		}
		msgs = append(msgs, "[Token Optimizer] "+level.(string)+": "+msg)
	}

	// measure.py reads these with _int_env at import (a bad value warns on
	// stderr whatever the tick does).
	for _, k := range []string{"TOKEN_OPTIMIZER_FRESH_NUDGE_QUALITY", "TOKEN_OPTIMIZER_FRESH_NUDGE_MIN_FILL",
		"TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS"} {
		e.intEnv(k, 0)
	}
	measured := ptQGet(result, "measured", nil) == true
	tel := e.absoluteContextTokens(p.qd, p.sessionID)
	fx := &ptQTickEffects{}
	// _maybe_fresh_session_nudge, then (only without it) _maybe_nudge.
	nudgeMsg, freshMsg, remedyFired := "", "", false
	if measured && e.featureEnabled("quality_nudges") {
		if freshMsg = e.freshSessionNudge(&result, p, tel, fx); freshMsg != "" {
			remedyFired = true // it takes precedence: _maybe_nudge does not run
		} else if nudgeMsg = e.compactNudge(&result, p, tel, fx); nudgeMsg != "" {
			msgs = append(msgs, nudgeMsg)
			remedyFired = true
		}
	}
	if e.featureEnabled("loop_detection") {
		if msg, ev := e.loopWarning(&result, p); msg != "" {
			msgs = append(msgs, msg)
			fx.events = append(fx.events, ev)
		}
	}
	advisoryMsg := ""
	if measured && e.featureEnabled("context_size_advisory") {
		if advisoryMsg = e.contextSizeAdvisory(&result, p, tel, remedyFired, fx); advisoryMsg != "" {
			msgs = append(msgs, advisoryMsg)
		}
	}
	// The cache is written again when any message came out, or when only the
	// fresh nudge fired (its once-per-session flag must survive).
	out := ptQTickMessages{result: result, secondWrite: len(msgs) > 0 || freshMsg != "", events: fx.events, markers: fx.markers}
	emitMsgs := true
	if len(msgs) > 0 {
		stem := ptQStemOf(p.filepath)
		for _, r := range stem {
			if !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')) {
				ptQFail("context_pressure would read another cache file (isalnum sanitizer)")
			}
		}
		fill, st := pyFloatAny(ptQOr(ptQGet(result, "fill_pct", int64(0)), int64(0)))
		pressure := "normal"
		if st == pyFloatOK {
			switch {
			case fill >= 90:
				pressure = "critical"
			case fill >= 75:
				pressure = "high"
			}
		}
		if pressure != "normal" {
			out.stderr = "[Token Optimizer] Suppressed quality_system_messages (context pressure: " + pressure + ")\n"
			emitMsgs = false
		}
	}
	// The fresh-session nudge bypasses the pressure suppression and goes last.
	emitted := []string{}
	if emitMsgs {
		emitted = append(emitted, msgs...)
	}
	if freshMsg != "" {
		emitted = append(emitted, freshMsg)
	}
	if len(emitted) > 0 {
		// record_emitted: a row per fresh / compact nudge / advisory that was
		// shown. It resolves the session model and runs _init_trends_db even
		// when no row follows (loop and fill warnings only).
		var kinds []string
		if freshMsg != "" {
			kinds = append(kinds, "fresh_session")
		}
		if nudgeMsg != "" && emitMsgs {
			kinds = append(kinds, "compact_tip")
		}
		if advisoryMsg != "" && emitMsgs {
			kinds = append(kinds, "context_size")
		}
		if _, ok := e.resolveSessionModelTier12(p.sessionID); !ok {
			if path, ok := e.trendsDB(); ok && ptQExists(path) && !e.trendsReady() {
				ptQFail("record_emitted would run _init_trends_db on an unmigrated trends.db")
			}
		}
		if len(kinds) > 0 {
			if !e.trendsReady() {
				ptQFail("nudge_followthrough.record would run _init_trends_db on an unmigrated trends.db")
			}
			model := e.resolveSessionModel(p.sessionID)
			var tokens any
			if tel != nil {
				tokens = tel.tokens
			}
			for _, kind := range kinds {
				out.nudges = append(out.nudges, ptQNudgeRow{kind: kind, tokens: tokens, model: model, path: p.filepath})
			}
		}
		out.stdout = pyDumps(pyObj{{"systemMessage", strings.Join(emitted, "\n\n")}}, true, false) + "\n"
	}
	// _write_quality_cache(second write) only happens with messages: without
	// it the file still holds the first write's result.
	written := p.result
	if out.secondWrite {
		written = result
	}
	e.tickCheckpoints(p, result, written, true)
	out.checkpoints = func() { e.tickCheckpoints(p, result, written, false) }
	return out
}

// loopWarning is _maybe_loop_warning (feature already enabled).
func (e *ptQEnv) loopWarning(result *pyObj, p *ptQCachePlan) (string, *ptQPlannedEvent) {
	count := ptQMustNum(ptQGet(*result, "_loop_warning_count", int64(0)))
	if pyGE(count, pyI(ptQLoopSessionCap)) {
		return "", nil
	}
	kind, conf, n, ok := ptQCheckRealtimeLoops(p.qd)
	if !ok || conf < 0.6 {
		return "", nil
	}
	*result = pyObjSet(*result, "_loop_warning_count", pyAddN(count, pyI(1)).value())
	loopN := max(1, n)
	var chars int64
	if msgs := p.qd.Messages; len(msgs) > 0 {
		recent := msgs
		if k := int(loopN * 2); len(recent) > k {
			recent = recent[len(recent)-k:]
		}
		for _, m := range recent {
			chars += m.TextLen
		}
	}
	observed := int64(max(float64(chars)/4.0, 500))
	ev := e.planCompressionEvent(ptQCompressionEvent{feature: "loop_detection",
		originalText: strings.Repeat(" ", int(observed*4)), compressedText: "loop:" + kind,
		sessionID: p.sessionID, detail: "type=" + kind + " confidence=" + strconv.FormatFloat(conf, 'f', 2, 64) +
			" count=" + itoa64(loopN) + " observed_chars=" + itoa64(chars) + " observed_tokens=" + itoa64(observed),
		tier: "estimated"})
	if kind == "message_loop" {
		return "[Token Optimizer] Loop: " + itoa64(n) + " similar messages in last 4 turns. Try a different approach.", ev
	}
	return "[Token Optimizer] Retry loop: " + itoa64(n) + " similar short results. Same approach may keep failing.", ev
}

func ptQListHasInt(l []any, n int64) bool {
	for _, v := range l {
		if x, ok := ptQNumOf(v); ok && !pyLT(x, pyI(n)) && !pyLT(pyI(n), x) {
			return true
		}
	}
	return false
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
