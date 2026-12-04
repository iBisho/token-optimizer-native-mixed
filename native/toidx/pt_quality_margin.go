package main

// pt_quality_margin.go: the throttle marker inside the margin band. The runner
// goes native when the marker is younger than 120 - ptQualityMarginS seconds
// (certainly idle) and plans the tick when it is at least 120 s old (certainly
// due). In between, Python's answer depends on when quality_cache_gate's
// _tick_due looks: that is the LAST handler of the runner, after Bash
// compression, the archive, context_intel and the read-cache invalidation, a
// few hundred milliseconds into a Python process.
//
// Go reproduces that moment instead of handing the call off: the quality
// handler of a margin call stats the marker again when it is its turn (also the
// last handler here) and decides with the clock of that instant. Not due, the
// common case (the band is 5 s wide and the handlers before it take
// milliseconds), is the gate's `return 0`. Due, the tick is planned and run
// right there, with the same code as a tick that was due at the start.
//
// The late plan cannot hand off any more (the earlier handlers have written).
// When it is not sure (ptQUnsure, or any panic) the tick is dropped: the marker
// is untouched, so the next call finds it at least 120 s old, plans the tick
// before anything is written and hands that call to Python as a due tick
// always has. A dropped tick delays the quality refresh by one tool call.

import (
	"os"
	"path/filepath"
	"time"
)

type ptQMarkerKind int

const (
	ptQMarkerDue    ptQMarkerKind = iota // age >= 120 s: _tick_due is certainly True
	ptQMarkerMargin                      // younger: decided by the late check
	ptQMarkerOther                       // a marker this port cannot judge
)

// ptQLateNow is the clock of the late check (tests replace it).
var ptQLateNow = time.Now

// ptQualityMarkerState classifies the throttle marker of a call whose marker is
// not certainly idle (ptQualityIdle said no). why names the reason of kind Other.
func ptQualityMarkerState(in map[string]any, now time.Time) (kind ptQMarkerKind, marker, why string) {
	home, ok := ptClaudeHome()
	if !ok || !ptLocalHost() {
		return ptQMarkerOther, "", "host"
	}
	name, ok := ptQualityMarkerName(in)
	if !ok {
		return ptQMarkerOther, "", "marker_name"
	}
	marker = filepath.Join(home, "token-optimizer", name)
	st, err := os.Stat(marker)
	if err != nil {
		return ptQMarkerOther, "", "marker_stat"
	}
	if now.Sub(st.ModTime()).Seconds() >= qualityThrottleS {
		return ptQMarkerDue, marker, ""
	}
	return ptQMarkerMargin, marker, ""
}

// ptQMarginTick is the quality handler of a margin call: the late check.
func ptQMarginTick(in map[string]any, marker string) *ptQTickRun {
	return &ptQTickRun{late: func() (tick *ptQTickRun) {
		defer func() {
			if r := recover(); r != nil {
				tick = nil // see the file comment: dropped, retried by the next call
			}
		}()
		now := ptQLateNow()
		st, err := os.Stat(marker)
		if err != nil || now.Sub(st.ModTime()).Seconds() < qualityThrottleS {
			return nil // OSError or a young marker: _tick_due is False
		}
		return ptPlanDueTick(in, now)
	}}
}
