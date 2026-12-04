package main

// pc_post.go: `measure.py quality-cache --force --quiet` as the PostCompact
// hook runs it (cli.py quality-cache branch, quality_archive.quality_cache with
// force=True and post_compact = payload hook_event_name == "PostCompact").
//
// It is the same recompute the PostToolUse and UserPromptSubmit ticks do
// (pt_quality_*.go), with what the compaction adds:
//
//   - no throttle (force): the cache is rewritten whatever its age; a missing
//     cache is bootstrapped under the 2 s lease, and a cache another process
//     wrote while this one waited for the lease is left alone;
//   - the lease is taken with reclaim_released: a lease another hook released a
//     moment ago does not turn this refresh away;
//   - the compaction is counted: _settled_compactions adds one unless the
//     transcript's newest compact_boundary row is already under 120 s old
//     (_recent_compact_boundary), and the unmeasured branch adds one unless a
//     bump was recorded in the last 60 s; a bump stamps _compact_bumped_at;
//   - the nudge follow-through: a nudge that preceded the compaction and was
//     followed by a fill drop over 5 points within 10 minutes credits the
//     recovered tokens as a "quality_nudge" compression event, once.
//
// What does not run here: --warn, --throttle-only (and so the tripwire), the
// SessionStart JSON envelope (a SessionStart payload goes to Python).

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	pcCompactTailBytes = 4 << 20 // _COMPACT_TAIL_BYTES
	pcBoundaryFreshS   = 120     // _COMPACT_BOUNDARY_FRESH_S
	pcFollowWindowS    = 600     // _NUDGE_FOLLOWTHROUGH_WINDOW_SECONDS
	pcFollowMinDropPct = 5
)

// pcFollow is the decided nudge follow-through.
type pcFollow struct {
	result    pyObj            // the result with the fire state consumed (what the cache gets)
	candidate bool             // fill_delta > 5 and within the window (the credit still checks already_credited)
	event     *ptQPlannedEvent // the credit, planned (candidate only)
}

type pcPost struct {
	e         *ptQEnv
	pulse     *ptQPulse
	plan      *ptQCachePlan
	post      bool // post_compact
	bootstrap bool // no cache file yet
	msgs      ptQTickMessages
	follow    *pcFollow

	finalResult pyObj // what the checkpoints see as `result`
	finalWrite  pyObj // the cache file's content when they run
}

// pcPostNativeTo answers a PostCompact payload (true) or hands it off (false,
// nothing written).
func pcPostNativeTo(in map[string]any, now time.Time, stdout, stderr io.Writer) bool {
	t := pcPlanPost(in, now)
	if t == nil {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		t.execute(stdout, stderr)
	}()
	return true
}

// pcPlanPost decides; nil means "hand off" (ptQFail panics are recovered by
// pcNativeTo).
func pcPlanPost(in map[string]any, now time.Time) *pcPost {
	if !ptLocalHost() {
		ptHandOff("not_local") // Cowork, cloud: another cache dir
		return nil
	}
	e, ok := ptQualityEnvLive(now)
	if !ok {
		ptHandOff("env")
		return nil
	}
	ev, exact := pyStrOrEmpty(in, "hook_event_name")
	if !exact {
		ptHandOff("event")
		return nil
	}
	if pyStrip(ev) == "SessionStart" {
		ptHandOff("session_start") // _run_hook_emitting_json
		return nil
	}
	t := &pcPost{e: e}
	if s, isStr := in["hook_event_name"].(string); isStr && s == "PostCompact" {
		t.post = true
	}
	t.pulse = e.planDaemonPulse(ptInterp, ptPluginRoot)
	e.upsSelfHealNoop(ptPluginRoot)

	sj, isStr := in["transcript_path"].(string)
	if !isStr || sj == "" {
		ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
	}
	if !ptQExists(sj) {
		ptQFail("transcript that does not exist: the global cache path")
	}
	cachePath := e.cachePathFor(sj)
	if _, err := os.Stat(cachePath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ptQFail("quality cache stat error")
		}
		t.bootstrap = true
	}
	t.plan = e.planQualityCacheBodyOpts(sj, cachePath, t.post)
	t.msgs = e.planTickMessages(t.plan)
	t.planFollow()
	e.tickCheckpoints(t.plan, t.finalResult, t.finalWrite, true) // a capture this port cannot build hands off now
	return t
}

// planFollow is the `if force and result.get("fill_pct", 0) > 0` block of
// quality_cache: its decision, the consumed result and the credit event.
func (t *pcPost) planFollow() {
	e, p := t.e, t.plan
	result := t.msgs.result
	written := p.result
	if t.msgs.secondWrite {
		written = t.msgs.result
	}
	t.finalResult, t.finalWrite = result, written

	curN := ptQMustNum(ptQGet(result, "fill_pct", int64(0)))
	if !pyGT(curN, pyI(0)) {
		return
	}
	// The try body: a corrupt cache value raises there and Python carries on
	// without consuming anything; this port hands such a value off instead.
	nf := ptQGet(result, "_nudge_fill_pct_at_fire", nil)
	if !ptQTruthy(nf) {
		nf = ptQGet(p.prev, "_nudge_fill_pct_at_fire", int64(0))
	}
	if _, isBool := nf.(bool); isBool {
		ptQFail("bool nudge fill")
	}
	nfN := ptQMustNum(nf)
	if !pyGT(nfN, pyI(0)) {
		return
	}
	cur := ptQGet(result, "fill_pct", nil)
	delta := pySubN(nfN, curN)
	fe := ptQGet(result, "_nudge_fire_epoch", nil)
	if !ptQTruthy(fe) {
		fe = ptQGet(p.prev, "_nudge_fire_epoch", int64(0))
	}
	within := false
	if ptQTruthy(fe) {
		within = pyLE(pySubN(pyFl(ptQEpoch(e.now)), ptQMustNum(fe)), pyI(pcFollowWindowS))
	}
	// _checkpoint_restore_credited_recently opens trends.db through
	// _init_trends_db: only one it would leave alone.
	if path, ok := e.trendsDB(); ok && ptQExists(path) && !e.trendsReady() {
		ptQFail("_init_trends_db would migrate trends.db")
	}
	f := &pcFollow{candidate: pyGT(delta, pyI(pcFollowMinDropPct)) && within}
	f.result = ptQPyObjDel(ptQPyObjDel(result, "_nudge_fill_pct_at_fire"), "_nudge_fire_epoch")
	if f.candidate {
		window, _ := e.detectContextWindow()
		recovered := ptQIntTrunc(pyDivN(pyMulN(pyI(window), delta), pyI(100)))
		f.event = e.planCompressionEvent(ptQCompressionEvent{
			feature:        "quality_nudge",
			originalText:   strings.Repeat(" ", int(max(0, recovered)*4)),
			compressedText: "nudge_followthrough:fill=" + ptQStr(nf) + "->" + ptQStr(cur),
			sessionID:      p.sessionID,
			detail: "estimated_recovery: fill " + ptQStr(nf) + "%->" + ptQStr(cur) + "% = " +
				itoa64(recovered) + " tokens on " + itoa64(window) + " context",
			verified: true,
			tier:     "estimated",
		})
	}
	t.follow = f
	t.finalResult, t.finalWrite = f.result, f.result
}

// execute runs the plan with the hook's 8 s budget (_install_hook_budget(8)).
func (t *pcPost) execute(stdout, stderr io.Writer) {
	rdCustomReset() // one process = one run in Python
	r := &ptRun{stdout: stdout, stderr: stderr}
	dl := startPtDeadline(pcPostBudgetS, stderr)
	r.dl = dl
	defer dl.cancel()
	t.run(r, stdout, stderr)
}

func (t *pcPost) run(r *ptRun, stdout, stderr io.Writer) {
	e, p := t.e, t.plan
	e.redactStatus = r.redactStatus
	remaining := r.dl.remaining
	if t.pulse != nil {
		e.runDaemonPulse(t.pulse, remaining)
	}
	lease := t.lock(remaining, stderr)
	if lease == nil {
		return
	}
	defer lease.release()
	// Double-checked locking: a bootstrap that waited for the lease finds the
	// cache another process just wrote.
	if t.bootstrap && ptQExists(p.cachePath) && len(ptQReadQualityCache(p.cachePath)) > 0 {
		return
	}
	if !ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, p.result) {
		return
	}
	for _, m := range t.msgs.markers {
		m.run()
	}
	if len(t.msgs.events) > 0 {
		r.redactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.events {
		e.runCompressionEvent(ev)
	}
	if t.msgs.secondWrite {
		ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, t.msgs.result)
	}
	e.recordNudges(p.sessionID, t.msgs.nudges)
	if t.msgs.stderr != "" {
		_, _ = io.WriteString(stderr, t.msgs.stderr)
	}
	_, _ = io.WriteString(stdout, t.msgs.stdout)
	t.runFollow(r)
	e.tickCheckpoints(p, t.finalResult, t.finalWrite, false)
}

// runFollow consumes the nudge fire state and credits the recovery.
func (t *pcPost) runFollow(r *ptRun) {
	f := t.follow
	if f == nil {
		return
	}
	e, p := t.e, t.plan
	credited := false
	if f.candidate {
		credited = e.checkpointRestoreCreditedRecently(p.sessionID)
	}
	consumed := ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, f.result)
	if f.candidate && !credited && consumed {
		r.redactStatus()
		e.runCompressionEvent(f.event)
	}
}

// checkpointRestoreCreditedRecently is quality_archive._checkpoint_restore_credited_recently.
func (e *ptQEnv) checkpointRestoreCreditedRecently(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	path, ok := e.trendsDB()
	if !ok || !ptQExists(path) {
		return false
	}
	db, ok := pyConnectRO(path, 5*time.Second)
	if !ok {
		return false
	}
	defer db.close()
	cutoff := ptPyNowISO(time.Now().Add(-pcFollowWindowS * time.Second))
	row, err := db.queryRow("SELECT 1 FROM savings_events WHERE event_type='checkpoint_restore' "+
		"AND session_id = ? AND timestamp >= ? AND tokens_saved > 0 LIMIT 1", sessionID, cutoff)
	return err == nil && row != nil
}

// lock is _acquire_quality_lock for quality_cache: the 2 s bootstrap lease or
// the short refresh lease, taken with reclaim_released for a PostCompact.
func (t *pcPost) lock(remaining func() float64, stderr io.Writer) *ptLease {
	e, p := t.e, t.plan
	name, timeout := "TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT", 0.15
	if t.bootstrap {
		name, timeout = "TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", 2.0
	}
	if raw, set := e.env(name); set && pyStrip(raw) != "" {
		f, valid, sure := pyParseFloatStr(pyStrip(raw))
		if !sure || !valid {
			ptQFail(name + " that float() refuses (Python warns on stderr)")
		}
		timeout = f
	}
	l := newPtLease(p.leasePath, max(0, timeout), true)
	l.reclaimReleased = t.post
	l.deadline = ptLeaseDeadline(remaining)
	if l.acquire() {
		return l
	}
	stem := pyStem(p.cachePath)
	if n := pyStrLen(stem); n > 8 {
		stem = pySliceFrom(stem, n-8)
	}
	var b strings.Builder
	for _, r := range stem {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			b.WriteRune(r)
		}
	}
	what := "served stale score"
	if t.bootstrap {
		what = "bootstrap skipped (no cache written)"
	}
	_, _ = io.WriteString(stderr, "[Token Optimizer] quality-cache: lease busy, "+what+" for session ..."+b.String()+"\n")
	return nil
}

// recentCompactBoundary is quality_archive._recent_compact_boundary(path): the
// transcript's newest compact_boundary row is under 120 s old, so the
// compaction PostCompact reports is already in the parse.
func (e *ptQEnv) recentCompactBoundary(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	if _, err := f.Seek(max(0, size-pcCompactTailBytes), io.SeekStart); err != nil {
		return false
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	mark := []byte("compact_boundary")
	var row pyObj
	found := false
	for i := bytes.LastIndex(tail, mark); i >= 0; {
		start := bytes.LastIndexByte(tail[:i], '\n') + 1
		end := len(tail)
		if j := bytes.IndexByte(tail[i:], '\n'); j >= 0 {
			end = i + j
		}
		if r, ok := pcBoundaryRow(tail[start:end]); ok {
			row, found = r, true
			break
		}
		i = bytes.LastIndex(tail[:start], mark)
	}
	if !found {
		return false
	}
	ts := e.keepwarmEpoch(ptQGet(row, "timestamp", nil))
	if ts == nil {
		return false
	}
	age := ptQEpoch(e.now) - *ts
	return 0 <= age && age <= pcBoundaryFreshS
}

// pcBoundaryRow is json.loads(line) being a system compact_boundary row.
func pcBoundaryRow(line []byte) (pyObj, bool) {
	if bytes.HasPrefix(line, []byte("\xef\xbb\xbf")) {
		ptQFail("utf-8-sig line in a transcript tail")
	}
	if !utf8.Valid(line) {
		return nil, false // json.loads(bytes) raises UnicodeDecodeError: row = None
	}
	v, err := pyJSONLoads(string(line))
	if err != nil {
		return nil, false
	}
	o, isObj := v.(pyObj)
	if !isObj {
		return nil, false
	}
	if ptQGet(o, "type", nil) == "system" && ptQGet(o, "subtype", nil) == "compact_boundary" {
		return o, true
	}
	return nil, false
}
