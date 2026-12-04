package main

// pf_cold.go: the cold-cache branch of continuity.compact_capture. With no
// per-session quality cache (a session whose first tool call is an Agent), the
// capture scores the transcript itself:
//
//	quality_data = _parse_jsonl_for_quality(filepath)
//	if quality_data:
//	    quality_summary = compute_quality_score(quality_data)
//	    quality_summary["total_messages"] = len(messages)
//	    ... decisions_found, topic, model, compactions
//
// A ParseFailure (empty or unreadable file, too large) is falsy: no summary,
// and the checkpoint renders without a quality block. Only the pre-fanout
// checkpoint takes this path natively (ptQCaptureArgs.parseCold); Stop and the
// PostToolUse tick still hand a cold cache to Python.

// coldQualitySummary is the quality_summary of a cold cache, nil for none.
func (e *ptQEnv) coldQualitySummary(file string) pyObj {
	qd, _ := e.parseJSONLForQualityRaw(file, nil)
	if qd == nil {
		return nil
	}
	res := e.computeQualityScoreRaw(qd, "")
	set := func(k string, v any) { res = pyObjSet(res, k, v) }
	set("total_messages", int64(len(qd.Messages)))
	set("decisions_found", int64(len(qd.Decisions)))
	set("topic", nil) // quality_data has no "topic" key
	if qd.Model != nil {
		set("model", *qd.Model)
	} else {
		set("model", nil)
	}
	set("compactions", qd.Compactions)
	return res
}
