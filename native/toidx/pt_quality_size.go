package main

// pt_quality_size.go: the size-based part of quality_cache's messages
// (quality_archive.py 4657-5033), reached from >= 300K live-context tokens:
// the fresh-session nudge (hand-off when it would fire: its dollar estimate
// needs the pricing tables), the /compact nudge _maybe_nudge, the
// context-size advisory with its hourly shadow record, and
// nudge_followthrough.record_emitted (nudge_events rows). The once-per-session
// markers (continuity._ran_once_this_session) are claimed at run time; the
// plan only reads whether they exist.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	ptQAdvisoryMinTokens     = 300_000
	ptQAdvisoryMaxTokens     = 400_000
	ptQAdvisoryDefaultTokens = 350_000
	ptQAdvisoryPostCompact   = 35_000
)

var ptQAdvisoryShadowTokens = []int64{300_000, 350_000, 400_000}

// ptQMarkerOp is a once-per-session marker write decided by the plan.
type ptQMarkerOp struct {
	path   string
	bucket int64 // >= 0: the shadow marker {"bucket": n}; < 0: an O_EXCL claim {"ts": ms}
}

// ptQNudgeRow is one nudge_followthrough.record(...) row.
type ptQNudgeRow struct {
	kind   string
	tokens any // nil: None
	model  string
	path   string
}

const ptQNudgeSchema = `CREATE TABLE IF NOT EXISTS nudge_events (id INTEGER PRIMARY KEY, session_uuid TEXT NOT NULL, kind TEXT NOT NULL, ` +
	`ts TEXT NOT NULL, context_tokens INTEGER, model TEXT, transcript_path TEXT, status TEXT NOT NULL DEFAULT "pending", ` +
	`action_ts TEXT, savings_event_id INTEGER)`

// recordNudges is nudge_followthrough.record for each row (errors swallowed).
func (e *ptQEnv) recordNudges(sid string, rows []ptQNudgeRow) {
	if len(rows) == 0 || sid == "" {
		return
	}
	path, ok := e.trendsDB()
	if !ok {
		return
	}
	db, err := pyConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec(ptQNudgeSchema); err != nil {
		return
	}
	for _, r := range rows {
		stamp := ptQUTCISO(time.Now())
		if _, err := db.exec("INSERT INTO nudge_events(session_uuid,kind,ts,context_tokens,model,transcript_path) "+
			"SELECT ?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM nudge_events WHERE session_uuid=? AND kind=? AND ts=?)",
			sid, r.kind, stamp, r.tokens, r.model, r.path, sid, r.kind, stamp); err != nil {
			_ = db.rollback()
			return
		}
	}
	_ = db.commit()
}

// onceMarker is continuity._once_per_session_marker(tag, sid) (ok=false: None).
func (e *ptQEnv) onceMarker(tag, sid string) (string, bool) {
	if sid == "" {
		return "", false
	}
	safe := ptSanitizeSessionID(sid)
	if safe == "unknown" {
		return "", false
	}
	var b strings.Builder
	for _, r := range tag {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		}
	}
	t := b.String()
	if t == "" {
		t = "run"
	}
	return filepath.Join(e.cacheDir, "once-"+t+"-"+safe+".json"), true
}

// ranOnce is continuity._ran_once_this_session(tag, sid): true when the marker
// exists; otherwise the claim is queued for the run phase and false returned.
func (e *ptQEnv) ranOnce(tag, sid string, ops *[]ptQMarkerOp) bool {
	p, ok := e.onceMarker(tag, sid)
	if !ok {
		return false
	}
	if _, err := os.Lstat(p); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		return false // another OSError: fail open
	}
	*ops = append(*ops, ptQMarkerOp{path: p, bucket: -1})
	return false
}

// run performs the marker write.
func (m ptQMarkerOp) run() {
	if err := os.MkdirAll(filepath.Dir(m.path), 0o777); err != nil {
		return
	}
	if m.bucket >= 0 {
		_ = os.WriteFile(m.path, []byte(`{"bucket": `+strconv.FormatInt(m.bucket, 10)+`}`), 0o666)
		return
	}
	f, err := os.OpenFile(m.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(`{"ts": ` + strconv.FormatInt(time.Now().UnixMilli(), 10) + `}`)
	_ = f.Close()
}

// sessionHasCurrentCheckpoint is _session_has_current_checkpoint(sid, qd).
func (e *ptQEnv) sessionHasCurrentCheckpoint(sid string, qd *ptQualityData) bool {
	if sid == "" {
		return false
	}
	want := map[string]bool{sid: true, ptSanitizeSessionID(sid): true}
	now := ptQEpoch(e.now)
	cutoff := now - 30*60
	if qd.Compactions != 0 {
		if len(qd.CompactionEvents) == 0 {
			return false
		}
		latest := qd.CompactionEvents[len(qd.CompactionEvents)-1]
		var boundary *float64
		if v := ptQGet(latest, "ts_epoch", nil); ptQTruthy(v) {
			f, st := pyFloatAny(v)
			if st != pyFloatOK {
				ptQFail("ts_epoch of an unusual type")
			}
			boundary = &f
		} else {
			boundary = e.keepwarmEpoch(ptQGet(latest, "ts", nil))
		}
		if boundary == nil {
			return false
		}
		cutoff = max(cutoff, *boundary)
	}
	for _, cp := range e.listCheckpoints() {
		if !want[ptQCheckpointSession(cp.filename)] {
			continue
		}
		at := ptQEpoch(cp.mtime)
		if cutoff <= at && at <= now && e.checkpointRestorable(cp.path) {
			return true
		}
	}
	return false
}

// advisoryBlockers is _advisory_blockers(result, qd, sid).
func (e *ptQEnv) advisoryBlockers(qd *ptQualityData, sid string) (noProgress, midTurn, noCheckpoint bool) {
	var userTurns int64
	for _, m := range qd.Messages {
		if m.Role == "user" && m.TextLen > 0 {
			userTurns++
		}
	}
	noProgress = !(qd.ToolCalls >= 5 || userTurns >= 2)
	midTurn = !qd.SafePause
	noCheckpoint = !e.sessionHasCurrentCheckpoint(sid, qd)
	return
}

// contextAdvisoryThreshold is _context_advisory_threshold() (a clamp prints a
// warning on stderr: hand-off).
func (e *ptQEnv) contextAdvisoryThreshold() int64 {
	raw := e.intEnv("TOKEN_OPTIMIZER_CONTEXT_ADVISORY_TOKENS", ptQAdvisoryDefaultTokens)
	if raw < ptQAdvisoryMinTokens || raw > ptQAdvisoryMaxTokens {
		ptQFail("advisory threshold clamped (Python warns on stderr)")
	}
	return raw
}

// advisoryShadow is _log_context_advisory_shadow(sid, telemetry, result, qd).
func (e *ptQEnv) advisoryShadow(sid string, tel *ptQAbsTokens, qd *ptQualityData, fx *ptQTickEffects) {
	if tel.tokens < ptQAdvisoryMinTokens || sid == "" {
		return
	}
	bucket := int64(e.now.Unix()) / 3600
	path, ok := e.onceMarker("context-advisory-shadow", sid)
	if !ok {
		return
	}
	if f := ptQReadJSON(path, false); f.state == ptQFileOK {
		d, isDict := f.v.(pyObj)
		if !isDict {
			return // .get on a non-dict: AttributeError, swallowed with the whole record
		}
		if n, isNum := ptQNumOf(ptQGet(d, "bucket", nil)); isNum && !pyLT(n, pyI(bucket)) && !pyLT(pyI(bucket), n) {
			return
		}
	}
	fx.markers = append(fx.markers, ptQMarkerOp{path: path, bucket: bucket})
	np, mt, nc := e.advisoryBlockers(qd, sid)
	blocked := np || mt || nc
	thresholds := pyObj{}
	for _, t := range ptQAdvisoryShadowTokens {
		thresholds = append(thresholds, pyKV{strconv.FormatInt(t, 10),
			pyObj{{"eligible", tel.tokens >= t && !blocked}, {"below", tel.tokens < t}}})
	}
	blockers := pyObj{}
	for _, b := range []struct {
		name string
		v    bool
	}{{"mid_turn", mt}, {"no_checkpoint", nc}, {"no_progress", np}} {
		if b.v {
			blockers = append(blockers, pyKV{b.name, true})
		}
	}
	var window any
	if tel.window != nil {
		window = *tel.window
	}
	detail := pyDumps(pyObj{{"tokens", tel.tokens}, {"window", window}, {"source", tel.source},
		{"thresholds", thresholds}, {"blockers", blockers}}, true, true)
	fx.events = append(fx.events, e.planCompressionEvent(ptQCompressionEvent{feature: "context_advisory_shadow",
		tier: "estimated", sessionID: sid, detail: detail}))
}

// contextSizeAdvisory is _maybe_context_size_advisory(result, cache_path, qd,
// suppressed=remedy_fired) (the feature is enabled and result measured).
func (e *ptQEnv) contextSizeAdvisory(result *pyObj, p *ptQCachePlan, tel *ptQAbsTokens, suppressed bool, fx *ptQTickEffects) string {
	if tel == nil {
		return ""
	}
	e.advisoryShadow(p.sessionID, tel, p.qd, fx)
	if suppressed || ptQTruthy(ptQGet(*result, "_context_advisory_fired", nil)) {
		return ""
	}
	threshold := e.contextAdvisoryThreshold()
	tokens := tel.tokens
	if tokens < threshold || tokens < ptQAdvisoryMinTokens {
		return ""
	}
	np, mt, nc := e.advisoryBlockers(p.qd, p.sessionID)
	if benefit := tokens - ptQAdvisoryPostCompact - 10_000; benefit <= 0 || np || mt || nc {
		return ""
	}
	if e.ranOnce("context-size-advisory", p.sessionID, &fx.markers) {
		*result = pyObjSet(*result, "_context_advisory_fired", true)
		return ""
	}
	*result = pyObjSet(*result, "_context_advisory_fired", true)
	window := "None"
	if tel.window != nil {
		window = strconv.FormatInt(*tel.window, 10)
	}
	fx.events = append(fx.events, e.planCompressionEvent(ptQCompressionEvent{feature: "context_size_advisory", tier: "estimated",
		sessionID: p.sessionID, detail: "tokens=" + strconv.FormatInt(tokens, 10) + " threshold=" + strconv.FormatInt(threshold, 10) +
			" window=" + window + " source=" + tel.source}))
	return "[Token Optimizer] " + strconv.FormatInt(tokens/1000, 10) + "K tokens in use. Checkpoint saved recently; consider compacting at the end of this step."
}

// freshSessionNudge is _maybe_fresh_session_nudge (the feature is enabled and
// the result measured): the systemMessage, or "". The message needs the
// bundled rate card and the session store (pt_quality_fresh.go), which hand
// the tick off when they cannot be read the way Python reads them.
func (e *ptQEnv) freshSessionNudge(result *pyObj, p *ptQCachePlan, tel *ptQAbsTokens, fx *ptQTickEffects) string {
	score := ptQGet(*result, "score", nil)
	if score == nil || ptQTruthy(ptQGet(*result, "_fresh_nudge_fired", nil)) || ptQGet(*result, "_nudge_previous_score", nil) == nil {
		return ""
	}
	quality := e.intEnv("TOKEN_OPTIMIZER_FRESH_NUDGE_QUALITY", 70)
	minFill := e.intEnv("TOKEN_OPTIMIZER_FRESH_NUDGE_MIN_FILL", 45)
	fill := ptQMustNum(ptQGet(*result, "fill_pct", int64(0)))
	if !(pyLT(ptQMustNum(score), pyI(quality)) && pyGE(fill, pyI(minFill))) {
		return ""
	}
	if tel == nil || tel.tokens < ptQSizeNudgeMinTokens {
		return ""
	}
	if e.ranOnce("fresh-nudge", p.sessionID, &fx.markers) {
		*result = pyObjSet(*result, "_fresh_nudge_fired", true)
		return ""
	}
	window := ptQGet(*result, "fill_denominator", nil)
	if !ptQTruthy(window) {
		window = ptQGet(*result, "model_context_window", nil)
	}
	fillPct := ptQGet(*result, "fill_pct", int64(0))
	saved := e.freshSavingsEstimate(fillPct, window)
	*result = pyObjSet(*result, "_fresh_nudge_fired", true)
	fx.events = append(fx.events, e.planCompressionEvent(ptQCompressionEvent{feature: "fresh_session_nudge", sessionID: p.sessionID,
		detail: "score=" + ptQStr(score) + " fill_pct=" + ptQStr(fillPct) + " est_saved=" + strconv.FormatInt(saved, 10)}))
	return e.freshNudgeMessage(*result, score, saved, p.sessionID)
}

// compactNudge is _maybe_nudge(result, cache_path, qd): the message or "".
func (e *ptQEnv) compactNudge(result *pyObj, p *ptQCachePlan, tel *ptQAbsTokens, fx *ptQTickEffects) string {
	score, has := pyObjGet(*result, "score")
	if !has || score == nil {
		return ""
	}
	set := func(k string, v any) { *result = pyObjSet(*result, k, v) }
	prev := ptQGet(*result, "_nudge_previous_score", nil)
	if prev == nil {
		set("_nudge_previous_score", score)
		return ""
	}
	count := ptQMustNum(ptQGet(*result, "_nudge_count", int64(0)))
	if !pyLT(count, pyI(ptQNudgeSessionCap)) {
		set("_nudge_previous_score", score)
		return ""
	}
	last := ptQMustNum(ptQGet(*result, "_nudge_last_epoch", int64(0)))
	now := pyFl(ptQEpoch(e.now))
	if pyLT(pySubN(now, last), pyI(ptQNudgeCooldownS)) {
		set("_nudge_previous_score", score)
		return ""
	}
	drop := pySubN(ptQMustNum(prev), ptQMustNum(score))
	should := pyGT(drop, pyI(15)) || (pyLT(ptQMustNum(score), pyI(60)) && !pyLT(ptQMustNum(prev), pyI(60)))
	set("_nudge_previous_score", score)
	if !should {
		return ""
	}
	if tel == nil || tel.tokens < ptQSizeNudgeMinTokens {
		return ""
	}
	set("_nudge_count", pyAddN(count, pyI(1)).value())
	set("_nudge_last_epoch", now.value())
	fill := ptQGet(*result, "fill_pct", int64(0))
	set("_nudge_fill_pct_at_fire", fill)
	set("_nudge_fire_epoch", now.value())
	fx.events = append(fx.events, e.planCompressionEvent(ptQCompressionEvent{feature: "quality_nudge", sessionID: p.sessionID,
		detail: "score=" + ptQStr(score) + " prev=" + ptQStr(prev) + " drop=" + drop.str() + " fill_pct=" + ptQStr(fill)}))
	return "[Token Optimizer] Quality " + ptQStr(score) + " (was " + ptQStr(prev) + "). /compact."
}

// ptQTickEffects collects what the plan decided to write besides the cache.
type ptQTickEffects struct {
	markers []ptQMarkerOp
	events  []*ptQPlannedEvent
}
