package main

// pt_quality_capture.go: continuity.compact_capture for the PostToolUse tick
// (slice B4f of posttool-spec.md section 13): the progressive, quality and
// milestone checkpoints a due quality tick can take. Hook-supplied transcript
// path only (the _trusted_transcript branch belongs to other callers).
//
// compactCapture runs in two modes over the same code: dry builds every
// string it would write (so anything this port cannot judge hands the tick to
// Python before a single write happens) and exec does the writes, the git
// spawn, the cleanups and the event.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var ptQTriggerAllowedRe = mustPy(`^[a-z0-9][a-z0-9-]{0,31}$`, 0)

type ptQCaptureArgs struct {
	transcript   string
	sessionID    string // "" is None
	trigger      string
	cwd          string // "" is None
	fillPct      any    // nil is None
	qualityScore any    // nil is None
	cache        pyObj  // dry: the quality cache file as it would be on disk
	parseCold    bool   // a cold quality cache is scored from the transcript (pf_cold.go) instead of handing off
	// resolveMissing: a transcript path that does not exist yet resolves like Path.resolve()
	// and takes the placeholder checkpoint (Stop, st_capture.go) instead of handing off.
	resolveMissing bool
}

// ptQSanitizeTrigger is _sanitize_trigger(trigger) for a str.
func ptQSanitizeTrigger(trigger string) string {
	if pyMatch(ptQTriggerAllowedRe, trigger) == nil {
		return "auto"
	}
	return trigger
}

// confineTranscriptPath is _confine_transcript_path(path): the resolved path,
// or ok=false for None.
func (e *ptQEnv) confineTranscriptPath(p string) (string, bool) {
	return e.confineTranscriptPathOpt(p, false)
}

// confineTranscriptPathOpt is confineTranscriptPath; missingOK resolves a path
// that does not exist yet the way Path.resolve() does (ptQResolveMissing,
// st_capture.go) instead of handing the call off.
func (e *ptQEnv) confineTranscriptPathOpt(p string, missingOK bool) (string, bool) {
	if strings.HasPrefix(p, "~") {
		ptQFail("transcript path with ~ (expanduser)")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		ptQFail("transcript path that does not resolve")
	}
	if li, err := os.Lstat(abs); err == nil && li.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !missingOK || !errors.Is(err, fs.ErrNotExist) {
			ptQFail("transcript path that does not resolve")
		}
		resolved = ptQResolveMissing(abs)
	}
	root, err := filepath.EvalSymlinks(filepath.Join(e.claudeDir, "projects"))
	if err != nil {
		if !os.IsNotExist(err) {
			ptQFail("projects directory that does not resolve")
		}
		// Path.resolve() of a missing directory is the normalised path.
		root = filepath.Join(e.claudeDir, "projects")
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolved, true
}

// ptQRedactDeep is credential_patterns.redact_credentials_deep(value): every
// string redacted once per call, containers rebuilt. A dict key that changes
// under redaction hands off (Python rebuilds the dict with the new key).
func ptQRedactDeep(v any) any {
	memo := map[string]string{}
	red := func(s string) string {
		if r, ok := memo[s]; ok {
			return r
		}
		r := ptQRedactIngest(s)
		memo[s] = r
		return r
	}
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			return red(t)
		case pyObj:
			out := make(pyObj, len(t))
			for i, kv := range t {
				if red(kv.k) != kv.k {
					ptQFail("dict key changed by redaction")
				}
				out[i] = pyKV{kv.k, walk(kv.v)}
			}
			return out
		case []any:
			out := make([]any, len(t))
			for i, it := range t {
				out[i] = walk(it)
			}
			return out
		case []string:
			out := make([]any, len(t))
			for i, it := range t {
				out[i] = red(it)
			}
			return out
		case pyNum:
			return t.value()
		}
		return x
	}
	return walk(v)
}

// ptQJSONVal normalises a value for json output (pyNum -> int/float).
func ptQJSONVal(v any) any {
	if n, ok := v.(pyNum); ok {
		return n.value()
	}
	return v
}

func ptQFmt1f(n pyNum) string {
	f := n.float()
	if f != f || f-f != 0 {
		ptQFail("format of a non-finite float")
	}
	return strconv.FormatFloat(f, 'f', 1, 64)
}

// snapshotDir is measure.SNAPSHOT_DIR (the directory of TRENDS_DB).
func (e *ptQEnv) snapshotDir() string {
	db, ok := e.trendsDB()
	if !ok {
		ptQFail("snapshot dir does not resolve")
	}
	return filepath.Dir(db)
}

// readArchiveManifest is the manifest.jsonl read of compact_capture.
func (e *ptQEnv) readArchiveManifest(sid string) []pyObj {
	dir := filepath.Join(e.snapshotDir(), "tool-archive", sid)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	path := filepath.Join(dir, "manifest.jsonl")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil // OSError: archive_entries = []
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	if !utf8.Valid(data) {
		ptQFail("archive manifest that is not UTF-8 (UnicodeDecodeError is not caught)")
	}
	var entries []pyObj
	for _, line := range ptQUniversalLines(data) {
		s := pyStrip(string(line))
		if s == "" {
			continue
		}
		v, err := pyJSONLoads(s)
		if err != nil {
			if err == errPyJSONUnsure {
				ptQFail("manifest JSON this port cannot judge")
			}
			continue
		}
		if d, ok := v.(pyObj); ok {
			entries = append(entries, d)
		}
	}
	return entries
}

// compactCapture is continuity.compact_capture(transcript_path=..., session_id=...,
// trigger=..., cwd=..., fill_pct=..., quality_score=...): the checkpoint path,
// or "" for None.
func (e *ptQEnv) compactCapture(a ptQCaptureArgs, dry bool) string {
	trigger := ptQSanitizeTrigger(a.trigger)
	dir := e.checkpointDir()
	if !dry {
		_ = os.MkdirAll(dir, 0o777)
	}
	now := e.now
	if !dry {
		now = time.Now()
	}
	if _, set := e.env("TZ"); set {
		ptQFail("TZ changes the C runtime's local time")
	}
	ln := now.In(time.Local)
	ts := ln.Format("2006-01-02T15:04:05-0700")
	tsFile := ln.Format("20060102-150405") + "-u" + ptQRandHex(8)

	filePath, ok := e.confineTranscriptPathOpt(a.transcript, a.resolveMissing)
	if !ok {
		return ""
	}
	triggerSuffix := ""
	if trigger != "" && trigger != "auto" {
		triggerSuffix = "-" + trigger
	}
	fmtFill := func(fill any) string {
		if fill == nil {
			return ""
		}
		return " | Fill: " + ptQFmt0f(ptQMustNum(fill)) + "%"
	}
	fmtQuality := func(q any) string {
		if q == nil {
			return ""
		}
		return " | Quality: " + ptQFmt1f(ptQMustNum(q))
	}

	if !ptQExists(filePath) {
		sid := ptSanitizeSessionID(a.sessionID)
		cpPath := filepath.Join(dir, sid+"-"+tsFile+triggerSuffix+".md")
		content := "# Session State Checkpoint\nGenerated: " + ts + " | Trigger: " + trigger +
			fmtFill(a.fillPct) + fmtQuality(a.qualityScore) + " | Note: No transcript data available\n"
		if dry {
			return cpPath
		}
		if !e.writeCheckpointAtomic(cpPath, content) {
			return ""
		}
		trig := trigger
		if trig == "" {
			trig = "auto"
		}
		e.appendCheckpointEvent(false, sid, trig, cpPath, a.fillPct, a.qualityScore, true, false)
		return cpPath
	}

	if !e.skipRedactGuard && (customRedactionInPlay() || !ptRedactStatusSure()) {
		ptQFail("custom redaction or an unwritable redaction status: " + ptRedactStatusWhy())
	}
	if !dry && e.redactStatus != nil {
		e.redactStatus()
	}
	state, ok := e.extractSessionState(filePath)
	if !ok || len(state) == 0 {
		return ""
	}
	sidSrc := a.sessionID
	if sidSrc == "" {
		sidSrc = ptQStemOf(filePath)
	}
	prevTask := ptQPreviousTaskState(dir, ptSanitizeSessionID(sidSrc))
	task, _ := ptQOr(ptQGet(state, "task_state", nil), pyObj{}).(pyObj)
	task = pyObjSet(task, "user_constraints", ptQListOrEmpty(ptQMergeConstraints(
		ptQGet(task, "user_constraints", nil), ptQGet(prevTask, "user_constraints", nil))))
	if !ptQTruthy(ptQGet(task, "current_direction", nil)) {
		task = pyObjSet(task, "current_direction", ptQOr(ptQGet(prevTask, "current_direction", nil), []any{}))
	}
	state = pyObjSet(state, "task_state", task)
	state = ptQRedactDeep(state).(pyObj)

	sid := ptSanitizeSessionID(sidSrc)

	// quality summary
	var qs pyObj
	qualityMeasured := true
	fillPct, qualityScore := a.fillPct, a.qualityScore
	var cached pyObj
	if dry {
		cached = a.cache
	} else {
		cached = ptQReadQualityCache(e.cachePathFor(filePath))
	}
	if len(cached) == 0 || ptQGet(cached, "score", nil) == nil {
		if !a.parseCold {
			ptQFail("cold quality cache: compact_capture would parse the transcript")
		}
		cached = e.coldQualitySummary(filePath)
	}
	qs = cached
	if qualityScore == nil {
		qualityScore = ptQGet(qs, "score", nil)
	}
	failed := false // an AttributeError inside Python's try block
	if fillPct == nil {
		var cfd pyObj
		if v, has := pyObjGet(qs, "breakdown"); has {
			b, isObj := v.(pyObj)
			if !isObj {
				failed = true
			} else if c, has := pyObjGet(b, "context_fill_degradation"); has {
				if cfd, isObj = c.(pyObj); !isObj {
					failed = true
				}
			}
		}
		if !failed {
			fillPct = ptQGet(cfd, "fill_pct", nil)
		}
	}
	if !failed {
		qualityMeasured = ptQGet(qs, "measured", nil) != false
	} else {
		qs = nil // an AttributeError in Python's try block
	}
	if len(qs) > 0 {
		qs = ptQRedactDeep(qs).(pyObj)
	}

	var gitBranch, gitSHA *string
	if !dry {
		gitBranch, gitSHA = ptQGitState(a.cwd)
	}
	gitLine := ""
	if gitBranch != nil || gitSHA != nil {
		b, s := "?", "?"
		if gitBranch != nil {
			b = *gitBranch
		}
		if gitSHA != nil {
			s = *gitSHA
		}
		gitLine = " | Git: " + b + "@" + s
	}

	entries := e.readArchiveManifest(sid)
	var pointers []any
	last := entries
	if len(last) > 10 {
		last = last[len(last)-10:]
	}
	for _, en := range last {
		pointers = append(pointers, ptQStr(ptQGet(en, "tool_name", "?"))+":"+ptQStr(ptQGet(en, "tool_use_id", "?")))
	}
	pointers = ptQListOrEmpty(ptQRedactDeep(pointers).([]any))
	if ts2, ok := ptQGet(state, "task_state", nil).(pyObj); ok {
		state = pyObjSet(state, "task_state", pyObjSet(ts2, "archive_pointers", pointers))
	}

	sections := ptQCheckpointSections(state, qs, entries)
	budget := e.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_RENDER_BUDGET", 12000)
	body := ptQRenderCheckpointSections(sections, budget)
	lines := []string{"# Session State Checkpoint",
		"Generated: " + ts + " | Trigger: " + trigger + fmtFill(fillPct) + fmtQuality(qualityScore) + gitLine, ""}
	if body != "" {
		lines = append(lines, body)
	}
	for i := range lines {
		lines[i] = ptQStripANSI(lines[i])
	}
	content := strings.Join(lines, "\n") + "\n"
	cpPath := filepath.Join(dir, sid+"-"+tsFile+triggerSuffix+".md")

	currentStep, _ := ptQGet(state, "current_step", nil).(pyObj)
	lastUser := ptQNeedStr(ptQGet(currentStep, "last_user", ""), "last_user")
	lastAssistant := ptQNeedStr(ptQGet(currentStep, "last_assistant", ""), "last_assistant")
	pairsOf := func(key string, k1, k2 string) []any {
		var out []any
		for _, it := range ptQOrList(ptQGet(state, key, nil)) {
			p, ok := it.([]any)
			if !ok || len(p) != 2 {
				ptQFail(key + " entry that is not a pair")
			}
			out = append(out, pyObj{{k1, p[0]}, {k2, p[1]}})
		}
		return ptQListOrEmpty(out)
	}
	var modified []any
	for _, it := range ptQOrList(ptQGet(state, "active_files", nil)) {
		p, ok := it.([]any)
		if !ok || len(p) != 3 {
			ptQFail("active_files entry that is not a triple")
		}
		modified = append(modified, pyObj{{"path", p[0]}, {"action", p[1]}, {"range", p[2]}})
	}
	var activeTask, continuation any
	if lastUser != "" {
		activeTask = lastUser
	}
	if lastAssistant != "" {
		continuation = pyHead(lastAssistant, 500)
	}
	var qsAny any
	if qs != nil {
		qsAny = qs
	}
	sidecar := pyObj{
		{"version", int64(2)},
		{"generated", ts},
		{"trigger", trigger},
		{"fill_pct", ptQJSONVal(fillPct)},
		{"quality_score", ptQJSONVal(qualityScore)},
		{"quality", qsAny},
		{"session_id", sid},
		{"git", pyObj{{"branch", ptQOptStr(gitBranch)}, {"sha", ptQOptStr(gitSHA)}}},
		{"active_task", activeTask},
		{"active_plan", ptQGet(state, "active_plan", nil)},
		{"todos", pairsOf("todos", "content", "status")},
		{"modified_files", ptQListOrEmpty(modified)},
		{"recent_reads", ptQListOrEmpty(ptQOrList(ptQGet(state, "recent_reads", nil)))},
		{"decisions", ptQGet(state, "decisions", []any{})},
		{"open_questions", ptQGet(state, "open_questions", []any{})},
		{"error_context", pairsOf("error_context", "error", "fix")},
		{"agent_state", pairsOf("agent_state", "type", "desc")},
		{"continuation", continuation},
		{"task_state", ptQGet(state, "task_state", nil)},
	}
	sidecarJSON := pyDumpsIndent(sidecar, true)

	if dry {
		e.cleanupCheckpoints(true)
		e.cleanupQualityCache(true)
		e.rotateCheckpointEvents(true)
		return cpPath
	}
	if !e.writeCheckpointAtomic(cpPath, content) {
		return ""
	}
	_ = e.writeCheckpointAtomic(strings.TrimSuffix(cpPath, filepath.Ext(cpPath))+".json", sidecarJSON)
	e.cleanupCheckpoints(false)
	e.cleanupQualityCache(false)
	e.rotateCheckpointEvents(false)
	var evScore any
	if qualityMeasured {
		evScore = qualityScore
	}
	trig := trigger
	if trig == "" {
		trig = "auto"
	}
	e.appendCheckpointEvent(false, sid, trig, cpPath, fillPct, evScore, false, !qualityMeasured)
	return cpPath
}

func ptQOptStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
