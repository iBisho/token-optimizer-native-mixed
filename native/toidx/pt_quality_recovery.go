package main

// pt_quality_recovery.go: the compaction-recovery panel of the quality score
// (slice B1, posttool-spec.md section 13), ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py:
// _session_recovery_db_events (985-1026, a read-only trends.db query),
// _assess_compaction_recovery (1029-1102), _recovery_panel_detail
// (1105-1132) and _recovery_boundary_eval (345-385), plus
// trends._extract_session_uuid, cache_policy._keepwarm_iso_to_epoch and
// quality_continuity.continuity.
//
// The boundary dicts (quality_data["compaction_events"]) are pyObj values
// built by the transcript parser (slice B2). _assess_compaction_recovery
// writes into them, as Python does (db_restore_deltas, restore_db, db_loops,
// restore_evidence, status, score, flags), so the caller's ptQualityData sees
// the same dicts Python's quality_data holds afterwards.

import (
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---- timestamps ----------------------------------------------------------------------

const (
	ptQISOOK = iota
	ptQISOInvalid
	ptQISOUnsure
)

func ptQDigits(s string, i, n int) (int, bool) {
	if i+n > len(s) {
		return 0, false
	}
	v := 0
	for k := i; k < i+n; k++ {
		c := s[k]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// isoEpoch is datetime.fromisoformat(s).timestamp() under CPython 3.11+ for
// "YYYY-MM-DD[T ]HH:MM:SS[.f{1,6}][Z|+HH:MM|-HH:MM]" (Z only when allowZ):
// ptQISOInvalid where Python certainly raises ValueError, ptQISOUnsure for
// every other shape. A naive value is local time; it is converted with Go's
// zone (the same Windows rules the C runtime uses) only when TZ is unset,
// the year is within a year of now and no offset change lies within a day.
func (e *ptQEnv) isoEpoch(s string, allowZ bool) (float64, int) {
	if len(s) < 19 || s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != ' ') || s[13] != ':' || s[16] != ':' {
		return 0, ptQISOUnsure
	}
	var f [6]int
	for k, pos := range []int{0, 5, 8, 11, 14, 17} {
		n := 2
		if k == 0 {
			n = 4
		}
		v, ok := ptQDigits(s, pos, n)
		if !ok {
			return 0, ptQISOUnsure
		}
		f[k] = v
	}
	y, mo, d, h, mi, sec := f[0], f[1], f[2], f[3], f[4], f[5]
	i := 19
	frac := 0
	if i < len(s) && s[i] == '.' {
		n := 0
		for i+1+n < len(s) && s[i+1+n] >= '0' && s[i+1+n] <= '9' {
			n++
		}
		if n < 1 || n > 6 {
			return 0, ptQISOUnsure
		}
		frac, _ = ptQDigits(s, i+1, n)
		for range 6 - n {
			frac *= 10
		}
		i += 1 + n
	}
	rest := s[i:]
	aware, off := true, 0
	switch {
	case rest == "":
		aware = false
	case rest == "Z" && allowZ:
	case len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':':
		hh, ok1 := ptQDigits(rest, 1, 2)
		mm, ok2 := ptQDigits(rest, 4, 2)
		if !ok1 || !ok2 || hh > 23 || mm > 59 {
			return 0, ptQISOUnsure
		}
		off = hh*3600 + mm*60
		if rest[0] == '-' {
			off = -off
		}
	default:
		return 0, ptQISOUnsure
	}
	if h > 23 || mi > 59 || sec > 59 {
		return 0, ptQISOUnsure
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || d > 31 {
		return 0, ptQISOInvalid
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if wall.Day() != d {
		return 0, ptQISOInvalid // e.g. Feb 30: "day is out of range for month"
	}
	if aware {
		us := wall.Unix()*1_000_000 + int64(frac) - int64(off)*1_000_000
		if us >= pyExactInt || us <= -pyExactInt {
			return 0, ptQISOUnsure
		}
		return float64(us) / 1e6, ptQISOOK
	}
	if _, set := e.env("TZ"); set {
		return 0, ptQISOUnsure
	}
	if ny := e.now.Year(); y < ny-1 || y > ny+1 {
		return 0, ptQISOUnsure
	}
	t := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.Local)
	if t.Year() != y || int(t.Month()) != mo || t.Day() != d || t.Hour() != h || t.Minute() != mi || t.Second() != sec {
		return 0, ptQISOUnsure // a wall time skipped by a DST change
	}
	_, o0 := t.Zone()
	_, o1 := t.Add(-26 * time.Hour).Zone()
	_, o2 := t.Add(26 * time.Hour).Zone()
	if o0 != o1 || o0 != o2 {
		return 0, ptQISOUnsure
	}
	// datetime.timestamp() of a naive value: (seconds - EPOCH) + us / 1e6.
	return float64(float64(t.Unix()) + float64(frac)/1e6), ptQISOOK
}

// ---- trends.db --------------------------------------------------------------------------

var (
	ptQUUIDRe    = mustPy(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, reI)
	ptQRolloutRe = mustPy(`([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$`, reI)
)

// ptExtractSessionUUID is trends._extract_session_uuid(sid)[0] ("" for None).
func ptExtractSessionUUID(sid string) string {
	switch sid {
	case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		return ""
	}
	if strings.HasPrefix(sid, "rollout-") {
		if m := pySearch(ptQRolloutRe, sid); m != nil {
			g, _ := ptQGroup(m, 1)
			return g
		}
	}
	if pyMatch(ptQUUIDRe, sid) != nil {
		return sid
	}
	return ""
}

const ptQRecoverySQL = "SELECT timestamp, kind FROM (" +
	"  SELECT timestamp, event_type AS kind FROM savings_events" +
	"   WHERE session_uuid = ? AND event_type IN" +
	"     ('checkpoint_restore','loop_detection','tool_archive_reexpand')" +
	"  UNION ALL" +
	"  SELECT timestamp, feature AS kind FROM compression_events" +
	"   WHERE session_uuid = ? AND feature IN" +
	"     ('checkpoint_restore','loop_detection','tool_archive_reexpand')" +
	") ORDER BY timestamp DESC LIMIT 2000"

type ptQDBEvent struct {
	kind string
	ts   pyNum
}

// sessionRecoveryDBEvents is _session_recovery_db_events(sid, since).
// Python returns [] on any exception; this port returns [] only where that
// exception is certain (missing table or column, a text value that is not
// UTF-8) and hands off on any other database error.
func (e *ptQEnv) sessionRecoveryDBEvents(sid string, since *pyNum) []ptQDBEvent {
	uuid := ptExtractSessionUUID(sid)
	if uuid == "" {
		return nil
	}
	path, ok := e.trendsDB()
	if !ok {
		ptQFail("TRENDS_DB not resolved")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil // TRENDS_DB.exists() is False
	}
	if !st.Mode().IsRegular() || strings.ContainsAny(path, "?#%") || strings.HasPrefix(path, `\\`) {
		ptQFail("trends.db path this port does not open like a sqlite URI")
	}
	db, ok := pyConnectRO(path, 5*time.Second)
	if !ok {
		ptQFail("trends.db did not open read-only")
	}
	defer db.close()
	rows, err := db.query(ptQRecoverySQL, uuid, uuid)
	if err != nil {
		var pe *pyDBError
		if errors.As(err, &pe) && (strings.Contains(pe.msg, "no such table") || strings.Contains(pe.msg, "no such column")) {
			return nil
		}
		ptQFail("trends.db query failed")
	}
	for _, row := range rows {
		for _, v := range row {
			if s, isStr := v.(string); isStr && !utf8.ValidString(s) {
				return nil // fetchall() raises: "Could not decode to UTF-8 column"
			}
		}
	}
	var out []ptQDBEvent
	for _, row := range rows {
		var epoch float64
		switch ts := row[0].(type) {
		case nil:
			continue // _keepwarm_iso_to_epoch(None) and fromisoformat("None") both fail
		case string:
			if ts == "" {
				continue
			}
			v, st := e.isoEpoch(strings.ReplaceAll(ts, "Z", "+00:00"), false)
			if st == ptQISOInvalid {
				v, st = e.isoEpoch(ts, true)
				if st == ptQISOInvalid {
					continue
				}
			}
			if st == ptQISOUnsure {
				ptQFail("trends.db timestamp shape")
			}
			epoch = v
		default:
			ptQFail("non-text trends.db timestamp")
		}
		if since != nil && pyLT(pyFl(epoch), pySubN(*since, pyI(900))) {
			continue
		}
		kind, _ := row[1].(string) // only the two kinds below are read
		out = append(out, ptQDBEvent{kind: kind, ts: pyFl(epoch)})
	}
	return out
}

// ---- recovery panel ----------------------------------------------------------------------

type ptQRecovery struct {
	status   any // None or str
	score    any // always None (shadow-only thresholds)
	evidence []any
	coverage pyObj
}

// ptQGet is d.get(key, def) on a boundary dict.
func ptQGet(o pyObj, key string, def any) any {
	if v, ok := pyObjGet(o, key); ok {
		return v
	}
	return def
}

// ptQMust is d[key] (a KeyError crashes the scorer: hand off).
func ptQMust(o pyObj, key string) any {
	v, ok := pyObjGet(o, key)
	if !ok {
		ptQFail("KeyError in a recovery dict")
	}
	return v
}

// ptQIntOf is int(v) for a truthy value of a boundary dict.
func ptQIntOf(v any) int64 {
	switch x := v.(type) {
	case string:
		n, valid, sure := pyIntStr(x)
		if !valid || !sure {
			ptQFail("int() of a str in a recovery dict")
		}
		return n
	}
	n := ptQMustNum(v)
	if n.isF {
		if math.IsInf(n.f, 0) || math.IsNaN(n.f) {
			ptQFail("int() of a non-finite float")
		}
		return pyTruncInt(n.f)
	}
	return n.i
}

// ptQDict is isinstance(v, dict) for a nested boundary value.
func ptQDict(v any) (pyObj, bool) {
	switch x := v.(type) {
	case pyObj:
		return x, true
	case map[string]any:
		ptQFail("unordered dict in a recovery value")
	}
	return nil, false
}

// ptRecoveryBoundaryEval is _recovery_boundary_eval(boundary).
func ptRecoveryBoundaryEval(b pyObj) (string, any, []any) {
	pre, preOK := ptQDict(ptQGet(b, "pre", nil))
	post, postOK := ptQDict(ptQGet(b, "post", nil))
	if !ptQTruthy(ptQGet(b, "eligible", nil)) || !preOK || !postOK {
		return "unmeasurable", nil, []any{}
	}
	num := func(o pyObj, k string) pyNum { return ptQMustNum(ptQMust(o, k)) }
	flags := []any{}
	postRAE := num(post, "repeat_after_error")
	if pyGE(postRAE, pyI(2)) {
		flags = append(flags, "repeated_failed_action")
	}
	postRUE, preRUE := num(post, "rereads_unchanged"), num(pre, "rereads_unchanged")
	if pyGE(postRUE, pyI(3)) && pyGT(postRUE, preRUE) {
		flags = append(flags, "unchanged_artifact_rereads")
	}
	postCalls := ptQMust(post, "calls")
	if ptQTruthy(postCalls) && ptQTruthy(ptQMust(pre, "calls")) {
		preErrors := pySubN(num(pre, "errors"), ptQMustNum(ptQGet(pre, "test_errors_with_edits", int64(0))))
		postErrors := pySubN(num(post, "errors"), ptQMustNum(ptQGet(post, "test_errors_with_edits", int64(0))))
		errDelta := pySubN(pyDivN(postErrors, ptQMustNum(postCalls)), pyDivN(preErrors, num(pre, "calls")))
		if pyGE(postErrors, pyI(3)) && pyGE(errDelta, pyFl(0.10)) {
			flags = append(flags, "error_rate_increase")
		}
	}
	var dbLoops int64
	if v := ptQGet(b, "db_loops", nil); ptQTruthy(v) {
		dbLoops = ptQIntOf(v)
	}
	loops := pyAddN(num(post, "loop_notices"), pyI(dbLoops))
	if pyGE(loops, pyI(1)) {
		flags = append(flags, "loop_events")
	}
	re, _ := ptQGet(b, "restore_evidence", nil).(string)
	restoreGap := re == "none" && ptQTruthy(ptQGet(b, "capture_notice", nil))
	if restoreGap {
		flags = append(flags, "restore_not_delivered")
	}
	status := "no_concerning_signal_observed"
	if len(flags) > 0 {
		status = "needs_attention"
	}
	score := pyI(100)
	score = pySubN(score, pyMinN(pyI(36), pyMulN(postRAE, pyI(12))))
	score = pySubN(score, pyMinN(pyI(20), pyMulN(pyMaxN(pyI(0), pySubN(postRUE, preRUE)), pyI(4))))
	score = pySubN(score, pyMinN(pyI(24), pyMulN(pyMaxN(pyI(0), pySubN(num(post, "errors"), num(pre, "errors"))), pyI(8))))
	score = pySubN(score, pyMinN(pyI(30), pyMulN(loops, pyI(15))))
	if restoreGap {
		score = pySubN(score, pyI(15))
	}
	return status, max(int64(0), pyRound0(score)), flags
}

// assessCompactionRecovery is _assess_compaction_recovery(quality_data,
// session_id). It writes into qd.CompactionEvents like Python does.
func (e *ptQEnv) assessCompactionRecovery(qd *ptQualityData, sessionID string) ptQRecovery {
	coverage := pyObj{
		{"errors", true}, {"rereads", true}, {"repeats", true},
		{"loops_transcript", true}, {"loops_db", false}, {"restore_db", false},
		{"corrections", false}, {"state_sections", "not_applicable_v1"},
	}
	if qd.Compactions <= 0 {
		return ptQRecovery{status: nil, evidence: []any{}, coverage: coverage}
	}
	events := qd.CompactionEvents
	if len(events) == 0 {
		return ptQRecovery{status: "observing", evidence: []any{}, coverage: coverage}
	}
	set := func(i int, k string, v any) { events[i] = pyObjSet(events[i], k, v) }
	tsEpoch := func(i int) *pyNum {
		v := ptQGet(events[i], "ts_epoch", nil)
		if v == nil {
			return nil
		}
		n := ptQMustNum(v)
		return &n
	}

	var since *pyNum
	for i := range events {
		if n := tsEpoch(i); n != nil && (since == nil || pyLT(*n, *since)) {
			since = n
		}
	}
	var dbEvents []ptQDBEvent
	if sessionID != "" {
		dbEvents = e.sessionRecoveryDBEvents(sessionID, since)
	}
	if len(dbEvents) > 0 {
		coverage = pyObjSet(coverage, "loops_db", true)
		coverage = pyObjSet(coverage, "restore_db", true)
	}
	var loops []ptQDBEvent
	for _, ev := range dbEvents {
		if ev.kind == "loop_detection" {
			loops = append(loops, ev)
		}
	}
	// Each restore event belongs to the nearest boundary within -120/+300s.
	for _, ev := range dbEvents {
		if ev.kind != "checkpoint_restore" {
			continue
		}
		best := -1
		var bestD pyNum
		for i := range events {
			bt := tsEpoch(i)
			if bt == nil {
				continue
			}
			d := pySubN(ev.ts, *bt)
			if pyLE(pyI(-120), d) && pyLE(d, pyI(300)) && (best < 0 || pyLT(pyAbsN(d), pyAbsN(bestD))) {
				best, bestD = i, d
			}
		}
		if best >= 0 {
			deltas, has := pyObjGet(events[best], "db_restore_deltas")
			if !has {
				deltas = []any{}
			}
			list, isList := deltas.([]any)
			if !isList {
				ptQFail("db_restore_deltas is not a list")
			}
			set(best, "db_restore_deltas", append(list, pyRoundN(bestD, 1).value()))
			set(best, "restore_db", true)
		}
	}
	for i := range events {
		start := tsEpoch(i)
		var end *pyNum
		if v := ptQGet(events[i], "end_epoch", nil); v != nil {
			n := ptQMustNum(v)
			end = &n
		}
		var dbLoops int64
		if start != nil && end != nil {
			for _, l := range loops {
				if pyLE(*start, l.ts) && pyLE(l.ts, *end) {
					dbLoops++
				}
			}
		}
		set(i, "db_loops", dbLoops)
		rt := ptQTruthy(ptQGet(events[i], "restore_transcript", nil))
		rd := ptQTruthy(ptQGet(events[i], "restore_db", nil))
		re := "none"
		switch {
		case rt && rd:
			re = "both"
		case rt:
			re = "transcript"
		case rd:
			re = "db"
		}
		set(i, "restore_evidence", re)
		status, score, flags := ptRecoveryBoundaryEval(events[i])
		set(i, "status", status)
		set(i, "score", score)
		set(i, "flags", flags)
	}
	// The latest boundary with an unfinished window is still being observed.
	last := len(events) - 1
	if st, _ := ptQGet(events[last], "status", nil).(string); st == "unmeasurable" &&
		ptQTruthy(ptQGet(events[last], "window_data", true)) {
		var psc int64
		if v := ptQGet(events[last], "post_seg_calls", nil); ptQTruthy(v) {
			psc = ptQIntOf(v)
		}
		if psc < 10 {
			set(last, "status", "observing")
			set(last, "score", nil)
		}
	}
	evidence := []any{}
	for _, b := range events[pySliceTailStart(len(events), 40):] {
		c := make(pyObj, 0, len(b))
		for _, kv := range b {
			if kv.k != "pre_tail" && kv.k != "post_calls" {
				c = append(c, kv)
			}
		}
		evidence = append(evidence, c)
	}
	return ptQRecovery{status: "observing", evidence: evidence, coverage: coverage}
}

// ptRecoveryPanelDetail is _recovery_panel_detail(compactions, recovery).
func ptRecoveryPanelDetail(compactions int64, rec ptQRecovery) string {
	if compactions <= 0 {
		return "No compactions"
	}
	status := "unknown"
	if s, ok := rec.status.(string); ok && s != "" {
		status = s
	}
	latest := pyObj{}
	if len(rec.evidence) > 0 {
		l, ok := ptQDict(rec.evidence[len(rec.evidence)-1])
		if !ok {
			ptQFail("evidence entry is not a dict")
		}
		latest = l
	}
	post := pyObj{}
	if v := ptQGet(latest, "post", nil); ptQTruthy(v) {
		p, ok := ptQDict(v)
		if !ok {
			ptQFail(".get on a non-dict post window")
		}
		post = p
	}
	label := "restore unknown"
	switch r := ptQGet(latest, "restore_evidence", "none").(type) {
	case string:
		switch r {
		case "transcript", "both":
			label = "restore delivered"
		case "db":
			label = "restore recorded"
		case "none":
			label = "no restore observed"
		}
	case []any, pyObj, map[string]any:
		ptQFail("unhashable restore_evidence")
	}
	parts := []string{strconv.FormatInt(compactions, 10) + " compaction(s)", label}
	if ptQTruthy(ptQGet(post, "calls", nil)) {
		parts = append(parts, ptQStr(ptQMust(post, "calls"))+" calls observed",
			ptQStr(ptQMust(post, "errors"))+" tool error(s)")
		if ptQTruthy(ptQGet(post, "repeat_after_error", nil)) {
			parts = append(parts, "repeated failed action")
		} else {
			parts = append(parts, "no repeated failed action")
		}
	}
	switch status {
	case "no_concerning_signal_observed":
		status = "no concerning signal observed"
	case "needs_attention":
		status = "needs attention"
	}
	return strings.Join(append(parts, status), "; ")
}

// ---- continuity (quality_continuity.py) ------------------------------------------------------

// ptContinuity is quality_continuity.continuity(count, events): the
// multiplier FLOOR + (1 - FLOOR) * RHO ** effective and effective.
func ptContinuity(count int64, events []any) (float64, float64) {
	if count < 0 {
		count = 0
	}
	var dicts []pyObj
	for _, ev := range events {
		if d, ok := ptQDict(ev); ok {
			dicts = append(dicts, d)
		}
	}
	if int64(len(dicts)) > count {
		dicts = dicts[:count]
	}
	effective := pyFl(pyI(count - int64(len(dicts))).float())
	for _, ev := range dicts {
		size := pyFl(1.0)
		pre, preNum := ptQNumOf(ptQGet(ev, "pre_tokens", nil))
		post, postNum := ptQNumOf(ptQGet(ev, "post_tokens", nil))
		if preNum && postNum {
			size = pyMaxN(pyFl(.25), pyMinN(pyFl(1.), pyDivN(pySubN(pre, post), pyFl(150000.))))
		}
		re, _ := ptQGet(ev, "restore_evidence", nil).(string)
		restored := re == "both" || re == "transcript" || re == "db"
		status, _ := ptQGet(ev, "status", nil).(string)
		var evidence float64
		switch {
		case status == "needs_attention" || (ptQTruthy(ptQGet(ev, "capture_notice", nil)) && re == "none"):
			evidence = 1.5
		case status == "no_concerning_signal_observed":
			evidence = .75
			if restored {
				evidence = .5
			}
		default:
			evidence = 1.
			if restored {
				evidence = .75
			}
		}
		effective = pyAddN(effective, pyMulN(size, pyFl(evidence)))
	}
	if effective.f > 6000 {
		ptQFail("continuity exponent beyond the normal float range")
	}
	floor, rho := 0.45, 0.90
	mult := pyAddN(pyFl(floor), pyMulN(pySubN(pyI(1), pyFl(floor)), pyFl(ptPyPow(rho, effective.f))))
	return mult.f, effective.f
}
