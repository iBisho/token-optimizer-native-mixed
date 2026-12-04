//go:build windows

package main

// ss_eh_misc_subagent_windows.go: two ensure-health blocks from
// skills/token-optimizer/scripts/_measure/cache_policy.py:
//
//	subagent_cache  _subagent_cache_session_start_lines() with
//	                subagent_cache_enable(automatic=True), _subagent_cache_auto_gate,
//	                _subagent_cache_verdict_for, _subagent_cache_judge_payoff,
//	                _subagent_cache_record_decision, _subagent_cache_spawn_scan,
//	                the marker / settings readers and the O_EXCL scan lock.
//	recs_fresh      _recs_ensure_fresh() with _recs_read_record and
//	                _recs_spawn_refresh.
//
// ADVISE-ONLY is native: the marker is read, the cached verdict judged and
// recorded, the detached scan spawned. The paths that write settings.json
// (the TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1 opt-in automation and tripwire,
// the opt-out undo of a key Token Optimizer set) go to Python.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
)

const (
	ssSCKey          = "subagentPromptCacheTtl"       // _SUBAGENT_CACHE_KEY
	ssSCMarkerName   = "subagent_cache_state.json"    // _SUBAGENT_CACHE_MARKER_NAME
	ssSCVerdictName  = "subagent_cache_verdict.json"  // _SUBAGENT_CACHE_VERDICT_NAME
	ssSCScanLockName = "subagent_cache_scan.lock"     // _SUBAGENT_CACHE_SCAN_LOCK_NAME
	ssSCScanToken    = "TO_SUBAGENT_CACHE_SCAN_TOKEN" // _SUBAGENT_CACHE_SCAN_TOKEN_ENV
	ssSCEnv          = "TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H"
	ssSCLockStale    = 300   // _SUBAGENT_CACHE_SCAN_LOCK_STALE
	ssSCVerdictAge   = 86400 // _SUBAGENT_CACHE_VERDICT_MAX_AGE
	ssSCMinRequests  = 200   // _SUBAGENT_CACHE_TRIPWIRE_MIN_REQUESTS
	ssSCMargin       = 1.15  // _SUBAGENT_CACHE_AUTO_ENABLE_MARGIN

	ssRecsRecordName = "usage_recommendations.json"         // _RECS_RECORD_NAME
	ssRecsLockName   = "usage_recommendations_refresh.lock" // _RECS_LOCK_NAME
	ssRecsToken      = "TO_USAGE_RECS_REFRESH_TOKEN"        // _RECS_TOKEN_ENV
	ssRecsLockStale  = 300                                  // _RECS_LOCK_STALE
	ssRecsRefreshS   = 86400                                // _RECS_REFRESH_SECONDS
)

// ---- subagent_cache ----------------------------------------------------------------------

// ssEHSubagentCache is `for line in _subagent_cache_session_start_lines():
// print(json.dumps({"systemMessage": line}))`. With the opt-in env unset
// (the only state handled natively) it never returns a line.
func ssEHSubagentCache(c *ssCtx) {
	ssMiscGuard(func() { ssSCEnable(c) })
}

// ssSCEnvWord is str(os.environ.get(ENV)).strip().lower() ("" and false when unset).
func ssSCEnvWord(c *ssCtx, key string) (string, bool) {
	raw, set := c.env.env(key)
	if !set {
		return "", false
	}
	return ptQLower(pyStrip(raw)), true
}

// ssSCEnable is subagent_cache_enable(automatic=True) followed by the
// "1h key already in place" bookkeeping of _subagent_cache_session_start_lines.
func ssSCEnable(c *ssCtx) {
	now := ssMiscNowS()
	if w, set := ssSCEnvWord(c, ssSCEnv); set {
		switch w {
		case "1", "true", "on", "yes":
			ptQFail("subagent_cache_force_on") // the opted-in automatic write + tripwire
		case "0", "false", "off", "no":
			marker := ssSCReadMarker(c)
			_, ok := ssReadSettingsForWrite(c)
			if ok && marker != nil && ssSCState(marker) == "set" {
				ptQFail("subagent_cache_optout_undo") // removes the key from settings.json
			}
			return // opted-out
		}
	}
	marker := ssSCReadMarker(c)
	switch mstate := ssSCState(marker); mstate {
	case "user-declined", "auto-reverted", "opted-out", "removed":
		return // sticky
	case "set":
		data, ok := ssReadSettingsForWrite(c)
		if !ok {
			return // unknown-settings
		}
		val, has := pyObjGet(data, ssSCKey)
		if s, isStr := val.(string); has && isStr && s == "1h" {
			ssSCJudgeInPlace(c)
			return
		}
		var prev any = "(absent)"
		if has && val != nil {
			prev = val
		}
		marker = pyObjSet(marker, "state", "user-declined")
		marker = pyObjSet(marker, "declined_ts", now)
		marker = pyObjSet(marker, "declined_previous", prev)
		ssSCWriteMarker(c, marker)
		return
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.env.env(k); pyStrip(v) != "" {
			return // env-override
		}
	}
	if ssSCExternalHolder(c) {
		return // external-setting / unknown-settings
	}
	data, ok := ssReadSettingsForWrite(c)
	if !ok {
		return
	}
	if val, has := pyObjGet(data, ssSCKey); has {
		ssSCWriteMarker(c, pyObj{{"state", "user-set"}, {"ts", now}, {"set_by", "user"}})
		if s, isStr := val.(string); isStr && s == "1h" {
			ssSCJudgeInPlace(c)
		}
		return
	}
	ssSCAutoGate(c, marker, now)
}

// ssSCState is (marker or {}).get("state") as a str ("" for anything else).
func ssSCState(marker pyObj) string {
	v, _ := pyObjGet(marker, "state")
	s, _ := v.(string)
	return s
}

// ssSCReadMarker is _subagent_cache_read_marker() (nil: None).
func ssSCReadMarker(c *ssCtx) pyObj {
	f := ptQReadJSON(filepath.Join(c.snap, ssSCMarkerName), false)
	if f.state != ptQFileOK {
		return nil
	}
	o, _ := f.v.(pyObj)
	return o
}

// ssSCWriteMarker is _subagent_cache_write_marker(record): json.dump to a
// mkstemp sibling, then os.replace. Never raises.
func ssSCWriteMarker(c *ssCtx, rec pyObj) {
	ssMiscWriteJSONAtomic(filepath.Join(c.snap, ssSCMarkerName), rec, ".subagent_cache.")
}

// ssMiscWriteJSONAtomic is _subagent_cache_write_json_atomic(path, record, prefix).
func ssMiscWriteJSONAtomic(path string, rec pyObj, prefix string) {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, prefix+"*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(pyDumps(rec, true, false))
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		_ = os.Remove(name)
		return
	}
	if os.Rename(name, path) != nil {
		_ = os.Remove(name)
	}
}

// ssReadSettingsForWrite is lifecycle._read_settings_for_write() (allow_missing=False).
func ssReadSettingsForWrite(c *ssCtx) (pyObj, bool) {
	f := ptQReadJSON(filepath.Join(c.home, "settings.json"), true)
	if f.state != ptQFileOK {
		return nil, false // missing, not a regular file, unreadable, malformed
	}
	o, ok := f.v.(pyObj)
	if !ok {
		return nil, false
	}
	return o, true
}

// ssSCExternalHolder is `_subagent_cache_external_key_holder() is not None`:
// managed-settings.json, then the project's .claude/settings.json and
// settings.local.json (read utf-8-sig).
func ssSCExternalHolder(c *ssCtx) bool {
	if c.env.cwd == "" {
		ssMiscAbortNow() // Path.cwd() raised
	}
	base, _ := c.env.env("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	for _, src := range []string{
		filepath.Join(base, "ClaudeCode", "managed-settings.json"),
		filepath.Join(c.env.cwd, ".claude", "settings.json"),
		filepath.Join(c.env.cwd, ".claude", "settings.local.json"),
	} {
		f := ptQReadJSON(src, true)
		switch f.state {
		case ptQFileMissing:
			continue
		case ptQFileOK:
			if o, isObj := f.v.(pyObj); isObj {
				if _, has := pyObjGet(o, ssSCKey); has {
					return true
				}
			}
			continue
		}
		return true // exists but unreadable: "unknown" never writes
	}
	return false
}

// ssSCJudgeInPlace is the session-start branch for a "1h" key already in
// place (TO's marker "set", or the user's own). It calls
// _subagent_cache_verdict_for(now=None, ...), whose float(None) always
// answers "missing": so it always (lock permitting) spawns the scan.
func ssSCJudgeInPlace(c *ssCtx) {
	marker := ssSCReadMarker(c)
	var since *float64
	if ssSCState(marker) == "set" {
		v, has := pyObjGet(marker, "set_ts")
		if !has {
			ssMiscAbortNow() // marker["set_ts"]: KeyError
		}
		if f, st := pyFloatAny(v); st == pyFloatOK {
			since = &f
		}
	}
	ssSCSpawnScan(c, ssMiscNowS(), since)
}

// ssSCAutoGate is _subagent_cache_auto_gate(marker, now).
func ssSCAutoGate(c *ssCtx, marker pyObj, now float64) {
	state, rec := ssSCVerdictFor(c, now)
	var decision pyObj
	if state == "fresh" {
		complete, _ := pyObjGet(rec, "complete")
		payoffV, _ := pyObjGet(rec, "payoff")
		payoff, isObj := payoffV.(pyObj)
		if ptQTruthy(complete) && isObj {
			decision = ssSCJudge(payoff)
		} else {
			reason, _ := pyObjGet(rec, "reason")
			r := "partial"
			if ptQTruthy(reason) {
				r = ptQStr(reason)
			}
			decision = pyObj{{"decision", "not-enough-data"},
				{"reason", "not enough data: the last payoff scan did not finish (" + r + ")"}}
		}
		ts, _ := pyObjGet(rec, "ts")
		decision = pyObjSet(decision, "verdict_ts", ts)
	} else {
		ssSCSpawnScan(c, now, nil)
		decision = pyObj{{"decision", "pending"}, {"verdict_ts", nil},
			{"reason", "payoff scan runs in the background; it is judged at a later session start"}}
	}
	ssSCRecordDecision(c, marker, decision, now)
}

// ssSCVerdictFor is _subagent_cache_verdict_for(now, since_ts=None).
func ssSCVerdictFor(c *ssCtx, now float64) (string, pyObj) {
	f := ptQReadJSON(filepath.Join(c.snap, ssSCVerdictName), false)
	if f.state != ptQFileOK {
		return "missing", nil
	}
	rec, ok := f.v.(pyObj)
	if !ok {
		return "missing", nil
	}
	have, _ := pyObjGet(rec, "since_ts")
	ts, _ := pyObjGet(rec, "ts")
	tf, st := pyFloatAny(ts)
	if st != pyFloatOK {
		return "missing", nil
	}
	if have != nil {
		return "missing", nil // a verdict for another window
	}
	age := now - tf
	if age > ssSCVerdictAge || age < -3600 {
		return "stale", rec
	}
	return "fresh", rec
}

// ssSCJudge is _subagent_cache_judge_payoff(payoff).
func ssSCJudge(payoff pyObj) pyObj {
	get := func(k string) any { v, _ := pyObjGet(payoff, k); return v }
	n := ssPyIntOr(get("subagent_requests"), 0)
	days := ssPyIntOr(get("window_days"), 30)
	if n < ssSCMinRequests {
		return pyObj{{"decision", "not-enough-data"}, {"reason", "not enough data: " + strconv.FormatInt(n, 10) +
			" subagent requests in the last " + strconv.FormatInt(days, 10) + " days, need " + strconv.Itoa(ssSCMinRequests)}}
	}
	saved := ssPyFloatOr(get("savings_usd_est"))
	premium := ssPyFloatOr(get("extra_write_cost_usd_est"))
	if saved > 0 && saved >= ssSCMargin*premium {
		tokens := ssPyIntOr(get("missed_read_tokens"), 0) + ssPyIntOr(get("realized_read_tokens"), 0)
		return pyObj{{"decision", "recommend"}, {"tokens", tokens}, {"days", days},
			{"reason", "pays: saved $" + ssFmt2(saved) + " vs premium $" + ssFmt2(premium)}}
	}
	return pyObj{{"decision", "would-not-pay"},
		{"reason", "would not pay: saved $" + ssFmt2(saved) + " vs premium $" + ssFmt2(premium)}}
}

// ssSCRecordDecision is _subagent_cache_record_decision(marker, decision, now).
func ssSCRecordDecision(c *ssCtx, marker, decision pyObj, now float64) {
	var priorV any
	if marker != nil {
		priorV, _ = pyObjGet(marker, "auto_decision")
	}
	prior := pyObj{}
	if ptQTruthy(priorV) {
		o, isObj := priorV.(pyObj)
		if !isObj {
			ssMiscAbortNow() // prior.get: AttributeError
		}
		prior = o
	}
	pd, _ := pyObjGet(prior, "decision")
	dd, _ := pyObjGet(decision, "decision")
	if ssPyEq(pd, dd) {
		pv, _ := pyObjGet(prior, "verdict_ts")
		dv, _ := pyObjGet(decision, "verdict_ts")
		if ssPyEq(pv, dv) {
			pts, _ := pyObjGet(prior, "ts")
			if f, st := pyFloatAny(pts); st == pyFloatOK && now-f < 86400 {
				return
			}
		}
	}
	rec := append(pyObj{}, marker...)
	ad := append(pyObj{}, decision...)
	ad = pyObjSet(ad, "ts", now)
	rec = pyObjSet(rec, "auto_decision", ad)
	ssSCWriteMarker(c, rec)
}

// ssSCSpawnScan is _subagent_cache_spawn_scan(now, since_ts): take the scan
// lock, then start `pythonw measure.py subagent-cache scan [--since X]`
// detached with the lock token in its environment.
func ssSCSpawnScan(c *ssCtx, now float64, since *float64) {
	if c.interp == "" {
		ptQFail("unknown interpreter for the subagent-cache scan spawn")
	}
	argv := []string{stDetachedPython(c.interp), ssDmnMeasurePy(c), "subagent-cache", "scan"}
	if since != nil {
		argv = append(argv, "--since", pyFloatStr(*since))
	}
	lock := filepath.Join(c.snap, ssSCScanLockName)
	token, ok := ssMiscLockAcquire(lock, ssSCLockStale, now)
	if !ok {
		return
	}
	if !ssMiscSpawn(argv, ssMiscChildEnv(c, ssSCScanToken, token), "") {
		ssMiscLockRelease(lock, token)
		stLogSpawnFailure(c.snap, "subagent-cache payoff scan spawn failed")
	}
}

// ---- recs_fresh --------------------------------------------------------------------------

// ssEHRecsFresh is _recs_ensure_fresh(): spawn the detached refresh when the
// usage-recommendations record is missing or older than a day (a
// provisional one: older than the lock's stale age).
func ssEHRecsFresh(c *ssCtx) {
	ssMiscGuard(func() {
		if v, _ := c.env.env("PYTEST_CURRENT_TEST"); v != "" {
			return
		}
		if rec := ssRecsReadRecord(c); rec != nil {
			limit := float64(ssRecsRefreshS)
			if p, _ := pyObjGet(rec, "provisional"); ptQTruthy(p) {
				limit = ssRecsLockStale
			}
			mts, _ := pyObjGet(rec, "measured_ts")
			var m any = int64(0)
			if ptQTruthy(mts) {
				m = mts
			}
			if f, st := pyFloatAny(m); st == pyFloatOK && ssMiscNowS()-f < limit {
				return
			}
		}
		if c.interp == "" {
			ptQFail("unknown interpreter for the recommendations refresh spawn")
		}
		argv := []string{stDetachedPython(c.interp), ssDmnMeasurePy(c), "recommendations", "refresh"}
		lock := filepath.Join(c.snap, ssRecsLockName)
		token, ok := ssMiscLockAcquire(lock, ssRecsLockStale, ssMiscNowS())
		if !ok {
			return
		}
		if !ssMiscSpawn(argv, ssMiscChildEnv(c, ssRecsToken, token), "") {
			ssMiscLockRelease(lock, token)
			stLogSpawnFailure(c.snap, "usage recommendations refresh spawn failed")
		}
	})
}

// ssRecsReadRecord is _recs_read_record() (nil: None).
func ssRecsReadRecord(c *ssCtx) pyObj {
	f := ptQReadJSON(filepath.Join(c.snap, ssRecsRecordName), false)
	if f.state != ptQFileOK {
		return nil
	}
	rec, ok := f.v.(pyObj)
	if !ok {
		return nil
	}
	schema, _ := pyObjGet(rec, "schema")
	items, _ := pyObjGet(rec, "items")
	if _, isList := items.([]any); !isList || !ssPyEq(schema, int64(1)) {
		return nil
	}
	return rec
}

// ---- Python value helpers ----------------------------------------------------------------

// ssPyIntOr is int(v or def); a ValueError / TypeError / OverflowError
// escapes the helper (ssMiscAbort).
func ssPyIntOr(v any, def int64) int64 {
	if !ptQTruthy(v) {
		return def
	}
	switch x := v.(type) {
	case bool:
		return 1 // truthy
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("int outside int64")
			}
			return n
		}
		return ssPyIntOfFloat(pyFloatOf(x))
	case float64:
		return ssPyIntOfFloat(x)
	case int64:
		return x
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of an unusual str")
		}
		if !valid {
			ssMiscAbortNow()
		}
		return n
	}
	ssMiscAbortNow() // TypeError
	return 0
}

func ssPyIntOfFloat(f float64) int64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		ssMiscAbortNow() // ValueError / OverflowError
	}
	return pyTruncInt(f)
}

// ssPyFloatOr is float(v or 0.0); errors escape (ssMiscAbort).
func ssPyFloatOr(v any) float64 {
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		ssMiscAbortNow()
	}
	return f
}

// ssFmt2 is f"{x:.2f}".
func ssFmt2(x float64) string {
	switch {
	case math.IsNaN(x):
		return "nan"
	case math.IsInf(x, 1):
		return "inf"
	case math.IsInf(x, -1):
		return "-inf"
	}
	return strconv.FormatFloat(x, 'f', 2, 64)
}

// ssPyEq is a == b for decoded JSON scalars (numbers compare by value,
// bool counts as 0/1). Containers are not compared here.
func ssPyEq(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if sa, ok := a.(string); ok {
		sb, ok2 := b.(string)
		return ok2 && sa == sb
	}
	if _, ok := b.(string); ok {
		return false
	}
	isCont := func(v any) bool {
		switch v.(type) {
		case []any, pyObj, map[string]any:
			return true
		}
		return false
	}
	switch ca, cb := isCont(a), isCont(b); {
	case ca && cb:
		ptQFail("== on two containers")
	case ca || cb:
		return false // a list / dict never equals a number or bool
	}
	na, oka := ptQNumOf(a)
	nb, okb := ptQNumOf(b)
	if !oka || !okb {
		ptQFail("== on an unexpected type")
	}
	if !na.isF && !nb.isF {
		return na.i == nb.i
	}
	return na.float() == nb.float()
}
