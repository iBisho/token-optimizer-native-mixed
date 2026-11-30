package main

import (
	"testing"
	"time"
)

// tests/test_compaction_recovery.py _metrics / _event.
func ptQMetrics(calls int64, kv ...int64) pyObj {
	m := map[string]int64{}
	names := []string{"errors", "rereads", "rue", "repeats", "rae", "loops", "reads"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[names[kv[i]]] = kv[i+1]
	}
	return pyObj{
		{"calls", calls}, {"errors", m["errors"]}, {"shell_nonzero", int64(0)},
		{"repeats", m["repeats"]}, {"repeat_after_error", m["rae"]},
		{"reads", m["reads"]}, {"rereads", m["rereads"]}, {"rereads_unchanged", m["rue"]},
		{"expansions", int64(0)}, {"loop_notices", m["loops"]},
		{"first_line", int64(0)}, {"last_line", int64(0)},
	}
}

const (
	mErrors = iota
	mRereads
	mRUE
	mRepeats
	mRAE
	mLoops
)

type ptQEventOpt struct {
	pre, post        pyObj
	matched, postSeg int64
	ineligible       bool
	restore          string
	capture          bool
	extra            pyObj
}

func ptQEvent(ordinal int64, o ptQEventOpt) pyObj {
	if o.matched == 0 {
		o.matched = 20
	}
	if o.postSeg == 0 {
		o.postSeg = 20
	}
	if o.restore == "" {
		o.restore = "none"
	}
	if o.pre == nil {
		o.pre = ptQMetrics(o.matched)
	}
	if o.post == nil {
		o.post = ptQMetrics(o.matched)
	}
	ev := pyObj{
		{"boundary_id", "b" + ptQStr(ordinal)}, {"ordinal", ordinal}, {"line", ordinal * 100},
		{"ts", "2026-11-05T00:00:00Z"}, {"trigger", "auto"}, {"pre_tokens", int64(300_000)},
		{"post_tokens", int64(30_000)}, {"host_version", "2.0.0"}, {"model", "claude-sonnet-4-6"},
		{"pre_seg_calls", o.matched}, {"post_seg_calls", o.postSeg}, {"matched_calls", o.matched},
		{"eligible", !o.ineligible}, {"pre", o.pre}, {"post", o.post},
		{"restore_transcript", o.restore == "transcript" || o.restore == "both"},
		{"restore_db", o.restore == "db" || o.restore == "both"},
		{"restore_evidence", o.restore}, {"capture_notice", o.capture}, {"db_loops", int64(0)},
		{"flags", []any{}}, {"status", nil}, {"score", nil},
	}
	for _, kv := range o.extra {
		ev = pyObjSet(ev, kv.k, kv.v)
	}
	return ev
}

func ptQRecoveryQD(compactions int64, events ...pyObj) *ptQualityData {
	return &ptQualityData{
		Messages:           []ptQMessage{{0, "user", 400, true}, {1, "assistant", 800, true}, {2, "user", 200, true}},
		Compactions:        compactions,
		Model:              ptQStrPtr("claude-sonnet-4-6"),
		ModelContextWindow: ptQI64Ptr(1_000_000),
		CompactionEvents:   events,
	}
}

func ptQEvidence(t *testing.T, res pyObj, i int, key string) any {
	t.Helper()
	ev := ptQAt(t, res, "recovery_evidence").([]any)
	return ptQAt(t, ev[i].(pyObj), key)
}

func ptQHasFlag(t *testing.T, res pyObj, i int, flag string) bool {
	t.Helper()
	for _, f := range ptQEvidence(t, res, i, "flags").([]any) {
		if f == flag {
			return true
		}
	}
	return false
}

func TestPtQualityRecoveryPanel(t *testing.T) {
	score := func(qd *ptQualityData) pyObj { return ptQScore(t, newPtQTestEnv(t, nil), qd, "") }

	res0 := score(ptQRecoveryQD(0))
	res5 := score(ptQRecoveryQD(5))
	if ptQF(t, ptQAt(t, res5, "score")) >= ptQF(t, ptQAt(t, res0, "score")) ||
		ptQAt(t, res5, "session_efficiency") != ptQAt(t, res0, "session_efficiency") || ptQAt(t, res0, "score_version") != int64(3) {
		t.Error("bounded compaction weight")
	}
	res := score(ptQRecoveryQD(2))
	if ptQAt(t, res, "recovery_status") != "observing" || len(ptQAt(t, res, "recovery_evidence").([]any)) != 0 ||
		ptQAt(t, res, "recovery_score") != nil || ptQAt(t, res, "breakdown", "compactions", "count") != int64(2) {
		t.Error("descriptive compactions")
	}
	if ptQAt(t, score(ptQRecoveryQD(9)), "top_drag", "key") != "compactions" {
		t.Error("compactions drag")
	}

	// A clean window, the whole evidence dict and the panel line.
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{restore: "transcript"})))
	m20 := `{"calls": 20, "errors": 0, "shell_nonzero": 0, "repeats": 0, "repeat_after_error": 0, "reads": 0, ` +
		`"rereads": 0, "rereads_unchanged": 0, "expansions": 0, "loop_notices": 0, "first_line": 0, "last_line": 0}`
	want := `[{"boundary_id": "b1", "ordinal": 1, "line": 100, "ts": "2026-11-05T00:00:00Z", "trigger": "auto", ` +
		`"pre_tokens": 300000, "post_tokens": 30000, "host_version": "2.0.0", "model": "claude-sonnet-4-6", ` +
		`"pre_seg_calls": 20, "post_seg_calls": 20, "matched_calls": 20, "eligible": true, "pre": ` + m20 + `, "post": ` + m20 + `, ` +
		`"restore_transcript": true, "restore_db": false, "restore_evidence": "transcript", "capture_notice": false, ` +
		`"db_loops": 0, "flags": [], "status": "no_concerning_signal_observed", "score": 100}]`
	if got := pyDumps(ptQAt(t, res, "recovery_evidence"), true, false); got != want {
		t.Errorf("evidence\n%s\nwant\n%s", got, want)
	}
	if d := ptQAt(t, res, "breakdown", "compaction_recovery", "detail"); d != "1 compaction(s); restore delivered; 20 calls observed; 0 tool error(s); no repeated failed action; observing" {
		t.Errorf("detail %v", d)
	}
	if got := pyDumps(ptQAt(t, res, "continuity"), true, false); got != "0.9717758139277826" {
		t.Errorf("continuity %s", got)
	}
	if ptQAt(t, res, "effective_compactions") != 0.5 {
		t.Errorf("effective %v", ptQAt(t, res, "effective_compactions"))
	}

	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{matched: 4, ineligible: true, postSeg: 4, pre: ptQMetrics(30), post: ptQMetrics(4)})))
	if ptQAt(t, res, "recovery_status") != "observing" || ptQEvidence(t, res, 0, "status") != "observing" || ptQEvidence(t, res, 0, "score") != nil {
		t.Error("observing while the window fills")
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{post: ptQMetrics(20, mRAE, 3), restore: "transcript"})))
	if !ptQHasFlag(t, res, 0, "repeated_failed_action") || ptQAt(t, res, "recovery_score") != nil ||
		ptQEvidence(t, res, 0, "score") != int64(64) {
		t.Errorf("repeat after error: %s", pyDumps(ptQAt(t, res, "recovery_evidence"), true, false))
	}
	if d := ptQAt(t, res, "breakdown", "compaction_recovery", "detail"); d != "1 compaction(s); restore delivered; 20 calls observed; 0 tool error(s); repeated failed action; observing" {
		t.Errorf("detail %v", d)
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{pre: ptQMetrics(20, mErrors, 1), post: ptQMetrics(20, mErrors, 5)})))
	if !ptQHasFlag(t, res, 0, "error_rate_increase") {
		t.Error("error spike")
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{pre: ptQMetrics(20, mRUE, 1, mRereads, 2), post: ptQMetrics(20, mRUE, 6, mRereads, 8)})))
	if !ptQHasFlag(t, res, 0, "unchanged_artifact_rereads") {
		t.Error("unchanged rereads")
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{pre: ptQMetrics(20, mRereads, 1), post: ptQMetrics(20, mRereads, 6)})))
	if ptQEvidence(t, res, 0, "status") != "no_concerning_signal_observed" {
		t.Error("legitimate rereads flagged")
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{capture: true})))
	if !ptQHasFlag(t, res, 0, "restore_not_delivered") || ptQEvidence(t, res, 0, "score") != int64(85) {
		t.Error("capture without delivery")
	}
	res = score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{})))
	if ptQEvidence(t, res, 0, "status") != "no_concerning_signal_observed" {
		t.Error("no restore alone")
	}
	res = score(ptQRecoveryQD(2, ptQEvent(1, ptQEventOpt{post: ptQMetrics(20, mRAE, 3), restore: "transcript"}),
		ptQEvent(2, ptQEventOpt{restore: "transcript"})))
	if ptQEvidence(t, res, 0, "status") != "needs_attention" || ptQEvidence(t, res, 1, "status") != "no_concerning_signal_observed" {
		t.Error("latest window")
	}
	cov := pyDumps(ptQAt(t, score(ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{}))), "recovery_coverage"), true, false)
	if cov != ptQCoverage {
		t.Errorf("coverage %s", cov)
	}
	// Python writes into quality_data's own dicts.
	qd := ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{restore: "transcript"}))
	score(qd)
	if v, _ := pyObjGet(qd.CompactionEvents[0], "status"); v != "no_concerning_signal_observed" {
		t.Errorf("quality_data not updated: %v", v)
	}
}

// tests/test_quality_v3_continuity.py.
func TestPtQualityContinuity(t *testing.T) {
	for _, c := range []struct {
		count int64
		want  string
		eff   float64
	}{{0, "1.0", 0}, {1, "0.9450000000000001", 1}, {3, "0.8509500000000001", 3}, {10, "0.6417731420550001", 10},
		{20, "0.5168671600248131", 20}, {1000, "0.45", 1000}, {-4, "1.0", 0}} {
		m, eff := ptContinuity(c.count, nil)
		if pyFloatStr(m) != c.want || eff != c.eff {
			t.Errorf("continuity(%d, []) = %v %v, want %s %v", c.count, m, eff, c.want, c.eff)
		}
	}
	ev := func(pre, post any, re, status string) any {
		return pyObj{{"pre_tokens", pre}, {"post_tokens", post}, {"restore_evidence", re}, {"status", status}}
	}
	clean := ev(int64(400000), int64(0), "transcript", "no_concerning_signal_observed")
	bad := ev(int64(400000), int64(0), "transcript", "needs_attention")
	small := ev(int64(20000), int64(0), "none", "unmeasurable")
	c := func(n int64, evs ...any) float64 { m, _ := ptContinuity(n, evs); return m }
	if !(1 > c(1, clean) && c(1, clean) > c(1) && c(1) > c(1, bad)) || !(c(1, small) > c(1)) {
		t.Error("evidence ordering")
	}
	if m, eff := ptContinuity(2, []any{ev(int64(60000), int64(30000), "none", "unmeasurable")}); pyFloatStr(m) != "0.9321318544805219" || eff != 1.25 {
		t.Errorf("small boundary: %v %v", m, eff)
	}
	if m, eff := ptContinuity(1, []any{ev(int64(300000), int64(30000), "db", "needs_attention")}); pyFloatStr(m) != "0.9195982325350044" || eff != 1.5 {
		t.Errorf("needs attention: %v %v", m, eff)
	}
	// Non-numeric token counts count as a full-size boundary; bools are ints.
	if _, eff := ptContinuity(1, []any{ev("300000", int64(0), "none", "")}); eff != 1 {
		t.Errorf("str tokens: %v", eff)
	}
	if _, eff := ptContinuity(1, []any{ev(true, false, "none", "")}); eff != .25 {
		t.Errorf("bool tokens: %v", eff)
	}
}

// tests/test_quality_v3_continuity.py::test_worked_examples_use_real_scorer
// (the cases without injected recovery evidence).
func TestPtQualityWorkedExamples(t *testing.T) {
	for _, c := range []struct {
		fill  float64
		count int64
		want  float64
	}{{.03, 0, 96.8}, {.5, 0, 67.5}, {.06, 1, 91.4}, {.3, 3, 68.5}, {0, 10, 64.2}, {.207, 7, 62.0}, {.207, 10, 55.8}, {.1, 20, 48.3}} {
		qd := &ptQualityData{Compactions: c.count, Model: ptQStrPtr("claude-sonnet-4-6"), ModelContextWindow: ptQI64Ptr(1_000_000)}
		if c.fill != 0 {
			qd.ContextTokens = ptQNumPtr(pyI(int64(c.fill * 1_000_000)))
		}
		got := ptQF(t, ptQAt(t, ptQScore(t, newPtQTestEnv(t, nil), qd, ""), "score"))
		if got < c.want-.5 || got > c.want+.5 {
			t.Errorf("fill %v count %d: %v, want %v", c.fill, c.count, got, c.want)
		}
	}
}

func TestPtQualityRecoveryDBEvents(t *testing.T) {
	sid := "aaaaaaaa-1111-2222-3333-444444444444"
	e := newPtQTestEnv(t, nil)
	path, _ := e.trendsDB()
	db, err := pyConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE savings_events (id INTEGER PRIMARY KEY, timestamp TEXT NOT NULL, event_type TEXT NOT NULL, session_uuid TEXT)",
		"CREATE TABLE compression_events (id INTEGER PRIMARY KEY, timestamp TEXT, feature TEXT, session_uuid TEXT)",
	} {
		if _, err := db.exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range [][]any{
		{"savings_events", "2026-11-05T00:00:31+00:00", "checkpoint_restore", sid},
		{"savings_events", "2026-11-05T00:00:41.5+00:00", "checkpoint_restore", "bbbbbbbb-1111-2222-3333-444444444444"},
		{"compression_events", "2026-11-05T00:01:00Z", "loop_detection", sid},
		{"compression_events", "2026-10-01T00:00:00+00:00", "loop_detection", sid}, // before since - 900
		{"compression_events", "2026-13-01T00:00:00+00:00", "loop_detection", sid}, // ValueError twice: skipped
		{"compression_events", nil, "loop_detection", sid},
		{"compression_events", "2026-11-05T00:00:20+00:00", "tool_archive_reexpand", sid},
	} {
		col := "event_type"
		if r[0] == "compression_events" {
			col = "feature"
		}
		if _, err := db.exec("INSERT INTO "+r[0].(string)+" (timestamp, "+col+", session_uuid) VALUES (?, ?, ?)", r[1], r[2], r[3]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	db.close()

	start := float64(time.Date(2026, 11, 5, 0, 0, 1, 0, time.UTC).Unix())
	qd := ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{extra: pyObj{{"ts_epoch", start}, {"end_epoch", start + 200}}}))
	res := ptQScore(t, e, qd, sid)
	if got := pyDumps(ptQAt(t, res, "recovery_coverage"), true, false); got != `{"errors": true, "rereads": true, "repeats": true, "loops_transcript": true, "loops_db": true, "restore_db": true, "corrections": false, "state_sections": "not_applicable_v1"}` {
		t.Errorf("coverage %s", got)
	}
	ev := ptQAt(t, res, "recovery_evidence").([]any)[0].(pyObj)
	var tail []string
	for _, kv := range ev[len(ev)-6:] {
		tail = append(tail, kv.k+"="+pyDumps(kv.v, true, false))
	}
	want := []string{`flags=["loop_events"]`, `status="needs_attention"`, `score=85`, `ts_epoch=1793836801.0`,
		`end_epoch=1793837001.0`, `db_restore_deltas=[30.0]`}
	for i := range want {
		if tail[i] != want[i] {
			t.Errorf("evidence tail %v, want %v", tail, want)
			break
		}
	}
	for k, v := range map[string]any{"restore_db": true, "db_loops": int64(1), "restore_evidence": "db"} {
		if got, _ := pyObjGet(ev, k); got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	if d := ptQAt(t, res, "breakdown", "compaction_recovery", "detail"); d != "1 compaction(s); restore recorded; 20 calls observed; 0 tool error(s); no repeated failed action; observing" {
		t.Errorf("detail %v", d)
	}

	// Missing tables: Python's except returns [].
	e2 := newPtQTestEnv(t, nil)
	p2, _ := e2.trendsDB()
	db2, err := pyConnect(p2, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db2.exec("CREATE TABLE other (x)"); err != nil {
		t.Fatal(err)
	}
	db2.close()
	qd = ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{extra: pyObj{{"ts_epoch", start}}}))
	if got := pyDumps(ptQAt(t, ptQScore(t, e2, qd, sid), "recovery_coverage", "loops_db"), true, false); got != "false" {
		t.Errorf("missing tables: loops_db %s", got)
	}
	// A timestamp shape this port does not parse hands off.
	db3, _ := pyConnect(path, time.Second, false)
	if _, err := db3.exec("INSERT INTO savings_events (timestamp, event_type, session_uuid) VALUES ('20261105T000031', 'checkpoint_restore', ?)", sid); err != nil {
		t.Fatal(err)
	}
	_ = db3.commit()
	db3.close()
	qd = ptQRecoveryQD(1, ptQEvent(1, ptQEventOpt{extra: pyObj{{"ts_epoch", start}}}))
	if _, ok := e.computeQualityScore(qd, sid); ok {
		t.Error("basic-format timestamp must hand off")
	}
}

func TestPtQualitySessionUUID(t *testing.T) {
	for in, want := range map[string]string{
		"aaaaaaaa-1111-2222-3333-444444444444":                "aaaaaaaa-1111-2222-3333-444444444444",
		"AAAAAAAA-1111-2222-3333-44444444444F":                "AAAAAAAA-1111-2222-3333-44444444444F",
		"rollout-2026-x-aaaaaaaa-1111-2222-3333-444444444444": "aaaaaaaa-1111-2222-3333-444444444444",
		"unknown": "", "": "", "abc123": "", "sess-anomaly-1": "", "aaaaaaaa-1111-2222-3333-44444444444g": "",
	} {
		if got := ptExtractSessionUUID(in); got != want {
			t.Errorf("_extract_session_uuid(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPtQualityISOEpoch(t *testing.T) {
	e := newPtQTestEnv(t, nil)
	base := float64(time.Date(2026, 11, 5, 0, 0, 1, 0, time.UTC).Unix())
	for _, c := range []struct {
		s      string
		allowZ bool
		v      float64
		st     int
	}{
		{"2026-11-05T00:00:01+00:00", false, base, ptQISOOK},
		{"2026-11-05 00:00:01.5+00:00", false, base + .5, ptQISOOK},
		{"2026-11-05T02:00:01.250000+02:00", false, base + .25, ptQISOOK},
		{"2026-11-04T23:00:01-01:00", false, base, ptQISOOK},
		{"2026-11-05T00:00:01Z", true, base, ptQISOOK},
		{"2026-11-05T00:00:01Z", false, 0, ptQISOUnsure},
		{"2026-02-30T00:00:00+00:00", false, 0, ptQISOInvalid},
		{"0000-01-01T00:00:00+00:00", false, 0, ptQISOInvalid},
		{"2026-11-05", false, 0, ptQISOUnsure},
		{"2026-11-05T00:00:01.1234567+00:00", false, 0, ptQISOUnsure},
		{"2026-11-05T24:00:00+00:00", false, 0, ptQISOUnsure},
		{"2026-11-05T00:00:01+0000", false, 0, ptQISOUnsure},
	} {
		v, st := e.isoEpoch(c.s, c.allowZ)
		if st != c.st || (st == ptQISOOK && v != c.v) {
			t.Errorf("%q: %v %d, want %v %d", c.s, v, st, c.v, c.st)
		}
	}
	// Naive values are local time (now is 2027-01-15 in the sandbox).
	v, st := e.isoEpoch("2027-01-10T12:00:00.25", false)
	if st == ptQISOOK {
		if want := float64(time.Date(2027, 1, 10, 12, 0, 0, 0, time.Local).Unix()) + .25; v != want {
			t.Errorf("naive: %v, want %v", v, want)
		}
	}
	if _, st := e.isoEpoch("2020-01-10T12:00:00", false); st != ptQISOUnsure {
		t.Error("a naive value far from now must hand off")
	}
	tz := newPtQTestEnv(t, map[string]string{"TZ": "UTC"})
	if _, st := tz.isoEpoch("2027-01-10T12:00:00", false); st != ptQISOUnsure {
		t.Error("TZ changes the C runtime's local time: must hand off")
	}
}
