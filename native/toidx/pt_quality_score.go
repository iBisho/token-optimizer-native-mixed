package main

// pt_quality_score.go: compute_quality_score, slice B1 of the due quality
// tick (posttool-spec.md section 13), ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py: the detectors
// detect_stale_reads / detect_reread_loops / detect_bloated_results /
// detect_duplicates (796-982), sanitize_session_id (114), the live-fill.json
// read, and compute_quality_score itself (1135-1682). The window and curve
// helpers live in pt_quality_window.go, the recovery panel and continuity in
// pt_quality_recovery.go, the Python number rules in pyn.go.
//
// Pure and read-only: it reads the environment, settings/config JSON,
// <QUALITY_CACHE_DIR>/live-fill.json and (for sessions with compactions)
// trends.db, and writes nothing. The result is the dict Python returns, as a
// pyObj with the same keys, order and JSON scalar types, so
// pyDumps(result, true, false) is json.dump's text.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ptQualityData is the quality_data dict compute_quality_score reads: what
// quality_archive._parse_jsonl_for_quality (465-793) returns, or
// quality_cache's "unmeasured" fallback dict (5339-5344). Tuples become small
// structs; Python ints are int64, floats float64.
//
// Slice B2 fills it. Shapes B2 must keep (or hand off):
//   - Reads/Writes paths are the tool input's file_path; Python keeps any
//     truthy JSON value there and hashes it, so B2 hands off when it is not
//     a str. TS is the record "timestamp" as decoded (any JSON value).
//   - ToolResults.ToolID is block.get("tool_use_id", "") as decoded (any).
//   - Messages: (index, "user"/"assistant", len(text), is_substantive).
//   - ContextTokens: an int from usage, or compactMetadata.postTokens when it
//     is an int or float (a bool there is mapped to the int 0/1; an int
//     beyond int64 hands off). Non-finite floats make this slice hand off.
//   - ModelContextWindow: _context_window_for_model_str(model); B2 computes
//     it with (*ptQEnv).contextWindowForModelStr.
//   - CompactionEvents: the finalized boundary dicts (insertion order of the
//     parser's dict literal plus matched_calls, eligible, pre, post,
//     end_epoch, ts_epoch), with Go ints as int64, floats as float64, bools,
//     nil, strings, nested dicts as pyObj and lists as []any; raw JSON values
//     (trigger, pre_tokens, post_tokens, host_version, ts) as pyJSONLoads
//     decodes them (json.Number, float64 for NaN/Infinity, pyObj, []any).
//     compute_quality_score writes into these dicts like Python does.
//   - Unmeasured is true only for the fallback dict, which has no
//     context_tokens, model, model_context_window, compaction_events,
//     safe_pause, first_ts/last_ts, _quality_checkpoint or
//     _parsed_from_offset keys (the zero values here stand for "absent").
type ptQualityData struct {
	ParseReason       *string // "parse_reason": None, "no_messages", "unreadable", "too_large"
	QualityCheckpoint any     // "_quality_checkpoint": opaque here (B2/B3), nil = None
	ParsedFromOffset  int64   // "_parsed_from_offset"

	Reads           []ptQFileOp     // "reads": (index, path, timestamp)
	Writes          []ptQFileOp     // "writes": (index, path, timestamp)
	ToolResults     []ptQToolResult // "tool_results": (index, tool_id, size_chars, False)
	ToolResultMeta  []pyObj         // "tool_result_meta": {index, tool_id, tool_name, size, is_failure}
	SystemReminders []ptQReminder   // "system_reminders": (index, sha256[:16], size_chars)
	Messages        []ptQMessage    // "messages": (index, role, text_length, is_substantive)
	AgentDispatches []ptQDispatch   // "agent_dispatches": (index, prompt_size, result_size)
	Decisions       []ptQDecision   // "decisions": (index, snippet)

	Compactions  int64 // "compactions"
	ToolCalls    int64 // "tool_calls"
	SafePause    bool  // "safe_pause"
	TotalEntries int64 // "total_entries"

	ContextTokens      *pyNum   // "context_tokens": None or int/float
	Model              *string  // "model": None or a non-empty str
	CompactionEvents   []pyObj  // "compaction_events"
	FirstTS, LastTS    *float64 // "first_ts" / "last_ts": epoch seconds or None
	ModelContextWindow *int64   // "model_context_window": None or int

	// quality_cache's fallback when the parse failed.
	Unmeasured           bool // "unmeasured": True
	LastMeasuredScore    any  // "last_measured_score": any JSON value from the old cache
	HasLastMeasuredScore bool
}

type ptQFileOp struct {
	Index int64
	Path  string
	TS    any
}

type ptQToolResult struct {
	Index  int64
	ToolID any
	Size   int64
}

type ptQReminder struct {
	Index int64
	Hash  string
	Size  int64
}

type ptQMessage struct {
	Index       int64
	Role        string
	TextLen     int64
	Substantive bool
}

type ptQDispatch struct {
	Index      int64
	PromptSize int64
	ResultSize int64
}

type ptQDecision struct {
	Index   int64
	Snippet string
}

// ptComputeQualityScore is compute_quality_score(qd, session_id=sessionID)
// in this process's environment ("" stands for None). ok=false: Python might
// compute something else (or raise, or print to stderr); hand the tick off.
func ptComputeQualityScore(qd *ptQualityData, sessionID string, now time.Time) (pyObj, bool) {
	env, ok := ptQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	return env.computeQualityScore(qd, sessionID)
}

// computeQualityScore recovers the port's hand-off panics as ok=false.
func (e *ptQEnv) computeQualityScore(qd *ptQualityData, sessionID string) (res pyObj, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			res, ok = nil, false
		}
	}()
	return e.computeQualityScoreRaw(qd, sessionID), true
}

// ---- detectors -------------------------------------------------------------------------

type ptQPathIdx struct {
	path string
	idx  int64
}

// ptDetectStaleReads is detect_stale_reads: the (path, read index) pairs
// flagged, their count and estimated_waste_tokens.
func ptDetectStaleReads(qd *ptQualityData) (map[ptQPathIdx]bool, int64, int64) {
	writesBy := map[string][]int64{}
	for _, w := range qd.Writes {
		writesBy[w.Path] = append(writesBy[w.Path], w.Index)
	}
	readsBy := map[string][]int64{}
	for _, r := range qd.Reads {
		readsBy[r.Path] = append(readsBy[r.Path], r.Index)
	}
	for _, l := range writesBy {
		sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	}
	for _, l := range readsBy {
		sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	}
	stale := map[ptQPathIdx]bool{}
	var count, waste int64
	for _, r := range qd.Reads {
		pw := writesBy[r.Path]
		if len(pw) == 0 {
			continue
		}
		hasPrior, hasLater := false, false
		var firstLater int64
		for _, w := range pw {
			if w < r.Index {
				hasPrior = true
			}
			if w > r.Index && !hasLater {
				hasLater, firstLater = true, w
			}
		}
		if hasPrior {
			stale[ptQPathIdx{r.Path, r.Index}] = true
			count++
			waste += 2000
			continue
		}
		if !hasLater {
			continue
		}
		if pySubN(pyI(firstLater), pyI(r.Index)).i > 120 {
			laterRead := false
			for _, x := range readsBy[r.Path] {
				if x > r.Index {
					laterRead = true
					break
				}
			}
			if !laterRead {
				stale[ptQPathIdx{r.Path, r.Index}] = true
				count++
				waste += 1000
			}
		}
	}
	return stale, count, waste
}

// ptDetectRereadLoops is detect_reread_loops over the last `window` reads:
// the paths read 3+ times (first-seen order), their count, the excess reads.
func ptDetectRereadLoops(qd *ptQualityData, window int64) ([]string, int64) {
	reads := qd.Reads[pySliceTailStart(len(qd.Reads), window):]
	counts := map[string]int64{}
	var order []string
	for _, r := range reads {
		if _, seen := counts[r.Path]; !seen {
			order = append(order, r.Path)
		}
		counts[r.Path]++
	}
	var paths []string
	var excess int64
	for _, p := range order {
		if c := counts[p]; c >= 3 {
			paths = append(paths, p)
			excess += c - 1
		}
	}
	return paths, excess
}

// ptDetectBloatedResults is detect_bloated_results: the indexes of results of
// 4000+ characters with no substantive assistant message within the next
// 10 entries, their count and estimated_waste_tokens.
func ptDetectBloatedResults(qd *ptQualityData) (map[int64]bool, int64, int64) {
	bloated := map[int64]bool{}
	var count, waste int64
	for _, tr := range qd.ToolResults {
		if tr.Size < 4000 {
			continue
		}
		referenced := false
		for _, m := range qd.Messages {
			if m.Index > tr.Index && m.Role == "assistant" && m.Substantive {
				referenced = true
				break
			}
			if m.Index > pyAddN(pyI(tr.Index), pyI(10)).i {
				break
			}
		}
		if !referenced {
			bloated[tr.Index] = true
			count++
			waste = pyAddN(pyI(waste), pyI(pyTruncInt(pyDivN(pyI(tr.Size), pyFl(4.0)).f))).i
		}
	}
	return bloated, count, waste
}

// ptDetectDuplicates is detect_duplicates: duplicates, estimated_waste_tokens.
func ptDetectDuplicates(qd *ptQualityData) (int64, int64) {
	seen := map[string]bool{}
	var dups, waste int64
	for _, r := range qd.SystemReminders {
		if seen[r.Hash] {
			dups++
			waste = pyAddN(pyI(waste), pyI(pyTruncInt(pyDivN(pyI(r.Size), pyFl(4.0)).f))).i
		} else {
			seen[r.Hash] = true
		}
	}
	return dups, waste
}

// ---- live fill -------------------------------------------------------------------------

// ptSanitizeSessionID is sanitize_session_id for a str.
func ptSanitizeSessionID(sid string) string {
	if sid == "" {
		return "unknown"
	}
	var b strings.Builder
	n := 0
	for _, r := range sid {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
			n++
		}
	}
	if n >= 6 {
		return b.String()
	}
	return "unknown"
}

type ptQLiveFill struct {
	ok     bool
	host   float64 // host_fill_pct
	age    float64 // host_fill_age_s
	tokens *pyNum  // host_live_tokens
}

const ptQMaxLiveFill = 1 << 20

// readLiveFill is the live-fill.json try block of compute_quality_score up
// to the age gate. ok=false: the block raised one of the caught exceptions
// (or the reading is another session's).
func (e *ptQEnv) readLiveFill(sessionID string) ptQLiveFill {
	p := filepath.Join(e.cacheDir, "live-fill.json")
	st, err := os.Stat(p)
	if err != nil {
		return ptQLiveFill{} // exists() False
	}
	if st.Size() > ptQMaxLiveFill {
		ptQFail("live-fill.json too large")
	}
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return ptQLiveFill{} // OSError, UnicodeDecodeError
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		if err == errPyJSONDecode {
			return ptQLiveFill{}
		}
		ptQFail("live-fill.json JSON this port cannot judge")
	}
	live, isObj := v.(pyObj)
	if !isObj {
		ptQFail("live.get on a non-dict escapes compute_quality_score")
	}
	ts, has := pyObjGet(live, "timestamp")
	if !has {
		ts = int64(0)
	}
	var tsSec float64 // live.get("timestamp", 0) / 1000
	switch ts.(type) {
	case nil, string, []any, pyObj:
		return ptQLiveFill{} // TypeError
	}
	tsSec = pyDivN(ptQMustNum(ts), pyI(1000)).f
	nowF := float64(e.now.UnixNano()) / 1e9
	age := float64(nowF - tsSec)
	liveSid := ""
	if v, _ := pyObjGet(live, "session_id"); ptQTruthy(v) {
		liveSid = ptQStr(v)
	}
	if ptSanitizeSessionID(liveSid) != ptSanitizeSessionID(sessionID) {
		return ptQLiveFill{}
	}
	up, has := pyObjGet(live, "used_percentage")
	if !has {
		return ptQLiveFill{} // KeyError
	}
	used, res := pyFloatAny(up)
	if res != pyFloatOK || math.IsInf(used, 0) || math.IsNaN(used) {
		return ptQLiveFill{} // TypeError / ValueError
	}
	host := pyMinN(pyFl(1.0), pyMaxN(pyFl(0.0), pyFl(used/100.0))).f
	var tokens *pyNum
	if lt, _ := pyObjGet(live, "context_tokens"); lt != nil {
		if n, isNum := ptQNumOf(lt); isNum && pyGT(n, pyI(0)) {
			n.float() // an int beyond 2**53 would need exact int/float mixing
			tokens = &n
		}
	}
	return ptQLiveFill{ok: true, host: host, age: age, tokens: tokens}
}

// ---- the score ---------------------------------------------------------------------------

var (
	ptQRHWeights = []struct {
		k string
		w float64
	}{{"context_fill_degradation", 5.0 / 7.0}, {"absolute_waste_tokens", 2.0 / 7.0}}
	ptQSEWeights = []struct {
		k string
		w float64
	}{{"stale_reads", 0.30}, {"bloated_results", 0.30}, {"decision_density", 0.20}, {"agent_efficiency", 0.20}}
	ptQFillWarn = []struct {
		at      float64
		level   string
		message string
	}{{0.85, "CRITICAL", "85% context fill, compact now"}, {0.75, "WARNING", "75% context fill, consider compacting"}}
)

const ptQualityScoreVersion = 3

func ptQNumPtr(n pyNum) *pyNum { return &n }

func ptQDetail(n int64, withN, without string) string {
	if n != 0 {
		return strconv.FormatInt(n, 10) + withN
	}
	return without
}

func (e *ptQEnv) computeQualityScoreRaw(qd *ptQualityData, sessionID string) pyObj {
	window := e.intEnv("TOKEN_OPTIMIZER_QUALITY_WINDOW", 20)
	densityMin := e.intEnv("TOKEN_OPTIMIZER_DENSITY_MIN_MESSAGES", 6)
	if qd.ContextTokens != nil && qd.ContextTokens.isF && (math.IsInf(qd.ContextTokens.f, 0) || math.IsNaN(qd.ContextTokens.f)) {
		ptQFail("non-finite context_tokens")
	}
	totalMessages := int64(len(qd.Messages))

	// 0. Context fill degradation.
	ctxWindow, ctxSource := e.detectContextWindow()
	mcw, mcwSource := ctxWindow, ctxSource
	sessionWindow := qd.ModelContextWindow != nil && *qd.ModelContextWindow != 0
	if sessionWindow {
		mcw, mcwSource = *qd.ModelContextWindow, "session data"
		if mcw > pyExactInt || mcw < -pyExactInt {
			ptQFail("model_context_window beyond 2**53")
		}
	}
	var model *string
	if qd.Model != nil && *qd.Model != "" {
		model = qd.Model
	}
	inferred := false
	if sessionWindow {
		promoted, why, inf := e.promotePlain46Window(model, mcw, qd.ContextTokens)
		inferred = inf
		if why != "" {
			mcw, mcwSource = promoted, why
		}
	}

	cw := e.resolveCompactWindow(model)
	reduced := cw.userOverride && 0 < cw.tokens && cw.tokens < mcw
	fillDen := mcw
	if reduced {
		fillDen = cw.tokens
	}
	effectiveFill := func(share pyNum, tokens *pyNum) pyNum {
		if !reduced || fillDen == 0 {
			return share
		}
		if tokens != nil && pyGT(*tokens, pyI(0)) {
			return pyMinN(pyFl(1.0), pyMaxN(pyFl(0.0), pyDivN(pyFl(tokens.float()), pyI(fillDen))))
		}
		return pyMinN(pyFl(1.0), pyMaxN(pyFl(0.0), pyDivN(pyMulN(share, pyI(mcw)), pyI(fillDen))))
	}

	var fillPct, modelFill *pyNum
	windowContradicted := false
	var hostFill *float64
	var hostAge float64
	var hostLiveTokens *pyNum
	var hostDisagreement any
	fillSource := ""
	if lf := e.readLiveFill(sessionID); lf.ok {
		hostFill, hostAge, hostLiveTokens = &lf.host, lf.age, lf.tokens
		if lf.age < 10 {
			modelFill = ptQNumPtr(pyFl(lf.host))
			fillPct = ptQNumPtr(effectiveFill(*modelFill, lf.tokens))
			fillSource = "host-live"
		}
	}
	if fillPct == nil && qd.ContextTokens != nil && mcw != 0 {
		ct := qd.ContextTokens.float()
		raw := pyDivN(pyFl(ct), pyFl(pyI(mcw).float()))
		windowContradicted = raw.f > 1.0
		modelFill = ptQNumPtr(pyMinN(pyFl(1.0), pyMaxN(pyFl(0.0), raw)))
		fillPct = ptQNumPtr(effectiveFill(*modelFill, ptQNumPtr(pyFl(ct))))
		fillSource = "transcript-tokens"
	}
	if fillPct == nil {
		var parts []pyNum
		for _, m := range qd.Messages {
			parts = append(parts, pyI(m.TextLen))
		}
		total := pySumN(parts...)
		parts = parts[:0]
		for _, r := range qd.ToolResults {
			parts = append(parts, pyI(r.Size))
		}
		total = pyAddN(total, pySumN(parts...))
		parts = parts[:0]
		for _, r := range qd.SystemReminders {
			parts = append(parts, pyI(r.Size))
		}
		total = pyAddN(total, pySumN(parts...))
		est := pyDivN(total, pyI(4))
		if ctxWindow > 0 {
			modelFill = ptQNumPtr(pyMinN(pyFl(1.0), pyDivN(est, pyI(ctxWindow))))
		} else {
			modelFill = ptQNumPtr(pyI(0))
		}
		if fillDen > 0 {
			fillPct = ptQNumPtr(pyMinN(pyFl(1.0), pyDivN(est, pyI(fillDen))))
		} else {
			fillPct = ptQNumPtr(pyI(0))
		}
		fillSource = "char-estimate"
	}
	if modelFill == nil {
		modelFill = fillPct
	}
	if hostFill != nil && qd.ContextTokens != nil && mcw != 0 {
		tok := qd.ContextTokens.float()
		ours := pyMinN(pyFl(1.0), pyMaxN(pyFl(0.0), pyDivN(pyFl(tok), pyFl(pyI(mcw).float()))))
		if math.Abs(float64(ours.f-*hostFill)) > 0.10 {
			hostDisagreement = pyObj{
				{"host_pct", pyRoundN(pyMulN(pyFl(*hostFill), pyI(100)), 1).value()},
				{"computed_pct", pyRoundN(pyMulN(ours, pyI(100)), 1).value()},
				{"window", mcw},
				{"window_source", mcwSource},
			}
			otherMoment := hostLiveTokens != nil && hostLiveTokens.truthy() && tok > 0 &&
				pyGT(pyMaxN(*hostLiveTokens, pyFl(tok)), pyMulN(pyFl(2.0), pyMinN(*hostLiveTokens, pyFl(tok))))
			if fillSource != "host-live" && !otherMoment && hostAge < 300 {
				modelFill = ptQNumPtr(pyFl(*hostFill))
				fillPct = ptQNumPtr(effectiveFill(*modelFill, ptQNumPtr(pyFl(tok))))
				fillSource = "host-stale-override"
			}
		}
	}
	fp, mf := *fillPct, *modelFill

	fillQuality, curveName := ptEstimateQualityWithCurve(mf)
	fillScore := pyMaxN(pyI(0), pyMinN(pyI(100), pyMulN(pyDivN(pyI(fillQuality-76), pyI(98-76)), pyI(100))))

	// 1. Stale reads over the rolling window.
	staleSet, staleCount, staleWaste := ptDetectStaleReads(qd)
	windowReads := qd.Reads[pySliceTailStart(len(qd.Reads), window):]
	var windowStale int64
	staleScore := pyI(100)
	if len(windowReads) > 0 {
		for _, r := range windowReads {
			if staleSet[ptQPathIdx{r.Path, r.Index}] {
				windowStale++
			}
		}
		ratio := pyDivN(pyI(windowStale), pyI(int64(len(windowReads))))
		staleScore = pyMaxN(pyI(0), pyMinN(pyI(100), pySubN(pyI(100), pyMulN(ratio, pyI(100)))))
	}

	// 2. Bloated results over the rolling window.
	bloatedSet, bloatedCount, bloatedWaste := ptDetectBloatedResults(qd)
	windowResults := qd.ToolResults[pySliceTailStart(len(qd.ToolResults), window):]
	var windowBloated int64
	bloatedScore := pyI(100)
	if len(windowResults) > 0 {
		for _, r := range windowResults {
			if bloatedSet[r.Index] {
				windowBloated++
			}
		}
		ratio := pyDivN(pyI(windowBloated), pyI(int64(len(windowResults))))
		bloatedScore = pyMaxN(pyI(0), pyMinN(pyI(100), pySubN(pyI(100), pyMulN(ratio, pyI(300)))))
	}

	// 3. Duplicates (display only).
	dups, dupWaste := ptDetectDuplicates(qd)
	dupScore := pyMaxN(pyI(0), pyMinN(pyI(100), pySubN(pyI(100), pyMulN(pyI(dups), pyI(10)))))

	compactions := qd.Compactions

	// 5. Decision density over the rolling window.
	windowMessages := qd.Messages[pySliceTailStart(len(qd.Messages), window):]
	var substantive int64
	for _, m := range windowMessages {
		if m.Substantive {
			substantive++
		}
	}
	windowMsgCount := int64(len(windowMessages))
	var densityRatio, densityScore pyNum
	if windowMsgCount >= densityMin {
		densityRatio = pyDivN(pyI(substantive), pyI(windowMsgCount))
		densityScore = pyMinN(pyI(100), pyMulN(densityRatio, pyI(200)))
	} else {
		densityRatio = pyI(0)
		if windowMsgCount != 0 {
			densityRatio = pyDivN(pyI(substantive), pyI(windowMsgCount))
		}
		densityScore = pyI(80)
	}

	// 6. Agent efficiency over the rolling window.
	windowDispatches := qd.AgentDispatches[pySliceTailStart(len(qd.AgentDispatches), window):]
	agentScore := pyI(80)
	if len(windowDispatches) > 0 {
		var ps, rs []pyNum
		for _, d := range windowDispatches {
			ps = append(ps, pyI(d.PromptSize))
			rs = append(rs, pyI(d.ResultSize))
		}
		totalPrompt, totalResult := pySumN(ps...), pySumN(rs...)
		if pyGT(totalPrompt, pyI(0)) {
			efficiency := pyFl(0.5)
			if both := pyAddN(totalPrompt, totalResult); pyGT(both, pyI(0)) {
				efficiency = pyDivN(totalResult, both)
			}
			agentScore = pyMinN(pyI(100), pyMulN(efficiency, pyI(150)))
		}
	}

	// 7. Signal-to-noise (diagnostic only).
	var noiseParts, signalParts []pyNum
	for _, r := range qd.SystemReminders {
		noiseParts = append(noiseParts, pyI(r.Size))
	}
	noiseChars := pyAddN(pySumN(noiseParts...), pyMulN(pyI(dupWaste), pyI(4)))
	for _, m := range qd.Messages {
		if m.Substantive {
			signalParts = append(signalParts, pyI(m.TextLen))
		}
	}
	signalChars := pySumN(signalParts...)
	totalChars := pyAddN(signalChars, noiseChars)
	var snrRatio, snrScore pyNum
	if pyGT(totalChars, pyI(0)) {
		snrRatio = pyDivN(signalChars, totalChars)
		snrScore = pyMinN(pyI(100), pyMulN(snrRatio, pyI(125)))
	} else {
		snrScore = pyI(50)
	}

	// 8. Re-reading loops (diagnostic only).
	rereadPaths, rereadExcess := ptDetectRereadLoops(qd, window)

	signals := pyObj{
		{"context_fill_degradation", pyRoundN(fillScore, 1)},
		{"stale_reads", pyRoundN(staleScore, 1)},
		{"bloated_results", pyRoundN(bloatedScore, 1)},
		{"duplicates", pyRoundN(dupScore, 1)},
		{"decision_density", pyRoundN(densityScore, 1)},
		{"agent_efficiency", pyRoundN(agentScore, 1)},
	}
	totalWaste := pyAddN(pyAddN(pyI(staleWaste), pyI(bloatedWaste)), pyI(dupWaste))
	wasteFraction := pyI(0)
	if mcw > 0 {
		wasteFraction = pyDivN(totalWaste, pyMaxN(pyI(mcw), pyI(1)))
	}
	wasteScore := pyMaxN(pyI(0), pyMinN(pyI(100), pySubN(pyI(100), pyMulN(wasteFraction, pyI(1000)))))
	signals = append(signals, pyKV{"absolute_waste_tokens", pyRoundN(wasteScore, 1)})
	sig := func(k string) pyNum {
		v, _ := pyObjGet(signals, k)
		return v.(pyNum)
	}

	var rhParts []pyNum
	for _, w := range ptQRHWeights {
		rhParts = append(rhParts, pyMulN(sig(w.k), pyFl(w.w)))
	}
	resourceHealth := pySumN(rhParts...)

	// The base deficit is attributed to the weighted fill and waste signals.
	fillFloor := pyMulN(pyFl(10.0), pyDivN(pyFl(ptQRHWeights[0].w), pyFl(0.5)))
	worstKey, worstPts, haveWorst := "", pyNum{}, false
	for _, w := range ptQRHWeights {
		pts := pyMulN(pyFl(w.w), pyMaxN(pyFl(0.0), pySubN(pyFl(100.0), sig(w.k))))
		floor := pyFl(3.0)
		if w.k == "context_fill_degradation" {
			floor = fillFloor
		}
		if pyGE(pts, floor) && (!haveWorst || pyGT(pts, worstPts)) {
			worstKey, worstPts, haveWorst = w.k, pts, true
		}
	}
	var topDrag pyObj
	var topDragPoints pyNum
	if haveWorst {
		topDragPoints = pyRoundN(worstPts, 1)
		switch {
		case worstKey == "context_fill_degradation" && windowContradicted:
			topDrag = pyObj{{"key", "context_window_mismatch"},
				{"label", "context window mismatch (tokens exceed the detected window)"}, {"points", topDragPoints.value()}}
		case worstKey == "context_fill_degradation":
			label := strconv.FormatInt(pyRound0(pyMulN(fp, pyI(100))), 10) + "% context fill"
			if reduced {
				label = strconv.FormatInt(pyRound0(pyMulN(mf, pyI(100))), 10) + "% context fill (" +
					strconv.FormatInt(pyRound0(pyMulN(fp, pyI(100))), 10) + "% of the way to auto-compact)"
			}
			topDrag = pyObj{{"key", "context_fill"}, {"label", label}, {"points", topDragPoints.value()}}
		default:
			// Only causes that feed total_waste qualify (first maximum wins).
			causes := []struct {
				k, label string
				waste    int64
			}{{"bloated_results", "bloated tool results", bloatedWaste},
				{"stale_reads", "stale file reads", staleWaste},
				{"duplicates", "repeated system reminders", dupWaste}}
			pick := causes[0]
			for _, c := range causes[1:] {
				if c.waste > pick.waste {
					pick = c
				}
			}
			topDrag = pyObj{{"key", "waste:" + pick.k}, {"label", pick.label}, {"points", topDragPoints.value()}}
		}
	}
	var seParts []pyNum
	for _, w := range ptQSEWeights {
		seParts = append(seParts, pyMulN(sig(w.k), pyFl(w.w)))
	}
	sessionEfficiency := pySumN(seParts...)

	bandName := ptDegradationBand(mf)
	cfdDetail := strconv.FormatInt(pyRound0(pyMulN(fp, pyI(100))), 10) + "% fill, " +
		strings.ToLower(bandName) + " (" + curveName + ")"
	if reduced {
		cfdDetail = strconv.FormatInt(pyRound0(pyMulN(mf, pyI(100))), 10) + "% of model window (" +
			strconv.FormatInt(pyRound0(pyMulN(fp, pyI(100))), 10) + "% of the way to auto-compact), " +
			strings.ToLower(bandName) + " (" + curveName + ")"
	}

	recovery := e.assessCompactionRecovery(qd, sessionID)

	modelOut := "unknown"
	if model != nil {
		modelOut = *model
	}
	var hd any
	if hostDisagreement != nil {
		hd = hostDisagreement
	}
	pathsOut := rereadPaths[:min(len(rereadPaths), 5)]
	if pathsOut == nil {
		pathsOut = []string{}
	}
	densityRatioOut := any(int64(0))
	densityDetail := "No messages"
	if windowMsgCount > 0 {
		densityRatioOut = pyRoundN(densityRatio, 2).value()
		densityDetail = strconv.FormatInt(pyRound0(pyMulN(densityRatio, pyI(100))), 10) + "% substantive (" +
			strconv.FormatInt(windowMsgCount, 10) + " in window)"
	}
	snrRatioOut := any(int64(0))
	snrDetail := "No data"
	if pyGT(totalChars, pyI(0)) {
		snrRatioOut = pyRoundN(snrRatio, 2).value()
		snrDetail = strconv.FormatInt(pyRound0(pyMulN(snrRatio, pyI(100))), 10) + "% signal"
	}
	agentDetail := "No agents used"
	if len(qd.AgentDispatches) > 0 {
		agentDetail = strconv.Itoa(len(qd.AgentDispatches)) + " agent dispatches (" +
			strconv.Itoa(len(windowDispatches)) + " in window)"
	}
	wasteDetail := "No measurable waste"
	if totalWaste.i > 0 {
		wasteDetail = totalWaste.str() + " waste tokens (" +
			pyRoundN(pyMulN(wasteFraction, pyI(100)), 1).str() + "% of window)"
	}
	compactionsDetail := "No compactions"
	if compactions > 0 {
		compactionsDetail = strconv.FormatInt(compactions, 10) + " compaction(s)"
	}
	sv := func(k string) any { return sig(k).value() }

	breakdown := pyObj{
		{"context_fill_degradation", pyObj{
			{"score", sv("context_fill_degradation")},
			{"fill_pct", pyRoundN(pyMulN(fp, pyI(100)), 1).value()},
			{"model_fill_pct", pyRoundN(pyMulN(mf, pyI(100)), 1).value()},
			{"compact_window", cw.tokens},
			{"compact_window_source", cw.source},
			{"compact_window_reduced", reduced},
			{"quality_estimate", fillQuality},
			{"quality_curve", curveName},
			{"model", modelOut},
			{"model_context_window", mcw},
			{"model_context_window_source", mcwSource},
			{"window_contradicted", windowContradicted},
			{"window_inferred_from_tokens", inferred},
			{"host_disagreement", hd},
			{"fill_source", fillSource},
			{"band", bandName},
			{"detail", cfdDetail},
		}},
		{"stale_reads", pyObj{
			{"score", sv("stale_reads")},
			{"count", staleCount},
			{"total_reads", int64(len(qd.Reads))},
			{"window_reads", int64(len(windowReads))},
			{"window_stale", windowStale},
			{"estimated_waste_tokens", staleWaste},
			{"detail", ptQDetail(staleCount, " stale file reads ("+strconv.Itoa(len(windowReads))+" in window)", "No stale reads")},
		}},
		{"bloated_results", pyObj{
			{"score", sv("bloated_results")},
			{"count", bloatedCount},
			{"total_results", int64(len(qd.ToolResults))},
			{"window_results", int64(len(windowResults))},
			{"window_bloated", windowBloated},
			{"estimated_waste_tokens", bloatedWaste},
			{"detail", ptQDetail(bloatedCount, " bloated results ("+strconv.Itoa(len(windowResults))+" in window)", "No bloated results")},
		}},
		{"duplicates", pyObj{
			{"score", sv("duplicates")},
			{"count", dups},
			{"estimated_waste_tokens", dupWaste},
			{"detail", ptQDetail(dups, " duplicate reminders", "No duplicates")},
		}},
		{"compactions", pyObj{
			{"count", compactions},
			{"weighted", true},
			{"detail", compactionsDetail},
		}},
		{"compaction_recovery", pyObj{
			{"status", recovery.status},
			{"score", recovery.score},
			{"detail", ptRecoveryPanelDetail(compactions, recovery)},
		}},
		{"decision_density", pyObj{
			{"score", sv("decision_density")},
			{"substantive_messages", substantive},
			{"total_messages", totalMessages},
			{"window_messages", windowMsgCount},
			{"ratio", densityRatioOut},
			{"detail", densityDetail},
		}},
		{"agent_efficiency", pyObj{
			{"score", sv("agent_efficiency")},
			{"dispatch_count", int64(len(qd.AgentDispatches))},
			{"window_dispatches", int64(len(windowDispatches))},
			{"detail", agentDetail},
		}},
		{"absolute_waste_tokens", pyObj{
			{"score", sv("absolute_waste_tokens")},
			{"total_waste_tokens", totalWaste.i},
			{"waste_fraction", pyRoundN(wasteFraction, 4).value()},
			{"detail", wasteDetail},
		}},
		{"snr", pyObj{
			{"score", pyRoundN(snrScore, 1).value()},
			{"signal_chars", signalChars.i},
			{"noise_chars", noiseChars.i},
			{"ratio", snrRatioOut},
			{"detail", snrDetail},
		}},
		{"reread_loops", pyObj{
			{"count", int64(len(rereadPaths))},
			{"excess_reads", rereadExcess},
			{"paths", pathsOut},
			{"estimated_waste_tokens", pyMulN(pyI(rereadExcess), pyI(2000)).i},
			{"detail", ptQDetail(int64(len(rereadPaths)), " files re-read 3+ times", "No re-reading loops")},
		}},
		{"total_estimated_waste_tokens", totalWaste.i},
	}

	// Tier 1: fill warnings the composite cannot mask.
	var fillWarning any
	for _, t := range ptQFillWarn {
		if pyGE(fp, pyFl(t.at)) {
			fillWarning = pyObj{{"level", t.level}, {"fill_pct", pyRoundN(pyMulN(fp, pyI(100)), 1).value()}, {"message", t.message}}
			break
		}
	}
	tc := qd.ToolCalls
	var toolCallWarning any
	if pyGE(fp, pyFl(0.50)) {
		for _, t := range e.toolCallWarnThresholds() {
			if tc >= t.at {
				toolCallWarning = pyObj{{"level", t.level}, {"tool_calls", tc}, {"message", t.message}}
				break
			}
		}
	}
	var regimeChange any
	if pyGT(fp, pyFl(0.50)) {
		regimeChange = pyObj{{"fill_pct", pyRoundN(pyMulN(fp, pyI(100)), 1).value()},
			{"message", "System prompt erosion accelerating, middle content at highest risk"}}
	}

	multiplier, effective := ptContinuity(compactions, recovery.evidence)
	baseScore := resourceHealth
	resourceHealth = pyMulN(resourceHealth, pyFl(multiplier))
	compactionDrag := pyMulN(baseScore, pySubN(pyI(1), pyFl(multiplier)))
	if pyGE(compactionDrag, pyI(3)) && (topDrag == nil || pyGT(compactionDrag, pyMulN(topDragPoints, pyFl(multiplier)))) {
		topDragPoints = pyRoundN(compactionDrag, 1)
		topDrag = pyObj{{"key", "compactions"}, {"label", "compaction continuity prior"}, {"points", topDragPoints.value()}}
	}
	if qd.Unmeasured {
		var raw any = int64(100)
		if qd.HasLastMeasuredScore {
			raw = qd.LastMeasuredScore
		}
		previous := pyI(100)
		if f, res := pyFloatAny(raw); res == pyFloatOK && !math.IsInf(f, 0) && !math.IsNaN(f) {
			previous = pyFl(f)
		}
		resourceHealth = pyMinN(pyMaxN(pyI(0), previous), pyMulN(pyI(100), pyFl(multiplier)))
	}
	rhRounded := pyRoundN(resourceHealth, 1)
	seRounded := pyRoundN(sessionEfficiency, 1)
	rhGrade := "?"
	if !qd.Unmeasured {
		rhGrade = ptScoreToGrade(pyRound0(resourceHealth))
	}
	seGrade := ptScoreToGrade(pyRound0(sessionEfficiency))

	baseSource := fillSource
	if totalMessages == 0 && qd.ContextTokens == nil && fillSource != "host-live" {
		baseSource = "assumed-empty"
	}
	var topDragOut any
	if topDrag != nil {
		topDragOut = topDrag
	}
	signalsOut := make(pyObj, len(signals))
	for i, kv := range signals {
		signalsOut[i] = pyKV{kv.k, kv.v.(pyNum).value()}
	}
	return pyObj{
		{"score", rhRounded.value()},
		{"measured", !qd.Unmeasured},
		{"continuity", multiplier},
		{"base_score", pyRoundN(baseScore, 1).value()},
		{"effective_compactions", effective},
		{"base_source", baseSource},
		{"grade", rhGrade},
		{"score_version", int64(ptQualityScoreVersion)},
		{"resource_health", rhRounded.value()},
		{"resource_health_grade", rhGrade},
		{"session_efficiency", seRounded.value()},
		{"session_efficiency_grade", seGrade},
		{"compactions", compactions},
		{"recovery_status", recovery.status},
		{"recovery_score", recovery.score},
		{"recovery_evidence", recovery.evidence},
		{"recovery_coverage", recovery.coverage},
		{"top_drag", topDragOut},
		{"signals", signalsOut},
		{"breakdown", breakdown},
		{"fill_warning", fillWarning},
		{"tool_call_warning", toolCallWarning},
		{"regime_change", regimeChange},
		{"tool_calls", tc},
		{"fill_denominator", fillDen},
		{"compact_window", cw.tokens},
		{"compact_window_source", cw.source},
		{"compact_window_reduced", reduced},
		{"model_fill_pct", pyRoundN(pyMulN(mf, pyI(100)), 1).value()},
	}
}
