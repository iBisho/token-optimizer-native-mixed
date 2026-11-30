package main

import (
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func ptQScore(t *testing.T, e *ptQEnv, qd *ptQualityData, sid string) pyObj {
	t.Helper()
	res, ok := e.computeQualityScore(qd, sid)
	if !ok {
		t.Fatal("computeQualityScore handed off")
	}
	return res
}

// ptQAt walks nested dicts: ptQAt(res, "breakdown", "context_fill_degradation", "fill_pct").
func ptQAt(t *testing.T, o pyObj, keys ...string) any {
	t.Helper()
	var cur any = o
	for _, k := range keys {
		d, ok := cur.(pyObj)
		if !ok {
			t.Fatalf("%v: not a dict at %q", keys, k)
		}
		v, has := pyObjGet(d, k)
		if !has {
			t.Fatalf("%v: no key %q", keys, k)
		}
		cur = v
	}
	return cur
}

func ptQF(t *testing.T, v any) float64 {
	t.Helper()
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	}
	t.Fatalf("not a number: %#v", v)
	return 0
}

func ptQStrPtr(s string) *string { return &s }
func ptQI64Ptr(i int64) *int64   { return &i }

// ---- full results (expected floats from CPython 3.15 arithmetic) --------------------

const ptQCoverage = `{"errors": true, "rereads": true, "repeats": true, "loops_transcript": true, "loops_db": false, "restore_db": false, "corrections": false, "state_sections": "not_applicable_v1"}`

const ptQDefaultSource = "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"

// tests/test_quality_v3_continuity.py::test_empty_window_uses_same_scorer.
func TestPtQualityFullEmptyTenCompactions(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	res := ptQScore(t, e, &ptQualityData{Compactions: 10}, "")
	want := `{"score": 64.2, "measured": true, "continuity": 0.6417731420550001, "base_score": 100.0, ` +
		`"effective_compactions": 10.0, "base_source": "assumed-empty", "grade": "C", "score_version": 3, ` +
		`"resource_health": 64.2, "resource_health_grade": "C", "session_efficiency": 92.0, "session_efficiency_grade": "S", ` +
		`"compactions": 10, "recovery_status": "observing", "recovery_score": null, "recovery_evidence": [], ` +
		`"recovery_coverage": ` + ptQCoverage + `, ` +
		`"top_drag": {"key": "compactions", "label": "compaction continuity prior", "points": 35.8}, ` +
		`"signals": {"context_fill_degradation": 100, "stale_reads": 100, "bloated_results": 100, "duplicates": 100, ` +
		`"decision_density": 80, "agent_efficiency": 80, "absolute_waste_tokens": 100}, ` +
		`"breakdown": {"context_fill_degradation": {"score": 100, "fill_pct": 0.0, "model_fill_pct": 0.0, ` +
		`"compact_window": 967000, "compact_window_source": "default (~967K for 1M-native models)", ` +
		`"compact_window_reduced": false, "quality_estimate": 98, "quality_curve": "anthropic-default", "model": "unknown", ` +
		`"model_context_window": 1000000, "model_context_window_source": "` + ptQDefaultSource + `", ` +
		`"window_contradicted": false, "window_inferred_from_tokens": false, "host_disagreement": null, ` +
		`"fill_source": "char-estimate", "band": "PEAK ZONE", "detail": "0% fill, peak zone (anthropic-default)"}, ` +
		`"stale_reads": {"score": 100, "count": 0, "total_reads": 0, "window_reads": 0, "window_stale": 0, ` +
		`"estimated_waste_tokens": 0, "detail": "No stale reads"}, ` +
		`"bloated_results": {"score": 100, "count": 0, "total_results": 0, "window_results": 0, "window_bloated": 0, ` +
		`"estimated_waste_tokens": 0, "detail": "No bloated results"}, ` +
		`"duplicates": {"score": 100, "count": 0, "estimated_waste_tokens": 0, "detail": "No duplicates"}, ` +
		`"compactions": {"count": 10, "weighted": true, "detail": "10 compaction(s)"}, ` +
		`"compaction_recovery": {"status": "observing", "score": null, "detail": "10 compaction(s); no restore observed; observing"}, ` +
		`"decision_density": {"score": 80, "substantive_messages": 0, "total_messages": 0, "window_messages": 0, ` +
		`"ratio": 0, "detail": "No messages"}, ` +
		`"agent_efficiency": {"score": 80, "dispatch_count": 0, "window_dispatches": 0, "detail": "No agents used"}, ` +
		`"absolute_waste_tokens": {"score": 100, "total_waste_tokens": 0, "waste_fraction": 0.0, "detail": "No measurable waste"}, ` +
		`"snr": {"score": 50, "signal_chars": 0, "noise_chars": 0, "ratio": 0, "detail": "No data"}, ` +
		`"reread_loops": {"count": 0, "excess_reads": 0, "paths": [], "estimated_waste_tokens": 0, "detail": "No re-reading loops"}, ` +
		`"total_estimated_waste_tokens": 0}, ` +
		`"fill_warning": null, "tool_call_warning": null, "regime_change": null, "tool_calls": 0, ` +
		`"fill_denominator": 1000000, "compact_window": 967000, "compact_window_source": "default (~967K for 1M-native models)", ` +
		`"compact_window_reduced": false, "model_fill_pct": 0.0}`
	if got := pyDumps(res, true, false); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// Every detector, a 200K plain 4.6 model at 75% fill, a tool-call threshold
// override.
func TestPtQualityFullDetectors(t *testing.T) {
	e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_TOOL_CALL_WARN": "25"})
	qd := &ptQualityData{
		Messages: []ptQMessage{{0, "user", 400, true}, {4, "assistant", 50, false}, {7, "assistant", 30, false},
			{17, "user", 100, true}, {20, "assistant", 900, true}},
		Reads:           []ptQFileOp{{1, "a.py", ""}, {3, "a.py", ""}, {5, "a.py", ""}},
		Writes:          []ptQFileOp{{2, "a.py", ""}},
		ToolResults:     []ptQToolResult{{6, "t1", 8000}, {8, "t2", 100}},
		SystemReminders: []ptQReminder{{9, "h1", 400}, {10, "h1", 400}, {11, "h2", 120}},
		AgentDispatches: []ptQDispatch{{12, 1000, 500}},
		ToolCalls:       30,
		ContextTokens:   ptQNumPtr(pyI(150_000)),
		Model:           ptQStrPtr("claude-sonnet-4-6"),
	}
	qd.ModelContextWindow = e.contextWindowForModelStr(qd.Model)
	res := ptQScore(t, e, qd, "")
	want := `{"score": 29.6, "measured": true, "continuity": 1.0, "base_score": 29.6, "effective_compactions": 0.0, ` +
		`"base_source": "transcript-tokens", "grade": "F", "score_version": 3, "resource_health": 29.6, ` +
		`"resource_health_grade": "F", "session_efficiency": 36.0, "session_efficiency_grade": "F", "compactions": 0, ` +
		`"recovery_status": null, "recovery_score": null, "recovery_evidence": [], "recovery_coverage": ` + ptQCoverage + `, ` +
		`"top_drag": {"key": "context_fill", "label": "75% context fill", "points": 61.7}, ` +
		`"signals": {"context_fill_degradation": 13.6, "stale_reads": 33.3, "bloated_results": 0, "duplicates": 90, ` +
		`"decision_density": 80, "agent_efficiency": 50.0, "absolute_waste_tokens": 69.5}, ` +
		`"breakdown": {"context_fill_degradation": {"score": 13.6, "fill_pct": 75.0, "model_fill_pct": 75.0, ` +
		`"compact_window": 200000, "compact_window_source": "default (model window 200000)", "compact_window_reduced": false, ` +
		`"quality_estimate": 79, "quality_curve": "anthropic-default", "model": "claude-sonnet-4-6", ` +
		`"model_context_window": 200000, "model_context_window_source": "session data", "window_contradicted": false, ` +
		`"window_inferred_from_tokens": false, "host_disagreement": null, "fill_source": "transcript-tokens", ` +
		`"band": "QUALITY DROPPING", "detail": "75% fill, quality dropping (anthropic-default)"}, ` +
		`"stale_reads": {"score": 33.3, "count": 2, "total_reads": 3, "window_reads": 3, "window_stale": 2, ` +
		`"estimated_waste_tokens": 4000, "detail": "2 stale file reads (3 in window)"}, ` +
		`"bloated_results": {"score": 0, "count": 1, "total_results": 2, "window_results": 2, "window_bloated": 1, ` +
		`"estimated_waste_tokens": 2000, "detail": "1 bloated results (2 in window)"}, ` +
		`"duplicates": {"score": 90, "count": 1, "estimated_waste_tokens": 100, "detail": "1 duplicate reminders"}, ` +
		`"compactions": {"count": 0, "weighted": true, "detail": "No compactions"}, ` +
		`"compaction_recovery": {"status": null, "score": null, "detail": "No compactions"}, ` +
		`"decision_density": {"score": 80, "substantive_messages": 3, "total_messages": 5, "window_messages": 5, ` +
		`"ratio": 0.6, "detail": "60% substantive (5 in window)"}, ` +
		`"agent_efficiency": {"score": 50.0, "dispatch_count": 1, "window_dispatches": 1, "detail": "1 agent dispatches (1 in window)"}, ` +
		`"absolute_waste_tokens": {"score": 69.5, "total_waste_tokens": 6100, "waste_fraction": 0.0305, ` +
		`"detail": "6100 waste tokens (3.0% of window)"}, ` +
		`"snr": {"score": 64.3, "signal_chars": 1400, "noise_chars": 1320, "ratio": 0.51, "detail": "51% signal"}, ` +
		`"reread_loops": {"count": 1, "excess_reads": 2, "paths": ["a.py"], "estimated_waste_tokens": 4000, ` +
		`"detail": "1 files re-read 3+ times"}, "total_estimated_waste_tokens": 6100}, ` +
		`"fill_warning": {"level": "WARNING", "fill_pct": 75.0, "message": "75% context fill, consider compacting"}, ` +
		`"tool_call_warning": {"level": "WARNING", "tool_calls": 30, "message": "25+ tool calls, consider fresh session"}, ` +
		`"regime_change": {"fill_pct": 75.0, "message": "System prompt erosion accelerating, middle content at highest risk"}, ` +
		`"tool_calls": 30, "fill_denominator": 200000, "compact_window": 200000, ` +
		`"compact_window_source": "default (model window 200000)", "compact_window_reduced": false, "model_fill_pct": 75.0}`
	if got := pyDumps(res, true, false); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func ptQWriteLiveFill(t *testing.T, e *ptQEnv, body string) {
	t.Helper()
	ptQWrite(t, filepath.Join(e.cacheDir, "live-fill.json"), body)
}

// quality_cache's unmeasured fallback with a fresh host reading
// (tests/test_quality_v3_continuity.py::test_unmeasured_cache_keeps_live_fill_warning).
func TestPtQualityFullUnmeasuredHostLive(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	sid := "bbbbbbbb-1111-2222-3333-444444444444"
	ptQWriteLiveFill(t, e, `{"session_id": "`+sid+`", "used_percentage": 95, "timestamp": `+
		strconv.FormatInt(e.now.UnixMilli(), 10)+`}`)
	reason := "unreadable"
	qd := &ptQualityData{Compactions: 3, Unmeasured: true, LastMeasuredScore: 67.7, HasLastMeasuredScore: true, ParseReason: &reason}
	res := ptQScore(t, e, qd, sid)
	want := `{"score": 67.7, "measured": false, "continuity": 0.8509500000000001, "base_score": 28.6, ` +
		`"effective_compactions": 3.0, "base_source": "host-live", "grade": "?", "score_version": 3, ` +
		`"resource_health": 67.7, "resource_health_grade": "?", "session_efficiency": 92.0, "session_efficiency_grade": "S", ` +
		`"compactions": 3, "recovery_status": "observing", "recovery_score": null, "recovery_evidence": [], ` +
		`"recovery_coverage": ` + ptQCoverage + `, ` +
		`"top_drag": {"key": "context_fill", "label": "95% context fill", "points": 71.4}, ` +
		`"signals": {"context_fill_degradation": 0, "stale_reads": 100, "bloated_results": 100, "duplicates": 100, ` +
		`"decision_density": 80, "agent_efficiency": 80, "absolute_waste_tokens": 100}, ` +
		`"breakdown": {"context_fill_degradation": {"score": 0, "fill_pct": 95.0, "model_fill_pct": 95.0, ` +
		`"compact_window": 967000, "compact_window_source": "default (~967K for 1M-native models)", ` +
		`"compact_window_reduced": false, "quality_estimate": 76, "quality_curve": "anthropic-default", "model": "unknown", ` +
		`"model_context_window": 1000000, "model_context_window_source": "` + ptQDefaultSource + `", ` +
		`"window_contradicted": false, "window_inferred_from_tokens": false, "host_disagreement": null, ` +
		`"fill_source": "host-live", "band": "SEVERE", "detail": "95% fill, severe (anthropic-default)"}, ` +
		`"stale_reads": {"score": 100, "count": 0, "total_reads": 0, "window_reads": 0, "window_stale": 0, ` +
		`"estimated_waste_tokens": 0, "detail": "No stale reads"}, ` +
		`"bloated_results": {"score": 100, "count": 0, "total_results": 0, "window_results": 0, "window_bloated": 0, ` +
		`"estimated_waste_tokens": 0, "detail": "No bloated results"}, ` +
		`"duplicates": {"score": 100, "count": 0, "estimated_waste_tokens": 0, "detail": "No duplicates"}, ` +
		`"compactions": {"count": 3, "weighted": true, "detail": "3 compaction(s)"}, ` +
		`"compaction_recovery": {"status": "observing", "score": null, "detail": "3 compaction(s); no restore observed; observing"}, ` +
		`"decision_density": {"score": 80, "substantive_messages": 0, "total_messages": 0, "window_messages": 0, ` +
		`"ratio": 0, "detail": "No messages"}, ` +
		`"agent_efficiency": {"score": 80, "dispatch_count": 0, "window_dispatches": 0, "detail": "No agents used"}, ` +
		`"absolute_waste_tokens": {"score": 100, "total_waste_tokens": 0, "waste_fraction": 0.0, "detail": "No measurable waste"}, ` +
		`"snr": {"score": 50, "signal_chars": 0, "noise_chars": 0, "ratio": 0, "detail": "No data"}, ` +
		`"reread_loops": {"count": 0, "excess_reads": 0, "paths": [], "estimated_waste_tokens": 0, "detail": "No re-reading loops"}, ` +
		`"total_estimated_waste_tokens": 0}, ` +
		`"fill_warning": {"level": "CRITICAL", "fill_pct": 95.0, "message": "85% context fill, compact now"}, ` +
		`"tool_call_warning": null, ` +
		`"regime_change": {"fill_pct": 95.0, "message": "System prompt erosion accelerating, middle content at highest risk"}, ` +
		`"tool_calls": 0, "fill_denominator": 1000000, "compact_window": 967000, ` +
		`"compact_window_source": "default (~967K for 1M-native models)", "compact_window_reduced": false, "model_fill_pct": 95.0}`
	if got := pyDumps(res, true, false); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestPtQualityUnmeasuredPreviousScore(t *testing.T) {
	// min(max(0, previous), 100 * multiplier): types follow the operands.
	for _, c := range []struct {
		raw  any
		has  bool
		want string
	}{
		{nil, false, `100.0`},  // float(100) of the .get default
		{nil, true, `100`},     // float(None) raises: the int 100
		{"abc", true, `100`},   // ValueError
		{"55.5", true, `55.5`}, // float("55.5")
		{true, true, `1.0`},    // float(True)
		{-5.0, true, `0`},      // max(0, -5.0) is the int 0
		{math.Inf(1), true, `100`},
	} {
		e := newPtQTestEnv(t, nil)
		qd := &ptQualityData{Unmeasured: true, LastMeasuredScore: c.raw, HasLastMeasuredScore: c.has}
		res := ptQScore(t, e, qd, "")
		if got := pyDumps(ptQAt(t, res, "score"), true, false); got != c.want {
			t.Errorf("last_measured_score %#v (has=%v): score %s, want %s", c.raw, c.has, got, c.want)
		}
		if g := ptQAt(t, res, "grade"); g != "?" {
			t.Errorf("grade %v", g)
		}
	}
}

// ---- tests/test_quality_fill_host_sanity.py -----------------------------------------

func ptQHostQD(tokens int64, compactions int64) *ptQualityData {
	return &ptQualityData{
		Messages:      []ptQMessage{{0, "user", 4000, true}, {1, "assistant", 8000, true}},
		ToolResults:   []ptQToolResult{{2, "t1", 3000}},
		Compactions:   compactions,
		ToolCalls:     1,
		ContextTokens: ptQNumPtr(pyI(tokens)),
		Model:         ptQStrPtr("claude-sonnet-4-6"),
	}
}

func ptQLive(e *ptQEnv, sid string, pct float64, ageS float64, tokens int64) string {
	ts := float64(e.now.UnixMilli()) - ageS*1000
	body := `{"used_percentage": ` + pyFloatStr(pct) + `, "session_id": "` + sid + `", "timestamp": ` + strconv.FormatInt(int64(ts), 10)
	if tokens > 0 {
		body += `, "context_tokens": ` + strconv.FormatInt(tokens, 10) + `, "context_window": 1000000`
	}
	return body + "}"
}

func TestPtQualityHostSanity(t *testing.T) {
	disable := map[string]string{"CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"}
	cases := []struct {
		name        string
		vars        map[string]string
		live        string // sid, pct, age, tokens encoded below
		sid         string
		liveSid     string
		pct, age    float64
		liveTokens  int64
		tokens      int64
		compactions int64
		check       func(t *testing.T, res pyObj)
	}{
		{name: "wrong denominator rescued", vars: disable, sid: "sess-anomaly-1", liveSid: "sess-anomaly-1", pct: 16, age: 45,
			tokens: 140_000, check: func(t *testing.T, res pyObj) {
				if s := ptQF(t, ptQAt(t, res, "score")); s < 80 {
					t.Errorf("score %v", s)
				}
				if f := ptQF(t, ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_pct")); f >= 25 {
					t.Errorf("fill %v", f)
				}
				hd := ptQAt(t, res, "breakdown", "context_fill_degradation", "host_disagreement")
				if got := pyDumps(hd, true, false); got != `{"host_pct": 16.0, "computed_pct": 70.0, "window": 200000, "window_source": "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"}` {
					t.Errorf("host_disagreement %s", got)
				}
				if s := ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_source"); s != "host-stale-override" {
					t.Errorf("fill_source %v", s)
				}
			}},
		{name: "agreement records nothing", sid: "sess-agree", liveSid: "sess-agree", pct: 15, age: 60, tokens: 140_000,
			check: func(t *testing.T, res pyObj) {
				if hd := ptQAt(t, res, "breakdown", "context_fill_degradation", "host_disagreement"); hd != nil {
					t.Errorf("host_disagreement %v", hd)
				}
			}},
		{name: "stale beyond 5 min", vars: disable, sid: "sess-stale", liveSid: "sess-stale", pct: 16, age: 3600, tokens: 140_000,
			check: func(t *testing.T, res pyObj) {
				if s := ptQF(t, ptQAt(t, res, "score")); s >= 80 {
					t.Errorf("score %v", s)
				}
			}},
		{name: "other session", vars: disable, sid: "sess-mine", liveSid: "somebody-elses-session", pct: 16, age: 30, tokens: 140_000,
			check: func(t *testing.T, res pyObj) {
				if s := ptQF(t, ptQAt(t, res, "score")); s >= 80 {
					t.Errorf("score %v", s)
				}
			}},
		{name: "fresh host authoritative", vars: disable, sid: "sess-live", liveSid: "sess-live", pct: 16, age: 2, tokens: 140_000,
			check: func(t *testing.T, res pyObj) {
				if got := pyDumps(ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_pct"), true, false); got != "16.0" {
					t.Errorf("fill_pct %s", got)
				}
				if s := ptQF(t, ptQAt(t, res, "score")); s < 80 {
					t.Errorf("score %v", s)
				}
			}},
		{name: "pre-compact reading", vars: disable, sid: "sess-post-compact", liveSid: "sess-post-compact", pct: 92, age: 60,
			liveTokens: 184_000, tokens: 20_000, compactions: 1, check: func(t *testing.T, res pyObj) {
				if s := ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_source"); s == "host-stale-override" {
					t.Error("other-moment reading overrode")
				}
				if f := ptQF(t, ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_pct")); math.Abs(f-10) > .5 {
					t.Errorf("fill %v", f)
				}
				if s := ptQF(t, ptQAt(t, res, "score")); s < 80 {
					t.Errorf("score %v", s)
				}
			}},
		{name: "denominator error with matching tokens", vars: disable, sid: "sess-denominator", liveSid: "sess-denominator", pct: 14,
			age: 45, liveTokens: 145_000, tokens: 140_000, check: func(t *testing.T, res pyObj) {
				if s := ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_source"); s != "host-stale-override" {
					t.Errorf("fill_source %v", s)
				}
				if s := ptQF(t, ptQAt(t, res, "score")); s < 80 {
					t.Errorf("score %v", s)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPtQTestEnv(t, c.vars)
			ptQWriteLiveFill(t, e, ptQLive(e, c.liveSid, c.pct, c.age, c.liveTokens))
			c.check(t, ptQScore(t, e, ptQHostQD(c.tokens, c.compactions), c.sid))
		})
	}
}

func TestPtQualityLiveFillShapes(t *testing.T) {
	now := func(e *ptQEnv) string { return strconv.FormatInt(e.now.UnixMilli(), 10) }
	for _, c := range []struct {
		body   func(e *ptQEnv) string
		source string // fill_source; "" = hand off
	}{
		{func(e *ptQEnv) string {
			return `{"used_percentage": "16.5", "session_id": "sess-xyz", "timestamp": ` + now(e) + `}`
		}, "host-live"},
		{func(e *ptQEnv) string {
			return `{"used_percentage": "x", "session_id": "sess-xyz", "timestamp": ` + now(e) + `}`
		}, "transcript-tokens"},
		{func(e *ptQEnv) string {
			return `{"used_percentage": NaN, "session_id": "sess-xyz", "timestamp": ` + now(e) + `}`
		}, "transcript-tokens"},
		{func(e *ptQEnv) string {
			return `{"used_percentage": 16, "session_id": "sess-xyz", "timestamp": "soon"}`
		}, "transcript-tokens"},
		{func(e *ptQEnv) string { return `{"used_percentage": 16, "session_id": "sess-xyz", "timestamp": null}` }, "transcript-tokens"},
		{func(e *ptQEnv) string { return `{"used_percentage": 16, "session_id": "sess-xyz"}` }, "transcript-tokens"}, // age = now - 0
		{func(e *ptQEnv) string { return `{"session_id": "sess-xyz", "timestamp": ` + now(e) + `}` }, "transcript-tokens"},
		{func(e *ptQEnv) string {
			return `{"used_percentage": 16, "session_id": "sess-xyz", "timestamp": ` + now(e)
		}, "transcript-tokens"},
		{func(e *ptQEnv) string { return `[1]` }, ""},
		{func(e *ptQEnv) string {
			return `{"used_percentage": 16, "session_id": ["x"], "timestamp": ` + now(e) + `}`
		}, ""},
		{func(e *ptQEnv) string {
			return `{"used_percentage": "1_6", "session_id": "sess-xyz", "timestamp": ` + now(e) + `}`
		}, ""},
	} {
		e := newPtQTestEnv(t, nil)
		body := c.body(e)
		ptQWriteLiveFill(t, e, body)
		res, ok := e.computeQualityScore(ptQHostQD(140_000, 0), "sess-xyz")
		if c.source == "" {
			if ok {
				t.Errorf("%s: resolved, want a hand-off", body)
			}
			continue
		}
		if !ok {
			t.Errorf("%s: handed off", body)
			continue
		}
		if s := ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_source"); s != c.source {
			t.Errorf("%s: fill_source %v, want %s", body, s, c.source)
		}
	}
	// No session id on either side: both sanitize to "unknown" and match.
	e := newPtQTestEnv(t, nil)
	ptQWriteLiveFill(t, e, `{"used_percentage": 16, "timestamp": `+now(e)+`}`)
	if s := ptQAt(t, ptQScore(t, e, ptQHostQD(140_000, 0), ""), "breakdown", "context_fill_degradation", "fill_source"); s != "host-live" {
		t.Errorf("unknown == unknown: fill_source %v", s)
	}
}

// ---- tests/test_quality_top_drag.py ------------------------------------------------------

func ptQDragQD(tokens int64) *ptQualityData {
	return &ptQualityData{
		Messages:           []ptQMessage{{0, "user", 4000, true}, {1, "assistant", 8000, true}},
		ToolResults:        []ptQToolResult{{2, "t1", 3000}},
		ToolCalls:          1,
		ContextTokens:      ptQNumPtr(pyI(tokens)),
		Model:              ptQStrPtr("claude-sonnet-4-6"),
		ModelContextWindow: ptQI64Ptr(1_000_000),
	}
}

func TestPtQualityTopDrag(t *testing.T) {
	vars := map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "1000000"}
	drag := func(t *testing.T, qd *ptQualityData, vars map[string]string) (pyObj, pyObj) {
		res := ptQScore(t, newPtQTestEnv(t, vars), qd, "")
		d, _ := ptQAt(t, res, "top_drag").(pyObj)
		return res, d
	}
	_, d := drag(t, ptQDragQD(800_000), vars)
	if ptQAt(t, d, "key") != "context_fill" || !strings.Contains(ptQAt(t, d, "label").(string), "80%") || ptQF(t, ptQAt(t, d, "points")) <= 40 {
		t.Errorf("fill drag: %s", pyDumps(d, true, false))
	}
	qd := ptQDragQD(20_000)
	qd.Compactions = 3
	res, d := drag(t, qd, vars)
	if ptQAt(t, d, "key") != "compactions" || ptQAt(t, res, "breakdown", "compactions", "weighted") != true {
		t.Errorf("compactions drag: %s", pyDumps(d, true, false))
	}
	// 160,000 characters of unreferenced tool output: 40,000 waste tokens.
	qd = ptQDragQD(20_000)
	qd.ToolResults = append(qd.ToolResults, ptQToolResult{3, "big", 160_000})
	_, d = drag(t, qd, vars)
	if ptQAt(t, d, "key") != "waste:bloated_results" || ptQAt(t, d, "label") != "bloated tool results" {
		t.Errorf("waste drag: %s", pyDumps(d, true, false))
	}
	qd = ptQDragQD(20_000)
	qd.Reads = []ptQFileOp{{5, "f", ""}}
	for i := int64(0); i < 25; i++ {
		qd.Writes = append(qd.Writes, ptQFileOp{1, "f", ""})
		qd.Reads = append(qd.Reads, ptQFileOp{5, "f", ""})
	}
	_, d = drag(t, qd, vars)
	if ptQAt(t, d, "label") != "stale file reads" {
		t.Errorf("stale drag: %s", pyDumps(d, true, false))
	}
	qd = ptQDragQD(20_000)
	for i := int64(0); i < 3; i++ {
		qd.SystemReminders = append(qd.SystemReminders, ptQReminder{3 + i, "same", 80_000})
	}
	_, d = drag(t, qd, vars)
	if ptQAt(t, d, "label") != "repeated system reminders" {
		t.Errorf("duplicates drag: %s", pyDumps(d, true, false))
	}
	res, d = drag(t, ptQDragQD(20_000), vars)
	if d != nil || ptQF(t, ptQAt(t, res, "score")) < 85 {
		t.Errorf("healthy: %s", pyDumps(res, true, false))
	}
	res, d = drag(t, ptQDragQD(100_000), vars)
	if d != nil || ptQF(t, ptQAt(t, res, "score")) < 90 {
		t.Errorf("10%% fill: drag %v", d)
	}
	if _, d = drag(t, ptQDragQD(300_000), vars); d == nil || ptQAt(t, d, "key") != "context_fill" {
		t.Errorf("30%% fill: drag %v", d)
	}
	qd = ptQDragQD(250_000)
	qd.Model, qd.ModelContextWindow = ptQStrPtr("claude-sonnet-4-5"), ptQI64Ptr(200_000)
	_, d = drag(t, qd, map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "200000"})
	if ptQAt(t, d, "key") != "context_window_mismatch" || strings.Contains(ptQAt(t, d, "label").(string), "100%") {
		t.Errorf("mismatch drag: %s", pyDumps(d, true, false))
	}
}

// ---- tests/test_plain_46_window_promotion.py ---------------------------------------------

func TestPtQualityPlain46Promotion(t *testing.T) {
	score := func(t *testing.T, e *ptQEnv, model string, tokens int64) pyObj {
		qd := &ptQualityData{Model: &model, ContextTokens: ptQNumPtr(pyI(tokens + 10))}
		for i := int64(0); i < 6; i++ {
			qd.Messages = append(qd.Messages, ptQMessage{2 * i, "user", 37, false}, ptQMessage{2*i + 1, "assistant", 24, false})
		}
		qd.ModelContextWindow = e.contextWindowForModelStr(qd.Model)
		res := ptQScore(t, e, qd, "s")
		return ptQAt(t, res, "breakdown", "context_fill_degradation").(pyObj)
	}
	for _, m := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-6-20260301"} {
		cfd := score(t, newPtQTestEnv(t, nil), m, 250_000)
		if ptQAt(t, cfd, "model_context_window") != int64(1_000_000) || ptQAt(t, cfd, "window_contradicted") != false ||
			ptQAt(t, cfd, "window_inferred_from_tokens") != true || ptQAt(t, cfd, "fill_source") != "transcript-tokens" ||
			math.Abs(ptQF(t, ptQAt(t, cfd, "fill_pct"))-25) > .5 {
			t.Errorf("%s: %s", m, pyDumps(cfd, true, false))
		}
		if ptQAt(t, cfd, "model_context_window_source") != "observed tokens above the 200K window (plain 4.6 id, 1M variant)" {
			t.Errorf("%s source", m)
		}
	}
	cfd := score(t, newPtQTestEnv(t, nil), "claude-opus-4-6", 120_000)
	if ptQAt(t, cfd, "model_context_window") != int64(200_000) || ptQAt(t, cfd, "window_inferred_from_tokens") != false ||
		math.Abs(ptQF(t, ptQAt(t, cfd, "fill_pct"))-60) > .5 {
		t.Errorf("under 200K: %s", pyDumps(cfd, true, false))
	}
	e := newPtQTestEnv(t, nil)
	ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), `{"model": "opus[1m]"}`)
	cfd = score(t, e, "claude-opus-4-6", 120_000)
	if ptQAt(t, cfd, "model_context_window") != int64(1_000_000) || ptQAt(t, cfd, "model_context_window_source") != "settings/env model [1m]: opus[1m]" ||
		math.Abs(ptQF(t, ptQAt(t, cfd, "fill_pct"))-12) > .5 {
		t.Errorf("settings [1m]: %s", pyDumps(cfd, true, false))
	}
	cfd = score(t, newPtQTestEnv(t, map[string]string{"ANTHROPIC_MODEL": "claude-sonnet-4-6[1m]"}), "claude-sonnet-4-6", 120_000)
	if ptQAt(t, cfd, "model_context_window") != int64(1_000_000) {
		t.Errorf("env [1m]: %s", pyDumps(cfd, true, false))
	}
	e = newPtQTestEnv(t, nil)
	ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), `{"model": "claude-opus-4-6"}`)
	if cfd = score(t, e, "claude-opus-4-6", 120_000); ptQAt(t, cfd, "model_context_window") != int64(200_000) {
		t.Errorf("settings without [1m]: %s", pyDumps(cfd, true, false))
	}
	e = newPtQTestEnv(t, nil)
	ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), `{"model": "opus[1m]"}`)
	if cfd = score(t, e, "claude-opus-4-5", 120_000); ptQAt(t, cfd, "model_context_window") != int64(200_000) {
		t.Errorf("opus-4-5: %s", pyDumps(cfd, true, false))
	}
	cfd = score(t, newPtQTestEnv(t, nil), "claude-opus-4-5", 250_000)
	if ptQAt(t, cfd, "model_context_window") != int64(200_000) || ptQAt(t, cfd, "window_contradicted") != true ||
		ptQAt(t, cfd, "window_inferred_from_tokens") != false || ptQAt(t, cfd, "fill_pct") != 100.0 {
		t.Errorf("opus-4-5 over: %s", pyDumps(cfd, true, false))
	}
	if cfd = score(t, newPtQTestEnv(t, nil), "claude-opus-4-6", 1_200_000); ptQAt(t, cfd, "window_contradicted") != true {
		t.Errorf("over 1M: %s", pyDumps(cfd, true, false))
	}
	cfd = score(t, newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "200000"}), "claude-opus-4-6", 250_000)
	if ptQAt(t, cfd, "model_context_window") != int64(200_000) || ptQAt(t, cfd, "window_contradicted") != true {
		t.Errorf("explicit override: %s", pyDumps(cfd, true, false))
	}
}

// ---- reduced compact window (test_effective_compact_window.py, #249) ------------------

func TestPtQualityReducedCompactWindow(t *testing.T) {
	score := func(t *testing.T, settings string, tokens int64) pyObj {
		e := newPtQTestEnv(t, nil)
		if settings != "" {
			ptQWrite(t, filepath.Join(e.claudeDir, "settings.json"), settings)
		}
		qd := &ptQualityData{
			Messages:      []ptQMessage{{0, "hello world ", 40, false}},
			ContextTokens: ptQNumPtr(pyI(tokens)), ModelContextWindow: ptQI64Ptr(1_000_000), Model: ptQStrPtr("claude-sonnet-5"),
		}
		return ptQScore(t, e, qd, "s1")
	}
	res := score(t, `{"autoCompactWindow": 200000}`, 150_000)
	if got := ptQAt(t, res, "breakdown", "context_fill_degradation", "fill_pct"); got != 75.0 {
		t.Errorf("fill_pct %v", got)
	}
	if got := ptQAt(t, res, "breakdown", "context_fill_degradation", "compact_window"); got != int64(200_000) {
		t.Errorf("compact_window %v", got)
	}
	if got := ptQAt(t, score(t, "", 150_000), "breakdown", "context_fill_degradation", "fill_pct"); got != 15.0 {
		t.Errorf("unreduced fill_pct %v", got)
	}
	res = score(t, `{"autoCompactWindow": 200000}`, 190_000)
	if got := pyDumps(ptQAt(t, res, "fill_warning"), true, false); got != `{"level": "CRITICAL", "fill_pct": 95.0, "message": "85% context fill, compact now"}` {
		t.Errorf("fill_warning %s", got)
	}
	res = score(t, `{"autoCompactWindow": 600000}`, 527_664)
	cfd := ptQAt(t, res, "breakdown", "context_fill_degradation").(pyObj)
	if ptQAt(t, res, "compact_window") != int64(600_000) || ptQAt(t, res, "compact_window_reduced") != true ||
		ptQAt(t, cfd, "fill_pct") != 87.9 || ptQAt(t, res, "model_fill_pct") != 52.8 || ptQAt(t, res, "fill_denominator") != int64(600_000) {
		t.Errorf("#249: %s", pyDumps(res, true, false))
	}
	if d := ptQAt(t, cfd, "detail"); d != "53% of model window (88% of the way to auto-compact), degradation starting (anthropic-default)" {
		t.Errorf("detail %v", d)
	}
	if d := ptQAt(t, res, "top_drag", "label"); d != "53% context fill (88% of the way to auto-compact)" {
		t.Errorf("drag label %v", d)
	}
}

// ---- tool-call thresholds in the score (test_tool_call_thresholds_lazy.py) -------------

func TestPtQualityToolCallWarning(t *testing.T) {
	for _, c := range []struct {
		window int64
		level  any
	}{{1_000_000, nil}, {200_000, "CRITICAL"}} {
		e := newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": strconv.FormatInt(c.window, 10)})
		qd := &ptQualityData{
			Messages:      []ptQMessage{{0, "user", 4000, true}, {1, "assistant", 8000, true}},
			ToolResults:   []ptQToolResult{{2, "t1", 3000}},
			ToolCalls:     100,
			ContextTokens: ptQNumPtr(pyI(c.window * 6 / 10)),
			Model:         ptQStrPtr("claude-sonnet-4-6"),
		}
		res := ptQScore(t, e, qd, "")
		w := ptQAt(t, res, "tool_call_warning")
		var level any
		if w != nil {
			level = ptQAt(t, w.(pyObj), "level")
		}
		if level != c.level {
			t.Errorf("window %d: warning %s", c.window, pyDumps(w, true, false))
		}
	}
}

// ---- hand-offs ------------------------------------------------------------------------------

func TestPtQualityHandOffs(t *testing.T) {
	for name, c := range map[string]struct {
		vars map[string]string
		qd   *ptQualityData
	}{
		"invalid rolling window":   {map[string]string{"TOKEN_OPTIMIZER_QUALITY_WINDOW": "twenty"}, &ptQualityData{}},
		"non-ASCII model":          {nil, &ptQualityData{Model: ptQStrPtr("сlaude-opus-4-6"), ModelContextWindow: ptQI64Ptr(200_000)}},
		"NaN context tokens":       {nil, &ptQualityData{ContextTokens: ptQNumPtr(pyFl(math.NaN()))}},
		"retired model warning":    {map[string]string{"CLAUDE_MODEL": "claude-3-haiku-20240307"}, &ptQualityData{}},
		"density zero division":    {map[string]string{"TOKEN_OPTIMIZER_DENSITY_MIN_MESSAGES": "0"}, &ptQualityData{}},
		"huge last_measured_score": {nil, &ptQualityData{Unmeasured: true, LastMeasuredScore: jsonNumber("1" + strings.Repeat("0", 400)), HasLastMeasuredScore: true}},
	} {
		res, ok := newPtQTestEnv(t, c.vars).computeQualityScore(c.qd, "")
		if ok {
			t.Errorf("%s: resolved %s", name, pyDumps(res, true, false))
		}
	}
}

func jsonNumber(s string) any {
	v, err := pyJSONLoads(s)
	if err != nil {
		panic(err)
	}
	return v
}

func TestPtQualityRollingWindowSlices(t *testing.T) {
	// _QUALITY_ROLLING_WINDOW = 0 slices lst[-0:] (everything); -1 drops the first.
	qd := &ptQualityData{Messages: []ptQMessage{{0, "user", 10, true}, {1, "assistant", 10, false}, {2, "user", 10, true}}}
	for w, want := range map[string]int64{"0": 3, "-1": 2, "2": 2, "100": 3} {
		res := ptQScore(t, newPtQTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_QUALITY_WINDOW": w}), qd, "")
		if got := ptQAt(t, res, "breakdown", "decision_density", "window_messages"); got != want {
			t.Errorf("window %s: %v, want %d", w, got, want)
		}
	}
}
