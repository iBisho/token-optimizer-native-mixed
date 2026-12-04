package main

// pt_quality_cache.go: the cache, throttle and lease part of the due quality
// tick (slice B3, posttool-spec.md section 13), ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py quality_cache
// (5188-5409) for the PostToolUse call quality_cache_gate makes
// (throttle_seconds=120, quiet=True, pure_time_throttle=True, force=False,
// warn=False, post_compact=False), _quality_cache_path_for /
// _quality_cache_throttle_marker (3608-3632), _read_quality_cache (4091),
// _write_quality_cache (3970-4005), _acquire_quality_lock /
// _release_quality_lock (5148-5185), _settled_compactions /
// _quality_scores_comparable (4467-4490) and _CARRY_KEYS.
//
// planQualityCache is read-only: it decides whether Python would write
// anything and builds the exact result dict. The writes (lease, cache file,
// throttle marker) happen in (*ptQCachePlan).write. Python computes under the
// lease; the port computes first and writes under it, which only changes
// which of two concurrent ticks wins (each write is a complete result).

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	ptQThrottleSeconds    = 120
	ptQCompactBumpWindowS = 60
)

var ptQCarryKeys = []string{"_nudge_fill_pct_at_fire", "_nudge_fire_epoch", "_nudge_count", "_nudge_last_epoch",
	"_nudge_previous_score", "_fresh_nudge_fired", "_loop_warning_count", "progressive_bands_captured",
	"_last_fill_warn_level", "_last_tool_call_warn_level", "_warn_count", "_warn_last_epoch", "_warn_last_band",
	"_context_advisory_fired"}

// ptQCachePlan is a tick that writes: the result to store and where.
type ptQCachePlan struct {
	cachePath  string
	markerPath string
	leasePath  string
	filepath   string         // the transcript (Path(session_jsonl))
	sessionID  string         // Path(cache_path).stem without "quality-cache-"
	prev       pyObj          // prev_result
	qd         *ptQualityData // quality_data after the score
	result     pyObj
}

// ptQStemOf is Path(p).stem for the paths this port resolves (refused when
// pathlib could split the suffix differently).
func ptQStemOf(p string) string {
	if strings.HasSuffix(p, ".") || strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) {
		ptQFail("path whose stem pathlib may split differently")
	}
	for _, part := range pathParts(p) {
		if part == "." || part == ".." {
			ptQFail("path with . or .. parts")
		}
	}
	return pyStem(p)
}

func (e *ptQEnv) cachePathFor(transcript string) string {
	return filepath.Join(e.cacheDir, "quality-cache-"+ptQStemOf(transcript)+".json")
}

// throttleMarkerFor is _quality_cache_throttle_marker(cache_path=cache_path).
func (e *ptQEnv) throttleMarkerFor(cachePath string) string {
	identity := strings.TrimPrefix(pyStem(cachePath), "quality-cache-")
	if identity == "" {
		return filepath.Join(e.cacheDir, ".quality-cache-throttle")
	}
	var b strings.Builder
	n := 0
	for _, r := range identity {
		if n == 128 {
			break
		}
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return filepath.Join(e.cacheDir, ".quality-cache-throttle-"+b.String())
}

// ptQExists is Path.exists().
func ptQExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// readQualityCache is _read_quality_cache: the decoded JSON, or {} (the
// caller requires a dict, as quality_cache's .get calls do).
func ptQReadQualityCache(path string) pyObj {
	f := ptQReadJSON(path, false)
	switch f.state {
	case ptQFileMissing, ptQFileNotRegular, ptQFileReadError, ptQFileBadJSON:
		return pyObj{}
	case ptQFileBadUTF8:
		ptQFail("quality cache that is not UTF-8") // a ValueError quality_cache does not catch
	}
	o, ok := f.v.(pyObj)
	if !ok {
		if !ptQTruthy(f.v) {
			return pyObj{} // `x or {}`
		}
		ptQFail("quality cache that is not a dict")
	}
	return o
}

// ptQIntOrZero is int(v or 0) where a TypeError/ValueError/OverflowError
// means "unknown" (ok=false).
func ptQIntOrZero(v any) (int64, bool) {
	if !ptQTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of an unusual str")
		}
		return n, valid
	case []any, pyObj:
		return 0, false
	}
	n := ptQMustNum(v)
	if n.isF {
		if n.f != n.f || n.f-n.f != 0 {
			return 0, false
		}
		if math.Abs(n.f) >= 9.2e18 {
			ptQFail("int() beyond int64")
		}
		return pyTruncInt(n.f), true
	}
	return n.i, true
}

// ptQFloatOrZero is float(v or 0); ok=false where Python raises.
func ptQFloatOrZero(v any) (float64, bool) {
	if !ptQTruthy(v) {
		return 0, true
	}
	f, st := pyFloatAny(v)
	return f, st == pyFloatOK
}

// settledCompactions is _settled_compactions(parsed, prev_result, post_compact).
func (e *ptQEnv) settledCompactions(parsed int64, prev pyObj, postCompact bool) int64 {
	pc, ok1 := ptQIntOrZero(ptQGet(prev, "compactions", int64(0)))
	last, ok2 := ptQFloatOrZero(ptQGet(prev, "_compact_bumped_at", nil))
	if !ok1 || !ok2 {
		return 0
	}
	pc, parsed = max(0, pc), max(0, parsed)
	now := float64(e.now.UnixNano()) / 1e9
	if pc > parsed && 0 <= now-last && now-last < ptQCompactBumpWindowS {
		return pc
	}
	if postCompact {
		return parsed + 1
	}
	return parsed
}

// ptQScoresComparable is _quality_scores_comparable(prev_result, result).
func ptQScoresComparable(prev, result pyObj) bool {
	pv, ok := pyObjGet(prev, "score_version")
	if !ok || pv == nil {
		return false
	}
	rv := ptQGet(result, "score_version", int64(3))
	if s, isStr := pv.(string); isStr {
		r, rIsStr := rv.(string)
		return rIsStr && r == s
	}
	a, okA := ptQNumOf(pv)
	b, okB := ptQNumOf(rv)
	if !okA || !okB {
		ptQFail("score_version of an unusual type")
	}
	return !pyLT(a, b) && !pyLT(b, a)
}

// ptQUTCISO is datetime.now(timezone.utc).isoformat().
func ptQUTCISO(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + strconv.Itoa(1_000_000 + us)[1:]
	}
	return s + "+00:00"
}

// ptQPathName is Path(p).name on Windows.
func ptQPathName(p string) string {
	p = strings.TrimRight(p, `\/`)
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		p = p[i+1:]
	}
	if len(p) == 2 && p[1] == ':' {
		return ""
	}
	return p
}

// planQualityCache is quality_cache(...) up to and including the result it
// would write. write=false: Python returns before writing anything. ok=false:
// hand the tick to Python.
func (e *ptQEnv) planQualityCache(transcriptPath any) (plan *ptQCachePlan, write, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			plan, write, ok = nil, false, false
		}
	}()
	plan, write = e.planQualityCacheRaw(transcriptPath)
	return plan, write, true
}

func (e *ptQEnv) planQualityCacheRaw(transcriptPath any) (*ptQCachePlan, bool) {
	sj, isStr := transcriptPath.(string)
	if !isStr || sj == "" {
		ptQFail("no transcript_path: quality_cache would search the session jsonl by id")
	}
	if !ptQExists(sj) {
		return nil, false // filepath None: the global cache is never written by a throttle-only tick
	}
	cachePath := e.cachePathFor(sj)
	cst, err := os.Stat(cachePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ptQFail("quality cache stat error")
		}
		return nil, false // a throttle-only tick never bootstraps the cache
	}
	if e.now.Sub(cst.ModTime()).Seconds() < ptQThrottleSeconds {
		return nil, false
	}
	return e.planQualityCacheBody(sj, cachePath), true
}

// planQualityCacheBody is the recompute of quality_cache once its gate has let
// the call through (the transcript sj exists and cachePath is its cache file):
// the result it would write. The PostToolUse tick gates on the cache's age
// alone (planQualityCacheRaw); UserPromptSubmit gates on age OR a newer
// transcript and calls this directly.
func (e *ptQEnv) planQualityCacheBody(sj, cachePath string) *ptQCachePlan {
	return e.planQualityCacheBodyOpts(sj, cachePath, false)
}

// planQualityCacheBodyOpts is planQualityCacheBody for quality_cache(post_compact=...):
// the PostCompact hook counts the compaction it reports (pc_post.go).
func (e *ptQEnv) planQualityCacheBodyOpts(sj, cachePath string, postCompact bool) *ptQCachePlan {
	now := e.now
	prev := ptQReadQualityCache(cachePath)
	cp, _ := pyObjGet(prev, "_quality_checkpoint")
	var checkpoint any
	if ptQTruthy(cp) {
		checkpoint = cp
	}
	qd, reason := e.parseJSONLForQualityRaw(sj, checkpoint)
	var parsedCompactions int64
	if qd == nil {
		count, ok1 := ptQIntOrZero(ptQGet(prev, "compactions", int64(0)))
		bumpedAt, ok2 := ptQFloatOrZero(ptQGet(prev, "_compact_bumped_at", int64(0)))
		if !ok1 || !ok2 {
			count, bumpedAt = 0, 0
		}
		count = max(0, count)
		if postCompact && ptQEpoch(now)-bumpedAt > ptQCompactBumpWindowS {
			count++
		}
		if reason == "" {
			reason = "unreadable"
		}
		lms, has := pyObjGet(prev, "last_measured_score")
		if !has {
			lms = ptQGet(prev, "score", int64(100))
		}
		qd = &ptQualityData{Compactions: count, Unmeasured: true, LastMeasuredScore: lms,
			HasLastMeasuredScore: true, ParseReason: &reason}
	} else {
		parsedCompactions = qd.Compactions
		bump := postCompact && !e.recentCompactBoundary(sj)
		qd.Compactions = e.settledCompactions(qd.Compactions, prev, bump)
	}
	sessionID := strings.Replace(pyStem(cachePath), "quality-cache-", "", 1)
	result := e.computeQualityScoreRaw(qd, sessionID)

	set := func(k string, v any) { result = pyObjSet(result, k, v) }
	set("_quality_checkpoint", qd.QualityCheckpoint)
	if qd.ParseReason != nil {
		set("parse_reason", *qd.ParseReason)
	} else {
		set("parse_reason", nil)
	}
	measured, _ := pyObjGet(result, "measured")
	if measured == true {
		score, _ := pyObjGet(result, "score")
		set("last_measured_score", score)
	} else {
		set("last_measured_score", qd.LastMeasuredScore)
	}
	for _, k := range ptQCarryKeys {
		if v, inPrev := pyObjGet(prev, k); inPrev {
			if _, inRes := pyObjGet(result, k); !inRes {
				set(k, v)
			}
		}
	}
	set("total_messages", int64(len(qd.Messages)))
	set("decisions_found", int64(len(qd.Decisions)))
	bumped := false
	if postCompact {
		// post_compact and result["compactions"] > max(int(parsed or 0), _prev_compactions)
		prevCompactions, ok := ptQIntOrZero(ptQGet(prev, "compactions", int64(0)))
		if !ok {
			prevCompactions = 0
		}
		if pyGT(ptQMustNum(ptQGet(result, "compactions", nil)), pyI(max(parsedCompactions, prevCompactions))) {
			set("_compact_bumped_at", ptQEpoch(now))
			bumped = true
		}
	}
	if v := ptQGet(prev, "_compact_bumped_at", nil); !bumped && ptQTruthy(v) {
		set("_compact_bumped_at", v)
	}
	var turns int64
	for _, m := range qd.Messages {
		if m.Role == "user" {
			turns++
		}
	}
	set("turns", turns)
	set("timestamp", ptQUTCISO(now))
	set("session_file", ptQPathName(sj))
	if qd.Model != nil {
		set("model", *qd.Model)
	} else {
		set("model", nil)
	}
	set("topic", nil)
	breakdown, _ := ptQGet(result, "breakdown", pyObj{}).(pyObj)
	cfd, _ := ptQGet(breakdown, "context_fill_degradation", pyObj{}).(pyObj)
	set("degradation_band", ptQGet(cfd, "band", ""))
	set("fill_pct", ptQGet(cfd, "fill_pct", int64(0)))
	mcw := ptQGet(cfd, "model_context_window", nil)
	if !ptQTruthy(mcw) {
		w, _ := e.detectContextWindow()
		mcw = w
	}
	set("model_context_window", mcw)
	src := ptQGet(cfd, "model_context_window_source", nil)
	if !ptQTruthy(src) {
		_, s := e.detectContextWindow()
		src = s
	}
	set("model_context_window_source", src)
	set("context_window_contradicted", ptQTruthy(ptQGet(cfd, "window_contradicted", nil)))
	if !ptQScoresComparable(prev, result) {
		result = ptQPyObjDel(result, "_nudge_previous_score")
	}
	tel := e.statusTelemetryRaw(sj, ptQGet(prev, "_status_telemetry", nil))
	set("_status_telemetry", tel)
	set("session_start_ts", ptQGet(tel, "started", nil))
	set("active_agents", ptQGet(tel, "agents", []any{}))
	total := ptQMustNum(ptQGet(tel, "total_input", int64(0)))
	if total.truthy() {
		set("cache_hit_rate", pyRoundN(pyDivN(ptQMustNum(ptQGet(tel, "cache_read", int64(0))), total), 3).value())
	} else {
		set("cache_hit_rate", int64(0))
	}
	return &ptQCachePlan{cachePath: cachePath, markerPath: e.throttleMarkerFor(cachePath),
		leasePath: strings.TrimSuffix(cachePath, filepath.Ext(cachePath)) + ".qlease", filepath: sj,
		sessionID: sessionID, prev: prev, qd: qd, result: result}
}

// ptQPyObjDel is d.pop(key, None).
func ptQPyObjDel(o pyObj, key string) pyObj {
	for i, kv := range o {
		if kv.k == key {
			return append(append(pyObj(nil), o[:i]...), o[i+1:]...)
		}
	}
	return o
}

// lock is _acquire_quality_lock(cache_path, acquire_timeout) for a refresh
// (the cache exists): the lease, or nil with Python's stderr breadcrumb.
func (p *ptQCachePlan) lock(e *ptQEnv, remaining func() float64, stderr func(string)) *ptLease {
	timeout := 0.15
	if raw, set := e.env("TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT"); set && pyStrip(raw) != "" {
		f, valid, sure := pyParseFloatStr(pyStrip(raw))
		if !sure || !valid {
			ptQFail("TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT that float() refuses (Python warns on stderr)")
		}
		timeout = f
	}
	l := newPtLease(p.leasePath, max(0, timeout), true)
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
	stderr("[Token Optimizer] quality-cache: lease busy, served stale score for session ..." + b.String() + "\n")
	return nil
}

// writeQualityCache is _write_quality_cache(cache_path, result).
func ptQWriteQualityCache(cacheDir, cachePath, markerPath string, result pyObj) bool {
	if err := os.MkdirAll(cacheDir, 0o777); err != nil {
		return false
	}
	f, err := os.CreateTemp(cacheDir, "tmp*.json")
	if err != nil {
		return false
	}
	tmp := f.Name()
	_, werr := f.WriteString(pyDumps(result, true, false))
	if cerr := f.Close(); werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	ptQTouch(markerPath)
	return true
}

// ptQTouch is Path.touch() (errors ignored, as the caller does).
func ptQTouch(p string) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_ = f.Close()
	now := time.Now()
	_ = os.Chtimes(p, now, now)
}
