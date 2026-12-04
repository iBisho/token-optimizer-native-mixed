package main

// ups_quality.go: the `quality-cache --warn --quiet` subcommand of the
// UserPromptSubmit runner (userpromptsubmit_runner._sub_quality_cache_warn):
//
//  1. the dashboard-daemon pulse (every prompt; the pulse throttles itself),
//  2. the settings self-heal (a no-op, or a hand-off),
//  3. quality_cache(throttle=120, warn_threshold=70, quiet=True, warn=True,
//     pure_time_throttle=False, force=False): recompute when the cache is
//     120 s old OR the transcript is newer than it, then the same cache
//     write, messages and checkpoints as the PostToolUse tick, plus the
//     plain-text "Quality N/100" warning gated by _maybe_quality_warn.
//
// The PostToolUse tick's pieces (pt_quality_*.go) do the work; this file adds
// the gate, the warn branch and the order of the final writes. A missing
// cache (the bootstrap, 2 s lease, and the runner's recovery run) and a missing
// transcript (no output at all) are native too: ups_boot.go.

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const (
	upsWarnThreshold = 70
	upsDiagCap       = 256 * 1024
)

type upsTick struct {
	e     *ptQEnv
	pulse *ptQPulse
	plan  *ptQCachePlan // nil: quality_cache returns before writing anything
	msgs  ptQTickMessages

	warnFired   bool
	warnResult  pyObj // the result after _maybe_quality_warn (the third write)
	warnStdout  string
	warnStderr  string
	warnRows    []ptQNudgeRow
	finalResult pyObj // what the checkpoints see as `result`
	finalWrite  pyObj // the cache file's content when they run

	bootstrap bool     // no cache file yet (ups_boot.go)
	retry     *upsBoot // the runner's recovery run, if the cache is still missing afterwards
}

// upsPlanTick plans the subcommand; it hands off (ptQFail) wherever the
// native tick is not certain.
func (e *ptQEnv) upsPlanTick(in map[string]any) *upsTick {
	t := &upsTick{e: e}
	t.pulse = e.planDaemonPulse(ptInterp, ptPluginRoot)
	e.upsSelfHealNoop(ptPluginRoot)

	sj, isStr := in["transcript_path"].(string)
	if !isStr || sj == "" {
		ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
	}
	tst, err := os.Stat(sj)
	if err != nil {
		// filepath None: quality_cache returns None before it computes or
		// writes anything, and so does the recovery run that follows.
		return t
	}
	cachePath := e.cachePathFor(sj)
	cst, err := os.Stat(cachePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ptQFail("quality cache stat error")
		}
		t.bootstrap = true // no cache yet: the 2 s bootstrap lease, then the recovery run
	} else {
		age := e.now.Sub(cst.ModTime()).Seconds()
		unchanged := float64(tst.ModTime().UnixNano())/1e9 <= float64(cst.ModTime().UnixNano())/1e9
		if age < ptQThrottleSeconds && unchanged {
			return t // throttled: quality_cache returns None
		}
	}
	t.plan = e.planQualityCacheBody(sj, cachePath)
	t.msgs = e.planTickMessages(t.plan)
	t.planWarn()
	if t.bootstrap {
		t.planBootRetry(in)
	}
	return t
}

// upsSelfHealNoop is userpromptsubmit_runner._quality_cache_self_heal: a
// plugin install (the plugin cache path, or the plugin registry naming this
// plugin) does nothing. A script install reads settings.json's
// UserPromptSubmit hooks and may run setup_quality_bar, which this port does
// not judge: it hands off whenever settings.json exists (the quality-cache
// gate's version of the self-heal differs here, so selfHealIsNoop is not used).
func (e *ptQEnv) upsSelfHealNoop(pluginRoot string) {
	measurePy := filepath.Join(pluginRoot, "skills", "token-optimizer", "scripts", "measure.py")
	resolved, err := filepath.EvalSymlinks(measurePy)
	if err != nil {
		ptQFail("measure.py path that Path.resolve may spell differently")
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if strings.Contains(strings.ReplaceAll(resolved, `\`, "/"), "/plugins/cache/") {
		return
	}
	reg := ptQReadJSON(filepath.Join(e.claudeDir, "plugins", "installed_plugins.json"), false)
	switch reg.state {
	case ptQFileOK:
		d, ok := reg.v.(pyObj)
		if !ok {
			return // an AttributeError the runner's try swallows
		}
		switch p := ptQGet(d, "plugins", pyObj{}).(type) {
		case pyObj:
			for _, kv := range p {
				if strings.Contains(ptQLower(kv.k), "token-optimizer") {
					return
				}
			}
		case []any:
			for _, k := range p {
				s, ok := k.(string)
				if !ok {
					return
				}
				if strings.Contains(ptQLower(s), "token-optimizer") {
					return
				}
			}
		case string:
			// iterating a str yields single characters: no match
		default:
			return
		}
	case ptQFileBadUTF8:
		return // UnicodeDecodeError escapes _is_plugin_installed into the runner's try
	}
	if ptQExists(filepath.Join(e.claudeDir, "settings.json")) {
		ptQFail("script install: setup_quality_bar may rewrite settings.json")
	}
}

// planWarn is the `warn and result["measured"] and _maybe_quality_warn(...)`
// branch and the state the checkpoints then run on.
func (t *upsTick) planWarn() {
	e, p := t.e, t.plan
	res := ptQDeepCopy(t.msgs.result).(pyObj)
	written := p.result
	if t.msgs.secondWrite {
		written = t.msgs.result
	}
	t.finalResult, t.finalWrite = t.msgs.result, written
	if ptQGet(res, "measured", nil) != true {
		return
	}
	// _maybe_quality_warn(result, 70)
	score := ptQGet(res, "score", nil)
	if score == nil {
		return
	}
	sn := ptQMustNum(score)
	if pyGE(sn, pyI(upsWarnThreshold)) {
		return
	}
	warnCount := ptQMustNum(ptQGet(res, "_warn_count", int64(0)))
	lastEpoch := ptQMustNum(ptQGet(res, "_warn_last_epoch", int64(0)))
	lastBand := ptQGet(res, "_warn_last_band", nil)
	var band int64
	if sn.isF {
		f := math.Floor(sn.f / 10)
		if f != f || f-f != 0 {
			ptQFail("band of a non-finite score")
		}
		band = int64(f)
	} else {
		band = sn.i / 10
		if sn.i%10 != 0 && sn.i < 0 {
			band--
		}
	}
	if pyGE(warnCount, pyI(ptQNudgeSessionCap)) {
		return
	}
	nowF := ptQEpoch(e.now)
	if pyLT(pySubN(pyFl(nowF), lastEpoch), pyI(ptQNudgeCooldownS)) {
		return
	}
	if lastBand != nil && pyGE(pyI(band), ptQMustNum(lastBand)) {
		return
	}
	res = pyObjSet(res, "_warn_count", pyAddN(warnCount, pyI(1)).value())
	res = pyObjSet(res, "_warn_last_epoch", nowF)
	res = pyObjSet(res, "_warn_last_band", band)
	t.warnFired = true
	t.warnResult = res

	// context_pressure.should_inject(informational): the cache just written.
	stem := ptQStemOf(p.filepath)
	for _, r := range stem {
		if !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')) {
			ptQFail("context_pressure would read another cache file (isalnum sanitizer)")
		}
	}
	fill, st := pyFloatAny(ptQOr(ptQGet(res, "fill_pct", int64(0)), int64(0)))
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
		t.warnStderr = "[Token Optimizer] Suppressed quality_warning (context pressure: " + pressure + ")\n"
	} else {
		tel := e.absoluteContextTokens(p.qd, p.sessionID)
		sizeOK := tel != nil && tel.tokens >= ptQSizeNudgeMinTokens
		scoreText := pyDumps(res0(res, "score"), true, false)
		switch {
		case pyLT(sn, pyI(50)) && sizeOK:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100 (critical). /clear with checkpoint.\n"
			t.warnRows = e.upsNudgeRows(p, tel, "fresh_session")
		case pyLT(sn, pyI(50)):
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100 (critical).\n"
		case sizeOK:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100. /compact.\n"
			t.warnRows = e.upsNudgeRows(p, tel, "compact_tip")
		default:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100.\n"
		}
	}
	t.finalResult, t.finalWrite = res, res
}

func res0(o pyObj, key string) any { return ptQGet(o, key, nil) }

// upsNudgeRows is nudge_followthrough.record_emitted for one kind (the model
// lookup and _init_trends_db run even when no row follows).
func (e *ptQEnv) upsNudgeRows(p *ptQCachePlan, tel *ptQAbsTokens, kind string) []ptQNudgeRow {
	if _, ok := e.resolveSessionModelTier12(p.sessionID); !ok {
		if path, ok := e.trendsDB(); ok && ptQExists(path) && !e.trendsReady() {
			ptQFail("record_emitted would run _init_trends_db on an unmigrated trends.db")
		}
	}
	if !e.trendsReady() {
		ptQFail("nudge_followthrough.record would run _init_trends_db on an unmigrated trends.db")
	}
	model := e.resolveSessionModel(p.sessionID)
	var tokens any
	if tel != nil {
		tokens = tel.tokens
	}
	return []ptQNudgeRow{{kind: kind, tokens: tokens, model: model, path: p.filepath}}
}

// run is _sub_quality_cache_warn's body: its stdout, and its stderr text
// (which the runner routes to the diagnostics log).
func (t *upsTick) run(r *ptRun, stderr *strings.Builder) string {
	out := t.runWarn(r, stderr)
	return out + t.runBootRetry(r, stderr)
}

// runWarn is the `quality-cache --warn` call itself.
func (t *upsTick) runWarn(r *ptRun, stderr *strings.Builder) string {
	e := t.e
	e.redactStatus = r.redactStatus
	remaining := r.dl.remaining
	if t.pulse != nil {
		e.runDaemonPulse(t.pulse, remaining)
	}
	if t.plan == nil {
		return ""
	}
	p := t.plan
	lease := t.lockLease(remaining, stderr)
	if lease == nil {
		return ""
	}
	defer lease.release()
	if t.bootstrap && t.cacheWrittenByOther() {
		return "" // double-checked locking: another process bootstrapped it while this one waited
	}
	if !ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, p.result) {
		return ""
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
	stderr.WriteString(t.msgs.stderr)
	out := t.msgs.stdout
	if t.warnFired {
		stderr.WriteString(t.warnStderr)
		out += t.warnStdout
		e.recordNudges(p.sessionID, t.warnRows)
		ptQWriteQualityCache(e.cacheDir, p.cachePath, p.markerPath, t.warnResult)
	}
	// Progressive and milestone checkpoints, after the prints, before the
	// lease is released.
	e.tickCheckpoints(p, t.finalResult, t.finalWrite, false)
	return out
}

// upsDryCheckpoints runs the checkpoint decisions without writing, so a
// capture this port cannot build hands off before anything is written.
func (t *upsTick) dryCheckpoints() {
	if t.plan != nil {
		t.e.tickCheckpoints(t.plan, t.finalResult, t.finalWrite, true)
	}
}

// ---- diagnostics log (userpromptsubmit_runner._write_diagnostics) -------------------

// upsWriteDiagnostics appends text to <snapshot>/userpromptsubmit_diagnostics.log
// (capped to its last 256 KB), failing silently.
func upsWriteDiagnostics(snap, text string) {
	if text == "" {
		return
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	path := snap + string(os.PathSeparator) + "userpromptsubmit_diagnostics.log"
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_, werr := io.WriteString(f, ptQCRLF(text))
	_ = f.Close()
	if werr != nil {
		return
	}
	if st, err := os.Stat(path); err == nil && st.Size() > upsDiagCap {
		if data, err := os.ReadFile(path); err == nil && len(data) > upsDiagCap {
			_ = os.WriteFile(path, data[len(data)-upsDiagCap:], 0o666)
		}
	}
}
