package main

// ss_quality.go: the "quality-cache --force --quiet --once-mark" subcommand of
// the SessionStart runner (hooks/sessionstart_runner.py
// _sub_quality_cache_force):
//
//  1. _runner_budget(8): under 0.1 s nothing runs,
//  2. measure._daemon_midsession_pulse() (pt_quality_daemon_windows.go),
//  3. the settings self-heal (ssQualitySelfHeal, ss_plugin.go),
//  4. quality_cache(throttle_seconds=120, warn_threshold=70, quiet=True,
//     session_jsonl=transcript_path, force=True, pure_time_throttle=False,
//     session_id=session_id, warn=False)
//     (skills/token-optimizer/scripts/_measure/quality_archive.py 5188-5594),
//  5. _mark_ran_this_session("quality-cache-force", session_id) when it
//     returned a score.
//
// The quality tick engine (pt_quality_*.go) does the recompute, the cache
// writes, the messages and the checkpoints. This file adds what force=True
// changes: no throttle, the bootstrap lease (2 s) with its double-check when
// the cache does not exist yet, and the nudge follow-through block (5527-5574)
// that consumes a nudge's fire-state and may credit a compression event.
//
// quality_cache is planned (read-only, every hand-off decided) after the pulse
// and the self-heal, in Python's order; both are idempotent, so a hand-off
// after them is safe (the pulse stamps its probe time, a healed settings.json
// is not healed again).

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	ssQBootstrapLockS       = 2.0 // TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT default
	ssQFollowthroughWindowS = 600 // measure._NUDGE_FOLLOWTHROUGH_WINDOW_SECONDS
	ssQMaxOriginalChars     = 64 << 20
)

// ssQSelfHeal is the settings self-heal step (a var so tests can replace it).
var ssQSelfHeal = func(c *ssCtx) { ssQualitySelfHeal(c) }

func init() { ssStepQualityForce = ssQualityForce }

// ssQualityForce is _sub_quality_cache_force.
func ssQualityForce(c *ssCtx) {
	if c.budget(8, -1) < 0.1 {
		return
	}
	sid := c.in["session_id"]
	switch sid.(type) {
	case nil, string:
	default:
		// _mark_ran_this_session of a non-str id: refused before anything runs
		ptQFail("session_id of an unusual type")
	}
	sj := ssQTranscript(c.in)
	ssQRedactOnce(c.env)
	// time.time() as this subcommand starts (ensure-health ran before it):
	// the cache timestamp and every age the plan compares use it.
	ev := *c.env
	ev.now = time.Now()
	e := &ev
	remaining := ssQRemaining(c)

	// measure._daemon_midsession_pulse() (its exceptions are swallowed; what
	// the plan cannot judge hands off).
	if pulse := e.planDaemonPulse(c.interp, c.plan.root); pulse != nil {
		e.runDaemonPulse(pulse, remaining)
	}
	ssQSelfHeal(c)

	t := e.ssPlanQualityForce(sj)
	if t == nil {
		return // filepath None: quality_cache returns None
	}
	if t.run(c, remaining) {
		c.markRan("quality-cache-force", sid)
	}
}

// ssQTranscript is session_jsonl = hook_input.get("transcript_path") for the
// values the port reads exactly: a non-empty str.
func ssQTranscript(in map[string]any) string {
	switch v := in["transcript_path"].(type) {
	case nil:
		ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
	case string:
		if v == "" {
			ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
		}
		return v
	case bool:
		if !v {
			ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
		}
	}
	ptQFail("transcript_path that is not a str")
	return ""
}

// ssQRemaining is the runner deadline's remaining() (nil: no deadline).
func ssQRemaining(c *ssCtx) func() float64 {
	if c.dl == nil {
		return nil
	}
	return c.dl.remaining
}

// ssQRedactOnce: the first redaction of the process writes the redaction
// status file (credential_patterns._custom_state), once per run.
func ssQRedactOnce(e *ptQEnv) {
	if e.redactStatus != nil {
		return
	}
	var once sync.Once
	e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
}

// ssQForce is quality_cache(force=True, quiet=True, warn=False), planned.
type ssQForce struct {
	e         *ptQEnv
	plan      *ptQCachePlan
	bootstrap bool    // the cache did not exist: 2 s lease and the double-check
	lockWait  float64 // the bootstrap lease's acquire_timeout
	msgs      ptQTickMessages

	// The follow-through block (force and fill_pct > 0).
	ftRun    bool             // the fire-state is popped and the cache written ("consume")
	ftResult pyObj            // result after the pops
	ftEvent  *ptQPlannedEvent // the quality_nudge credit (nil: none)

	finalResult pyObj // what the checkpoints see as `result`
	finalWrite  pyObj // the cache file's content when they run
}

// ssPlanQualityForce plans quality_cache(force=True) for transcript sj; nil
// when it returns None before the lease (the transcript does not exist).
func (e *ptQEnv) ssPlanQualityForce(sj string) *ssQForce {
	if !ptQExists(sj) {
		return nil
	}
	cachePath := e.cachePathFor(sj)
	bootstrap := false
	if _, err := os.Stat(cachePath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ptQFail("quality cache stat error")
		}
		bootstrap = true
	}
	t := &ssQForce{e: e, bootstrap: bootstrap}
	if bootstrap {
		t.lockWait = e.ssQFloatEnv("TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", ssQBootstrapLockS)
	}
	t.plan = e.planQualityCacheBody(sj, cachePath)
	t.msgs = e.planTickMessages(t.plan)
	t.planFollowthrough()
	// The checkpoints decide (and hand off) before anything is written.
	e.tickCheckpoints(t.plan, t.finalResult, t.finalWrite, true)
	return t
}

// ssQFloatEnv is quality_archive._float_env(key, default): the stderr warning
// of an invalid value is left out (it only reaches the diagnostics log).
func (e *ptQEnv) ssQFloatEnv(key string, def float64) float64 {
	raw, _ := e.env(key)
	raw = pyStrip(raw)
	if raw == "" {
		return def
	}
	f, valid, sure := pyParseFloatStr(raw)
	if !sure {
		ptQFail(key + " that float() may read differently")
	}
	if !valid {
		return def
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		ptQFail(key + " that is not finite")
	}
	return f
}

// planFollowthrough is the `if force and result.get("fill_pct", 0) > 0`
// block. Any exception inside its try is swallowed by Python, so a value that
// would raise there ends the block with no effect.
func (t *ssQForce) planFollowthrough() {
	e, p := t.e, t.plan
	res := ptQDeepCopy(t.msgs.result).(pyObj)
	written := p.result
	if t.msgs.secondWrite {
		written = t.msgs.result
	}
	t.finalResult, t.finalWrite = res, written

	// Outside the try: a non-number fill_pct raises out of quality_cache.
	fill := ptQMustNum(ptQGet(res, "fill_pct", int64(0)))
	if !pyGT(fill, pyI(0)) {
		return
	}
	nudgeFill := ptQGet(res, "_nudge_fill_pct_at_fire", nil)
	if !ptQTruthy(nudgeFill) {
		nudgeFill = ptQGet(p.prev, "_nudge_fill_pct_at_fire", int64(0))
	}
	nf, isNum := ptQNumOf(nudgeFill)
	if !isNum || !pyGT(nf, pyI(0)) {
		return // TypeError (swallowed) or no nudge fired
	}
	currentFill := ptQGet(res, "fill_pct", nil)
	delta := pySubN(nf, fill)
	fireEpoch := ptQGet(res, "_nudge_fire_epoch", nil)
	if !ptQTruthy(fireEpoch) {
		fireEpoch = ptQGet(p.prev, "_nudge_fire_epoch", int64(0))
	}
	within := false
	if ptQTruthy(fireEpoch) {
		fe, ok := ptQNumOf(fireEpoch)
		if !ok {
			return // time.time() - fire_epoch raises TypeError
		}
		within = pyLE(pySubN(pyFl(ptQEpoch(e.now)), fe), pyI(ssQFollowthroughWindowS))
	}
	credited := e.ssCheckpointRestoreCredited(p.sessionID)
	shouldCredit := pyGT(delta, pyI(5)) && within && !credited

	res = ptQPyObjDel(res, "_nudge_fill_pct_at_fire")
	res = ptQPyObjDel(res, "_nudge_fire_epoch")
	t.ftRun, t.ftResult = true, res
	t.finalResult, t.finalWrite = res, res // the consume write is assumed to work here
	if !shouldCredit {
		return
	}
	contextSize, _ := e.detectContextWindow()
	tf := pyDivN(pyMulN(pyI(contextSize), delta), pyI(100)).float()
	if math.IsNaN(tf) || math.IsInf(tf, 0) {
		return // int() raises: swallowed after the consume write
	}
	if math.Abs(tf) >= 9.2e18 {
		ptQFail("follow-through estimate beyond int64")
	}
	tokens := pyTruncInt(tf)
	if tokens*4 > ssQMaxOriginalChars {
		ptQFail("follow-through estimate too large to build")
	}
	nfs, cfs := ssQNumStr(nudgeFill), ssQNumStr(currentFill)
	t.ftEvent = e.planCompressionEvent(ptQCompressionEvent{
		feature:        "quality_nudge",
		originalText:   strings.Repeat(" ", int(max(0, tokens*4))),
		compressedText: "nudge_followthrough:fill=" + nfs + "->" + cfs,
		sessionID:      p.sessionID,
		detail: "estimated_recovery: fill " + nfs + "%->" + cfs + "% = " + itoa64(tokens) +
			" tokens on " + itoa64(contextSize) + " context",
		verified: true,
		tier:     "estimated",
	})
}

// ssQNumStr is str(v) (an f-string field) for a value ptQNumOf accepts.
func ssQNumStr(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "True"
		}
		return "False"
	}
	n := ptQMustNum(v)
	if n.isF {
		return pyFloatStr(n.f)
	}
	return itoa64(n.i)
}

// ssCheckpointRestoreCredited is _checkpoint_restore_credited_recently(sid)
// with the facade's 600 s window.
func (e *ptQEnv) ssCheckpointRestoreCredited(sid string) bool {
	if sid == "" {
		return false
	}
	path, ok := e.trendsDB()
	if !ok {
		ptQFail("trends.db path this port cannot resolve")
	}
	if !ptQExists(path) {
		return false
	}
	if !e.trendsReady() {
		ptQFail("_checkpoint_restore_credited_recently would run _init_trends_db on an unmigrated trends.db")
	}
	db, ok := pyConnectRO(path, 5*time.Second)
	if !ok {
		return false // sqlite3.Error / OSError
	}
	defer db.close()
	cutoff := ptPyNowISO(e.now.Local().Add(-ssQFollowthroughWindowS * time.Second))
	row, err := db.queryRow("SELECT 1 FROM savings_events WHERE event_type='checkpoint_restore' "+
		"AND session_id = ? AND timestamp >= ? AND tokens_saved > 0 LIMIT 1", sid, cutoff)
	return err == nil && row != nil
}

// lock is _acquire_quality_lock with the timeout Python picks: the 2 s
// bootstrap lease, or the 0.15 s refresh lease (ptQCachePlan.lock). nil:
// busy, with Python's stderr breadcrumb.
func (t *ssQForce) lock(remaining func() float64, warn func(string)) *ptLease {
	p := t.plan
	if !t.bootstrap {
		return p.lock(t.e, remaining, warn)
	}
	l := newPtLease(p.leasePath, max(0, t.lockWait), true)
	l.deadline = ptLeaseDeadline(remaining)
	if l.acquire() {
		return l
	}
	warn("[Token Optimizer] quality-cache: lease busy, bootstrap skipped (no cache written) for session ..." +
		ssQStemTail(p.cachePath) + "\n")
	return nil
}

// ssQStemTail is re.sub(r'[^0-9A-Za-z-]', '', Path(cache_path).stem[-8:]).
func ssQStemTail(cachePath string) string {
	stem := pyStem(cachePath)
	if n := pyStrLen(stem); n > 8 {
		stem = pySliceFrom(stem, n-8)
	}
	var b strings.Builder
	for _, r := range stem {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// run does the writes; true when quality_cache returns a score.
func (t *ssQForce) run(c *ssCtx, remaining func() float64) bool {
	e, p := t.e, t.plan
	lease := t.lock(remaining, c.Warn)
	if lease == nil {
		return false // quiet: None
	}
	defer lease.release()
	if t.bootstrap && ptQExists(p.cachePath) {
		// Double-checked locking: another process bootstrapped the cache
		// while this one waited; quiet returns None.
		f := ptQReadJSON(p.cachePath, false)
		switch f.state {
		case ptQFileBadUTF8:
			ptQFail("quality cache that is not UTF-8") // UnicodeDecodeError escapes quality_cache
		case ptQFileOK:
			if ptQTruthy(f.v) {
				return false
			}
		}
	}
	if !ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, p.result) {
		return false
	}
	for _, m := range t.msgs.markers {
		m.run()
	}
	if len(t.msgs.events) > 0 {
		e.redactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.events {
		e.runCompressionEvent(ev)
	}
	if t.msgs.secondWrite {
		ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, t.msgs.result)
	}
	e.recordNudges(p.sessionID, t.msgs.nudges)
	c.Warn(t.msgs.stderr)
	c.out.WriteString(t.msgs.stdout)

	finalResult, finalWrite := t.finalResult, t.finalWrite
	if t.ftRun {
		if !ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, t.ftResult) {
			// The file still holds the previous write.
			finalWrite = p.result
			if t.msgs.secondWrite {
				finalWrite = t.msgs.result
			}
		} else if t.ftEvent != nil {
			e.redactStatus()
			e.runCompressionEvent(t.ftEvent)
		}
	}
	// Progressive and quality/milestone checkpoints, before the lease is released.
	e.tickCheckpoints(p, finalResult, finalWrite, false)
	return true
}
