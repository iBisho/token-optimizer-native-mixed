package main

// pf_run.go: the pre-fanout checkpoint (hooks.json PreToolUse on `Agent|Task`:
// `run.py skills/token-optimizer/scripts/measure.py checkpoint-trigger
// --milestone pre-fanout --quiet`, continuity.checkpoint_trigger) in Go.
//
// The hook is async and prints nothing (--quiet). Before the host fans work out
// to subagents it takes one milestone checkpoint of the session:
//
//	transcript   the payload's session_id looked up under <claude home>/projects,
//	             else the newest *.jsonl of all projects (_current_jsonl_for_hook)
//	guards       none when the per-session quality cache is inside its cooldown
//	             (90 s) or already lists "pre-fanout" in milestones_captured
//	capture      continuity.compact_capture(trigger="milestone-pre-fanout") with
//	             the cache's model-window fill and score (the engine of the
//	             quality tick, pt_quality_capture.go)
//	cache        milestones_captured / milestone_history and the last_checkpoint_*
//	             fields written back to quality-cache-<session>.json
//
// The common calls change nothing (an unknown transcript, a cooldown, a
// milestone taken earlier); those return without writing. Whatever the plan
// cannot judge (a cache in a shape Python would crash on, two transcripts with
// one mtime, ...) hands the call to Python before anything is written; the
// reason goes to fanout-handoffs-<day>.log. Remaining hand-offs, with the
// Python function they fall into, are listed in native/prefanout-spec.md.

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	pfScriptRel  = "skills/token-optimizer/scripts/measure.py"
	pfStdinCap   = 65536 // measure._read_stdin_hook_input(max_bytes=65536)
	pfBudget     = 2.0   // hook_runtime.BUDGET_PRETOOL_MEASURE
	pfMilestone  = "pre-fanout"
	pfTrigger    = "milestone-" + pfMilestone
	pfMtimeSlack = 2000 // ns: below this two mtimes may be one Python float
)

// pfOwnPins: the Python this file mirrors itself (the entry point, the CLI
// dispatch, the stdin default and the cooldown constant in measure.py); the
// engine's modules come from postToolNativePins (stEnginePrefixes).
var pfOwnPins = []struct{ rel, blob string }{
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/measure.py", "5d3e80afdc23db0621b0bd7d4297af84ea325b22"},
	{"skills/token-optimizer/scripts/_measure/cli.py", "8147044025d0f5fbcdca93b3d2f196e494815c22"},
}

func pfPins() []struct{ rel, blob string } {
	pins := append([]struct{ rel, blob string }(nil), pfOwnPins...)
	for _, p := range postToolNativePins {
		for _, pre := range stEnginePrefixes {
			if strings.HasPrefix(p.rel, pre) {
				pins = append(pins, p)
				break
			}
		}
	}
	return pins
}

func pfEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == pfScriptRel &&
		slices.Equal(scriptArgs, []string{"checkpoint-trigger", "--milestone", pfMilestone, "--quiet"})
}

// runFanout replaces the planFast spawn for the pre-fanout checkpoint.
func runFanout(interp string, plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("FANOUT") {
		return rgPython("fanout", "switch_off", interp, plan, nil, now)
	}
	in := rgNativeStdin(pfStdinCap)
	if in == nil {
		return rgPython("fanout", "no_stdin", interp, plan, nil, now)
	}
	ptPluginRoot = plan.root
	ptInterp = interp
	ptWhy = ""
	switch {
	case !in.eof:
		return rgPython("fanout", "stdin", interp, plan, in, now)
	case len(in.buf) > pfStdinCap: // Python reads 64 KiB: the JSON is cut and the payload is {}
		return rgPython("fanout", "stdin_big", interp, plan, in, now)
	case !pinsMatch(plan.root, pfPins()):
		return rgPython("fanout", "pins", interp, plan, in, now)
	}
	if pfNativeTo(in.buf, now) {
		hookTrace("fanout-native")
		return 0
	}
	return rgPython("fanout", ptHandOffReason("plan"), interp, plan, in, now)
}

// pfNativeTo runs one payload; false = hand off (nothing was written).
func pfNativeTo(data []byte, now time.Time) bool {
	var j *pfJob
	if !rgSafe(func() bool {
		var ok bool
		j, ok = pfPlan(data, now)
		return ok
	}) {
		return false
	}
	if j != nil {
		func() {
			defer func() { _ = recover() }() // past the plan nothing can be handed off any more
			j.run()
		}()
	}
	return true
}

// pfJob is a decided capture; a nil job is a call that changes nothing.
type pfJob struct {
	e           *ptQEnv
	args        ptQCaptureArgs
	cachePath   string
	result      pyObj // the quality cache as read
	captured    []string
	history     []any
	fill, score any // the values _record_checkpoint_metadata rounds
}

// pfPlan is checkpoint_trigger up to the capture, in a dry run of it.
func pfPlan(data []byte, now time.Time) (j *pfJob, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			ptHandOff("capture_" + ptQWhyCode(u.why))
			j, ok = nil, false
		}
	}()
	in, parsed := ptParsePayload(data)
	if !parsed {
		ptHandOff("payload")
		return nil, false
	}
	hookSID, exact := pfSessionID(in)
	if !exact {
		ptHandOff("payload")
		return nil, false
	}
	e, live := ptQualityEnvLive(now)
	if !live {
		ptHandOff("capture_env")
		return nil, false
	}
	file, found := pfCurrentTranscript(e, hookSID)
	if !found {
		return nil, true // checkpoint_trigger returns None
	}
	stem := ptQStemOf(file)
	sidSrc := hookSID
	if sidSrc == "" {
		sidSrc = stem
	}
	sid := ptSanitizeSessionID(sidSrc)
	cachePath := e.cachePathFor(file)
	result := ptQReadQualityCache(cachePath)
	if e.cooldownRemaining(result, now) > 0 {
		return nil, true
	}
	capV := ptQGet(result, "milestones_captured", []any{})
	capList, isList := capV.([]any)
	if !isList {
		ptQFail("milestones_captured that is not a list")
	}
	for _, c := range capList {
		if s, isStr := c.(string); isStr && s == pfMilestone {
			return nil, true // one capture per milestone
		}
	}
	onDisk := result
	if len(result) == 0 { // no cache: checkpoint_trigger starts from {"score": None, "fill_pct": None}
		result = pyObj{{"score", nil}, {"fill_pct", nil}}
	}
	captured := make([]string, 0, len(capList)+1)
	for _, c := range capList {
		s, isStr := c.(string)
		if !isStr || !ptQASCII(s) { // sorted(set(...)) of mixed types raises; non-ASCII order is Python's code points
			ptQFail("milestones_captured entry that is not an ASCII string")
		}
		captured = append(captured, s)
	}
	history, isList := ptQGet(result, "milestone_history", []any{}).([]any)
	if !isList {
		ptQFail("milestone_history that is not a list")
	}
	j = &pfJob{e: e, cachePath: cachePath, result: result, captured: captured, history: history,
		fill: ptQGet(result, "fill_pct", nil), score: ptQGet(result, "score", nil)}
	// round(x, 1) of a non-number raises in _record_checkpoint_metadata, after the capture
	for _, v := range []any{j.fill, j.score} {
		if v != nil {
			pyRoundN(ptQMustNum(v), 1)
		}
	}
	j.args = ptQCaptureArgs{transcript: file, sessionID: sid, trigger: pfTrigger,
		fillPct: pfModelFill(result), qualityScore: j.score, cache: onDisk, parseCold: true}
	if e.compactCapture(j.args, true) == "" {
		return nil, true // compact_capture returned None: nothing is recorded
	}
	var once sync.Once
	e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
	return j, true
}

// pfSessionID is hook_input.get("session_id", "") for the lookup: exact=false
// for a truthy value that is not a str.
func pfSessionID(in map[string]any) (string, bool) {
	switch x := in["session_id"].(type) {
	case nil:
		return "", true
	case string:
		return x, true
	case bool:
		return "", !x
	}
	return "", false
}

// pfModelFill is _model_window_fill(result).
func pfModelFill(result pyObj) any {
	if ptQTruthy(ptQGet(result, "compact_window_reduced", nil)) {
		if v := ptQGet(result, "model_fill_pct", nil); v != nil {
			if _, num := ptQNumOf(v); num {
				return v
			}
		}
	}
	return ptQGet(result, "fill_pct", nil)
}

// run is the rest of checkpoint_trigger: the capture, then the cache update.
func (j *pfJob) run() {
	rdCustomReset()
	if secs, on := pfBudgetSeconds(); on {
		dl := startPtDeadline(secs, io.Discard) // the entry budget is silent (message=b"")
		defer dl.cancel()
	}
	e := j.e
	cp := e.compactCapture(j.args, false)
	if cp == "" {
		return
	}
	result := ptQDeepCopy(j.result).(pyObj)
	names := append(slices.Clone(j.captured), pfMilestone)
	slices.Sort(names)
	names = slices.Compact(names)
	list := make([]any, len(names))
	for i, n := range names {
		list[i] = n
	}
	result = pyObjSet(result, "milestones_captured", list)
	hist := append(slices.Clone(j.history), pyObj{{"trigger", pfTrigger}, {"timestamp", ptQUTCISO(time.Now())}})
	if len(hist) > 10 {
		hist = hist[len(hist)-10:]
	}
	result = pyObjSet(result, "milestone_history", hist)
	// _record_checkpoint_metadata
	result = pyObjSet(result, "last_checkpoint_epoch", time.Now().Unix())
	result = pyObjSet(result, "last_checkpoint_trigger", pfTrigger)
	result = pyObjSet(result, "last_checkpoint_path", cp)
	if j.fill != nil {
		result = pyObjSet(result, "last_checkpoint_fill_pct", pyRoundN(ptQMustNum(j.fill), 1).value())
	}
	if j.score != nil {
		result = pyObjSet(result, "last_checkpoint_quality_score", pyRoundN(ptQMustNum(j.score), 1).value())
	}
	ptQWriteQualityCache(e.cacheDir, j.cachePath, e.throttleMarkerFor(j.cachePath), result)
}

// pfBudgetSeconds is hook_runtime.resolve_entry_budget for this entry:
// TOKEN_OPTIMIZER_HOOK_BUDGET_MS replaces 2 s, and 0 or less turns it off.
func pfBudgetSeconds() (float64, bool) {
	raw := pyStrip(os.Getenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS"))
	if raw == "" {
		return pfBudget, true
	}
	ms, ok := pyParseIntStr(raw)
	if !ok {
		return pfBudget, true
	}
	if ms <= 0 {
		return 0, false
	}
	return float64(ms) / 1000, true
}

// pfCurrentTranscript is _current_jsonl_for_hook(session_id): the session's
// transcript by id, else the newest one of all projects. found=false is None.
func pfCurrentTranscript(e *ptQEnv, hookSID string) (string, bool) {
	projects := filepath.Join(e.claudeDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		ptQFail("projects directory that cannot be listed")
	}
	var dirs []string
	for _, en := range entries {
		if st, err := os.Stat(filepath.Join(projects, en.Name())); err == nil && st.IsDir() {
			dirs = append(dirs, en.Name())
		}
	}
	if safe := ptSanitizeSessionID(hookSID); hookSID != "" && safe != "unknown" {
		var hits []string
		for _, d := range dirs {
			cand := filepath.Join(projects, d, safe+".jsonl")
			if _, err := os.Stat(cand); err == nil {
				hits = append(hits, cand)
			}
		}
		switch len(hits) {
		case 1:
			return hits[0], true
		case 0:
		default:
			ptQFail("session transcript in several project directories (iterdir order decides)")
		}
	}
	var best string
	var bestNS int64
	ties := 0
	for _, d := range dirs {
		files, err := os.ReadDir(filepath.Join(projects, d))
		if err != nil {
			ptQFail("project directory that cannot be listed")
		}
		for _, f := range files {
			name := f.Name()
			if len(name) < 6 || !strings.EqualFold(name[len(name)-6:], ".jsonl") || !ptQASCII(name[len(name)-6:]) {
				continue // glob("*.jsonl"): case-insensitive on Windows
			}
			p := filepath.Join(projects, d, name)
			st, err := os.Stat(p)
			if err != nil {
				ptQFail("transcript that cannot be stat'ed")
			}
			ns := st.ModTime().UnixNano()
			switch {
			case best == "" || ns > bestNS+pfMtimeSlack:
				best, bestNS, ties = p, ns, 0
			case ns >= bestNS-pfMtimeSlack:
				ties++
				if ns > bestNS {
					best, bestNS = p, ns
				}
			}
		}
	}
	if ties > 0 {
		ptQFail("transcripts with the same mtime (max() keeps the first in iterdir order)")
	}
	return best, best != ""
}
