package main

// ss_compact_pointer.go: _sub_compact_restore_new_session, i.e. the
// once-per-session mark, then measure.compact_restore(session_id,
// new_session_only=True) (continuity.py 1796-1917) on a plain startup: the
// statusline resumable flag and the billed cross-session pointer. Mirrored:
//
//	_checkpoint_work_paths            ssWorkPaths
//	_opening_context_text             ssOpeningContext
//	checkpoint_relevance_score        ssScorer.score (+ _checkpoint_sidecar_doc_tokens,
//	                                  _checkpoint_path_tf, _path_topic_words,
//	                                  _sanitize_sidecar_text, _resume_intent)
//	_write_resumable_flag / _clear_resumable_flag  ssWriteFlag / ssClearFlag
//	_checkpoint_descriptor            ssDescriptor (type gates, then upsDescriptor)
//
// The pointer text is decided before the flag is written.

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	ssRelevanceThreshold   = 0.25 // measure.CHECKPOINT_RELEVANCE_THRESHOLD
	ssRelevanceIDFCap      = 3.0  // _RELEVANCE_IDF_CAP
	ssRelevancePathTFW     = 0.5  // _RELEVANCE_PATH_TF_WEIGHT
	ssRelevancePathTFCap   = 8    // _RELEVANCE_PATH_TF_CAP
	ssRelevanceBonusFloor  = 0.5  // _RELEVANCE_RESUME_BONUS_PRECISION_FLOOR
	ssRelevanceResumeBonus = 0.15 // _RELEVANCE_RESUME_INTENT_BONUS
	ssRelevanceRecencyMin  = 180  // _RELEVANCE_RECENCY_WINDOW_MIN
	ssRelevanceRecency     = 0.05 // _RELEVANCE_RECENCY_BONUS
	ssRelevanceCwdBonus    = 0.10 // _RELEVANCE_CWD_BONUS
	ssPointerMaxAge        = 86400 * time.Second
)

// The relevance knobs measure.py reads from the environment at import time.
var ssRelevanceKnobs = []string{
	"TOKEN_OPTIMIZER_CHECKPOINT_RELEVANCE_THRESHOLD",
	"TOKEN_OPTIMIZER_RELEVANCE_IDF_CAP",
	"TOKEN_OPTIMIZER_RELEVANCE_PATH_TF_WEIGHT",
	"TOKEN_OPTIMIZER_RELEVANCE_PATH_TF_CAP",
	"TOKEN_OPTIMIZER_RELEVANCE_RESUME_BONUS_PRECISION_FLOOR",
}

var ssScaffoldWords = upsSet("retainer", "deliverables", "deliverable", "clients", "client",
	"reports", "report", "references", "reference", "scripts", "script",
	"config", "configs", "src", "lib", "libs",
	"app", "apps", "data", "notes", "note", "file", "files", "docs", "doc",
	"projects", "project", "sessions", "session", "build", "builds",
	"html", "htm", "json", "yaml", "toml", "xml", "csv", "jpeg", "text",
	"brief", "draft", "readme", "index", "summary", "main", "tests", "test",
	"utils", "util", "dist", "temp", "tmp", "cache")

var (
	ssSidecarTagRe       = regexp.MustCompile(`<[A-Za-z/][^<>]*>`)
	ssSidecarSentinels   = []string{"task-notification", "system:", "scheduled task", "[token optimizer]"}
	ssPointerFilenameRe  = mustPy(`^([0-9a-fA-F-]{8,36})-\d{8}-\d{6}-`, 0)
	ssOpeningGenericBase = []string{"Users", "home", ".claude", "projects", "src", "tests", "test", "scripts",
		"memory", "assets", "skills", "commands", "docs", "node_modules", "dist", "lib"}
)

func ssNewSessionStep(c *ssCtx) {
	sidV := c.in["session_id"]
	c.markRan("compact-restore-new-session", sidV)
	if src, has := c.in["source"]; has {
		if s, isStr := src.(string); !isStr || s != "startup" {
			return
		}
	}
	if c.isCompactStart() {
		return
	}
	if !c.restoreBudget() {
		return
	}
	c.out.WriteString(ssNewSessionPointer(c, ssSIDArg(sidV)))
}

// ssNewSessionPointer is compact_restore(sid, new_session_only=True): the
// text it prints (its stderr warning goes to c.Warn).
func ssNewSessionPointer(c *ssCtx, sid string) string {
	e := c.env
	cps := ssCheckpoints(e)
	if len(cps) == 0 {
		return ""
	}
	sidSafe := ""
	if sid != "" {
		sidSafe = ptSanitizeSessionID(sid)
	}
	if e.cwd == "" {
		ptQFail("current directory unknown (Path.cwd() raises)")
	}
	cur := e.cwd
	now := e.localNaive(e.now)
	var cands []ptQCheckpoint
	for _, cp := range cps {
		if sidSafe != "" && sidSafe == ptQCheckpointSession(cp.filename) {
			continue
		}
		if now.Sub(cp.created) > ssPointerMaxAge {
			continue
		}
		cands = append(cands, cp)
	}
	if len(cands) == 0 {
		ssClearFlag(e, sidSafe)
		return ""
	}
	home, ok := ptHome()
	if !ok {
		ptQFail("home dir this port cannot resolve")
	}
	chosen := -1
	if cur != home {
		prefix := cur + string(os.PathSeparator)
	outer:
		for i, cp := range cands {
			for _, p := range ssWorkPaths(e, cp.path) {
				if strings.HasPrefix(p, prefix) {
					chosen = i
					break outer
				}
			}
		}
	}
	best, bestScore := -1, 0.0
	if chosen < 0 {
		for _, k := range ssRelevanceKnobs {
			if _, set := e.env(k); set {
				ptQFail("relevance knob set in the environment")
			}
		}
		opening := ssOpeningContext(cur)
		sc := &ssScorer{e: e, pool: cands, docs: map[string]map[string]bool{}}
		for i, cp := range cands {
			if s := sc.score(opening, cp, cur); s > bestScore {
				best, bestScore = i, s
			}
		}
	}
	target := 0
	relevant := false
	switch {
	case chosen >= 0:
		target, relevant = chosen, true
	case best >= 0:
		target, relevant = best, bestScore >= ssRelevanceThreshold
	}

	latest := -1
	if chosen >= 0 {
		latest = chosen
	} else if best >= 0 && bestScore >= ssRelevanceThreshold {
		latest = best
	}
	text, warn := "", ""
	if latest >= 0 {
		cp := cands[latest]
		about := ""
		if desc := ssDescriptor(e, cp.path); desc != "" {
			about = " (prior work on " + desc + ")"
		}
		short := ""
		if m := pyMatch(ssPointerFilenameRe, cp.filename); m != nil {
			g, _ := ptQGroup(m, 1)
			short = pyHead(g, 8)
		}
		switch {
		case short != "" && (sidSafe == "" || !strings.HasPrefix(sidSafe, short)):
			text = "[Token Optimizer] Cross-session checkpoint (" + short + ")" + about + ": " + cp.path +
				". Not your session's work, load only if resuming that session.\n"
		case short == "":
			warn = "[Token Optimizer] WARNING: checkpoint filename " + upsRepr(cp.filename) + " did not match the expected " +
				"<uuid>-<date>-<time> format; cross-session label cannot name the source session.\n"
			text = "[Token Optimizer] Cross-session checkpoint" + about + ": " + cp.path +
				". Not your session's work, load only if resuming that session.\n"
		default:
			text = "[Token Optimizer] Checkpoint available" + about + ": " + cp.path + ". Load if relevant.\n"
		}
	}
	ssWriteFlag(e, sidSafe, cands[target].path, relevant)
	if warn != "" {
		c.Warn(warn)
	}
	return text
}

// ---- sidecar paths ----------------------------------------------------------------------

// ssPathOf is `mf.get("path") if isinstance(mf, dict) else mf`.
func ssPathOf(item any) any {
	if o, isObj := item.(pyObj); isObj {
		return ptQGet(o, "path", nil)
	}
	return item
}

// ssWorkPaths is _checkpoint_work_paths(path) as the cwd-prefix test reads it:
// only str entries can start with "<cwd>\" (str() of a number, bool or
// container cannot), so the others are left out. A field Python cannot
// iterate raises inside the try: [].
func ssWorkPaths(e *ptQEnv, path string) []string {
	sc := e.readCheckpointSidecar(path)
	mods, ok1 := ssIter(ptQGet(sc, "modified_files", nil))
	reads, ok2 := ssIter(ptQGet(sc, "recent_reads", nil))
	if !ok1 || !ok2 {
		return nil
	}
	var out []string
	for _, mf := range mods {
		if s, isStr := ssPathOf(mf).(string); isStr && s != "" {
			out = append(out, s)
		}
	}
	for _, p := range reads {
		if s, isStr := p.(string); isStr && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ssDescriptor is _checkpoint_descriptor(path): the shapes where Python's
// try/except returns "" are answered here, unusual path lists hand off, the
// rest is upsDescriptor.
func ssDescriptor(e *ptQEnv, path string) string {
	sc := e.readCheckpointSidecar(path)
	if g := ptQGet(sc, "git", nil); ptQTruthy(g) {
		gObj, isObj := g.(pyObj)
		if !isObj {
			return "" // (sc.get("git") or {}).get: AttributeError
		}
		if b := ptQGet(gObj, "branch", nil); ptQTruthy(b) {
			if _, isStr := b.(string); !isStr {
				return "" // .strip() of a non-str
			}
		}
	}
	if t := ptQGet(sc, "topic", nil); ptQTruthy(t) {
		if _, isStr := t.(string); !isStr {
			return ""
		}
	}
	for _, key := range []string{"modified_files", "recent_reads"} {
		v := ptQGet(sc, key, nil)
		if !ptQTruthy(v) {
			continue
		}
		list, isList := v.([]any)
		if !isList {
			ptQFail("descriptor work paths that are not a list")
		}
		for _, item := range list {
			p := item
			if key == "modified_files" {
				p = ssPathOf(item)
			}
			if ptQTruthy(p) {
				if _, isStr := p.(string); !isStr {
					ptQFail("descriptor work path that is not a str")
				}
			}
		}
	}
	return e.upsDescriptor(path)
}

// ---- opening context -----------------------------------------------------------------------

// ssOpeningContext is _opening_context_text(Path.cwd()).
func ssOpeningContext(cwd string) string {
	name := ptQPathName(cwd)
	if name == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(cwd), "localcache") {
		ptQFail("cwd that _unvirtualize_msix_path may remap")
	}
	home, ok := ptHome()
	if !ok {
		ptQFail("home dir this port cannot resolve")
	}
	generic := upsSet(ssOpeningGenericBase...)
	generic[ptQPathName(home)] = true
	generic[strings.TrimLeft(upsEncodeProjectDir(cwd), "-")] = true
	if generic[name] || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return ""
	}
	return strings.NewReplacer("-", " ", "_", " ").Replace(name)
}

// ---- the relevance scorer ---------------------------------------------------------------------

// ssScorer is checkpoint_relevance_score over one candidate pool, with the
// per-path doc tokens computed once (Python recomputes them; same result).
type ssScorer struct {
	e    *ptQEnv
	pool []ptQCheckpoint
	docs map[string]map[string]bool
}

// ssPathSep is one character of _PATH_WORD_SPLIT_RE ([\\/\-_.:\s]).
func ssPathSep(r rune) bool {
	return strings.ContainsRune(`\/-_.:`, r) || isPySpace(r)
}

// ssIsDigit is str.isdigit() for the words the scorer tests.
func ssIsDigit(w string) bool {
	if w == "" {
		return false
	}
	allASCIIDigits := true
	for _, r := range w {
		if r < 0x80 {
			if r < '0' || r > '9' {
				return false
			}
			continue
		}
		allASCIIDigits = false
		if unicode.IsNumber(r) {
			ptQFail("str.isdigit() of a non-ASCII number character")
		}
	}
	return allASCIIDigits
}

// ssPathWords is _path_topic_words(p).
func ssPathWords(p any) []string {
	var out []string
	for _, w := range strings.FieldsFunc(upsLower(upsScalarText(p)), ssPathSep) {
		if upsTopicTokenKept(w) && !ssIsDigit(w) {
			out = append(out, w)
		}
	}
	return out
}

// ssSanitizeSidecar is _sanitize_sidecar_text(v) (limit 400).
func ssSanitizeSidecar(v any) string {
	text := ssSidecarTagRe.ReplaceAllString(upsScalarText(v), " ")
	for _, s := range ssSidecarSentinels {
		text = strings.ReplaceAll(text, s, " ")
	}
	return upsSafeRecovered(text, 400)
}

// doc is _checkpoint_sidecar_doc_tokens(path); a field Python cannot
// iterate raises and the scorer's except makes it the empty set.
func (s *ssScorer) doc(path string) map[string]bool {
	if d, ok := s.docs[path]; ok {
		return d
	}
	d := ssDocTokens(s.e, path)
	s.docs[path] = d
	return d
}

func ssDocTokens(e *ptQEnv, path string) map[string]bool {
	sc := e.readCheckpointSidecar(path)
	parts := []string{ssSanitizeSidecar(ptQGet(sc, "active_task", nil)), ssSanitizeSidecar(ptQGet(sc, "topic", nil)),
		ssSanitizeSidecar(ptQGet(sc, "active_plan", nil))}
	decs, ok := ssIter(ptQGet(sc, "decisions", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, d := range decs {
		parts = append(parts, ssSanitizeSidecar(d))
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	doc := strings.Join(kept, "\n")
	tokens := map[string]bool{}
	if pyStrip(doc) != "" {
		tokens = upsTopicTokens(doc, nil)
	}
	mods, ok := ssIter(ptQGet(sc, "modified_files", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, mf := range mods {
		if p := ssPathOf(mf); ptQTruthy(p) {
			for _, w := range ssPathWords(p) {
				tokens[w] = true
			}
		}
	}
	reads, ok := ssIter(ptQGet(sc, "recent_reads", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, r := range reads {
		if ptQTruthy(r) {
			for _, w := range ssPathWords(r) {
				tokens[w] = true
			}
		}
	}
	return tokens
}

// ssPathTF is _checkpoint_path_tf(path) ({} when Python's loop raises).
func ssPathTF(e *ptQEnv, path string) map[string]int {
	sc := e.readCheckpointSidecar(path)
	tf := map[string]int{}
	count := func(p any) {
		seen := map[string]bool{}
		for _, w := range ssPathWords(p) {
			if !seen[w] {
				seen[w] = true
				tf[w]++
			}
		}
	}
	mods, ok := ssIter(ptQGet(sc, "modified_files", nil))
	if !ok {
		return map[string]int{}
	}
	for _, mf := range mods {
		if p := ssPathOf(mf); ptQTruthy(p) {
			count(p)
		}
	}
	reads, ok := ssIter(ptQGet(sc, "recent_reads", nil))
	if !ok {
		return map[string]int{}
	}
	for _, r := range reads {
		if ptQTruthy(r) {
			count(r)
		}
	}
	return tf
}

// ssResumeIntent is _resume_intent(text).
func ssResumeIntent(text string) bool {
	intent, pt, _ := upsResumeRegexps()
	if pyCaseRisky(text) || pyUnicodeRisky(text) {
		ptQFail("opening text the resume-cue regexes may read differently")
	}
	for _, cue := range []string{"继续", "이어서", "계속", "続ける"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return pySearch(intent, text) != nil || pySearch(pt, text) != nil
}

// ssPySum is sum() of floats as CPython 3.12+ computes it (Neumaier
// compensation), over the terms in sorted-token order: Python iterates a set
// in hash order, which compensation makes all but order-free.
func ssPySum(xs []float64) float64 {
	f, c := 0.0, 0.0
	for _, x := range xs {
		t := f + x
		if math.Abs(f) >= math.Abs(x) {
			c += (f - t) + x
		} else {
			c += (x - t) + f
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f += c
	}
	return f
}

func ssSortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// score is checkpoint_relevance_score(text, cp.path, pool=candidates, cwd=cwd).
func (s *ssScorer) score(text string, cp ptQCheckpoint, cwd string) float64 {
	st, err := os.Stat(cp.path)
	if err != nil || !st.Mode().IsRegular() {
		return 0
	}
	doc := s.doc(cp.path)
	prompt := map[string]bool{}
	for t := range upsTopicTokens(text, upsResumeTopicStopwords) {
		if !strings.ContainsAny(t, `\/-_.:`) {
			prompt[t] = true
			continue
		}
		for _, w := range strings.FieldsFunc(t, ssPathSep) {
			if !upsResumeTopicStopwords[w] && upsTopicTokenKept(w) && !ssIsDigit(w) && !ssScaffoldWords[w] {
				prompt[w] = true
			}
		}
	}

	content, precision := 0.0, 0.0
	if len(prompt) > 0 && len(doc) > 0 {
		df := map[string]int{}
		for _, p := range s.pool {
			for t := range s.doc(p.path) {
				df[t]++
			}
		}
		n := len(s.pool)
		idf := func(t string) float64 {
			return math.Min(math.Log(float64(n+1)/float64(df[t]+1))+1.0, ssRelevanceIDFCap)
		}
		hits := map[string]bool{}
		for t := range prompt {
			if doc[t] && !ssScaffoldWords[t] {
				hits[t] = true
			}
		}
		tf := ssPathTF(s.e, cp.path)
		pw := func(t string) float64 {
			v := tf[t]
			if v <= 0 {
				return 1.0
			}
			return 1.0 + ssRelevancePathTFW*float64(min(v, ssRelevancePathTFCap))
		}
		var mp, pwt, md, dw []float64
		for _, t := range ssSortedKeys(hits) {
			mp = append(mp, idf(t))
			md = append(md, idf(t)*pw(t))
		}
		for _, t := range ssSortedKeys(prompt) {
			pwt = append(pwt, idf(t))
		}
		for _, t := range ssSortedKeys(doc) {
			dw = append(dw, idf(t)*pw(t))
		}
		matchedPlain := ssPySum(mp)
		promptWeight := ssPySum(pwt)
		if promptWeight == 0 {
			promptWeight = 1.0
		}
		matchedDoc := ssPySum(md)
		docWeight := ssPySum(dw)
		if docWeight == 0 {
			docWeight = 1.0
		}
		precision = matchedPlain / promptWeight
		recall := matchedDoc / docWeight
		if precision+recall > 0 {
			content = 2 * precision * recall / (precision + recall)
		}
	}
	score := content
	if content > 0 {
		if ssResumeIntent(text) {
			score += ssRelevanceResumeBonus * (ssRelevanceBonusFloor + (1.0-ssRelevanceBonusFloor)*precision)
		}
		ageMin := (ptQEpoch(s.e.now) - ptQEpoch(st.ModTime())) / 60
		if 0 <= ageMin && ageMin < ssRelevanceRecencyMin {
			score += ssRelevanceRecency
		}
	}
	if cwd != "" && upsInProject(s.e.readCheckpointSidecar(cp.path), cwd) {
		score += ssRelevanceCwdBonus
	}
	return math.Min(score, 1.0)
}

// ---- the resumable flag ------------------------------------------------------------------------

// ssFlagPath is _resumable_flag_path(sid) ("" for None).
func ssFlagPath(e *ptQEnv, sid string) string {
	if sid == "" {
		return ""
	}
	safe := ssSafeFlagName(sid)
	if safe == "" {
		return ""
	}
	return filepath.Join(e.cacheDir, "resumable-"+safe+".json")
}

// ssWriteFlag is _write_resumable_flag(sid, path, relevant) (best effort).
func ssWriteFlag(e *ptQEnv, sid, cpPath string, relevant bool) {
	p := ssFlagPath(e, sid)
	if p == "" {
		return
	}
	if err := pyMkdir(e.cacheDir, 0o777); err != nil {
		return
	}
	payload := pyDumps(pyObj{{"checkpoint", cpPath}, {"ts", int64(ptQEpoch(time.Now()) * 1000)}, {"relevant", relevant}}, true, false)
	tmp := p + ".tmp" // with_suffix(".json.tmp") on resumable-<safe>.json
	if err := os.WriteFile(tmp, []byte(payload), 0o666); err != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

// ssClearFlag is _clear_resumable_flag(sid): unlink(missing_ok=True), errors
// ignored (a directory is never removed: unlink refuses it).
func ssClearFlag(e *ptQEnv, sid string) {
	p := ssFlagPath(e, sid)
	if p == "" {
		return
	}
	if li, err := os.Lstat(p); err != nil || li.IsDir() {
		return
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
}
