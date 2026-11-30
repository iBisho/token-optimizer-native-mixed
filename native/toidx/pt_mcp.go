package main

// pt_mcp.go: MCP results of 4096+ characters (archive_result's MCP branch):
// the archive tripwire (_measure.mcp_archive_tripwire.decide / record), the
// re-fetch fingerprint (refetch_fingerprint.tool_fingerprint), the built-in
// exemptions, and the updatedMCPToolOutput replacement (structured preview,
// footer, savings_events row, archive_verify verify/record).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
)

var ptMCPDefaultExempt = []string{"mcp__context7__query-docs", "mcp__octocode__githubGetFileContent",
	"mcp__octocode__localGetFileContent", "mcp__github__get_file_contents", "mcp__deepwiki__read_wiki_contents"}

var ptLiveStatePatterns = []string{"mcp__*chrome*__*", "mcp__*playwright*__*", "mcp__*puppeteer*__*", "mcp__*browser*__*",
	"mcp__*browse*__*", "mcp__*chromium*__*", "mcp__*devtools*__*", "mcp__*computer?use*__*", "mcp__*computeruse*__*",
	"mcp__*__*chrome*", "mcp__*__*playwright*", "mcp__*__*puppeteer*", "mcp__*__*browser*", "mcp__*__*browse*",
	"mcp__*__*chromium*", "mcp__*__*devtools*", "mcp__*__*computer?use*", "mcp__*__*computeruse*",
	"mcp__*__*screenshot*", "mcp__*__*snapshot*", "mcp__*__*page_state*"}

// ptGlobMatch is fnmatch.fnmatchcase for patterns made of literals, * and ?.
func ptGlobMatch(name, pat string) bool {
	n, p := []rune(name), []rune(pat)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		for j < len(p) {
			switch p[j] {
			case '*':
				for k := i; k <= len(n); k++ {
					if match(k, j+1) {
						return true
					}
				}
				return false
			case '?':
				if i >= len(n) {
					return false
				}
			default:
				if i >= len(n) || n[i] != p[j] {
					return false
				}
			}
			i++
			j++
		}
		return i == len(n)
	}
	return match(0, 0)
}

// ptFnmatch is fnmatch.fnmatch (normcase on both sides); ok=false when the
// case mapping is uncertain.
func ptFnmatch(name, pat string) (bool, bool) {
	if pyCaseRisky(name) {
		return false, false
	}
	return ptGlobMatch(ptNormcase(name), ptNormcase(pat)), true
}

// ptSettingsMayName: the settings.json env block may name key (or holds a
// \u escape that could spell it).
func ptSettingsMayName(key string) bool {
	home, ok := ptClaudeHome()
	if !ok {
		return true
	}
	data, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		return !os.IsNotExist(err)
	}
	return bytes.Contains(data, []byte(key)) || bytes.Contains(data, []byte(`\u`))
}

// ptMCPExempt is _is_archive_exempt for the built-in list; ok=false when a
// user list (or a defaults switch) may be configured.
func ptMCPExempt(tool string) (bool, bool) {
	for _, k := range []string{"TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS", "TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_DEFAULTS"} {
		if pyStrip(os.Getenv(k)) != "" || ptSettingsMayName(k) {
			ptHandOff("mcp_exempt_config")
			return false, false
		}
	}
	for _, p := range ptMCPDefaultExempt {
		m, ok := ptFnmatch(tool, p)
		if !ok {
			return false, false
		}
		if m {
			return true, true
		}
	}
	return false, true
}

// ptLiveState is refetch_fingerprint.is_live_state_tool; ok=false when the
// user list may be configured or the case mapping is uncertain.
func ptLiveState(tool string) (bool, bool) {
	const env = "TOKEN_OPTIMIZER_LIVE_STATE_TOOLS"
	if pyStrip(os.Getenv(env)) != "" || ptSettingsMayName(env) {
		ptHandOff("mcp_live_state_config")
		return false, false
	}
	if pyCaseRisky(tool) {
		return false, false
	}
	name := strings.ToLower(tool)
	for _, p := range ptLiveStatePatterns {
		m, ok := ptFnmatch(name, p)
		if !ok {
			return false, false
		}
		if m {
			return true, true
		}
	}
	return false, true
}

// ptToolFingerprint is refetch_fingerprint.tool_fingerprint.
func ptToolFingerprint(tool string, toolInput any) string {
	args := pyDumps(toolInput, false, true)
	sum := sha256.Sum256([]byte(tool + "\x00" + args))
	return hex.EncodeToString(sum[:])[:16]
}

var (
	ptMCPOnce                  sync.Once
	ptMCPHeadingRe, ptMCPKeyRe *regexp2.Regexp
)

func ptMCPRegex() bool {
	ptMCPOnce.Do(func() {
		ptMCPHeadingRe, _ = pyCompile(`^#{1,6}\s+\S`, 0)
		ptMCPKeyRe, _ = pyCompile(`^"([^"\\]{1,80})"\s*:`, 0)
	})
	return ptMCPHeadingRe != nil && ptMCPKeyRe != nil
}

// ptBreaksCluster is archive_result._breaks_cluster on runes; ok=false when
// a character involved is one whose class may differ between Unicode versions.
func ptBreaksCluster(rs []rune, end int) (bool, bool) {
	prev := rs[end-1]
	nxt, have := rune(0), end < len(rs)
	if have {
		nxt = rs[end]
		if pyreVersionRiskyRune(nxt) || !ptRuneStable(nxt) {
			return false, false
		}
	}
	if prev == 0x200D || (have && nxt == 0x200D) {
		return true, true
	}
	if ptIsExtend(nxt, have) {
		return true, true
	}
	if ptIsRI(prev) {
		run := 0
		for i := end - 1; i >= 0 && ptIsRI(rs[i]); i-- {
			run++
		}
		if run%2 == 1 {
			return true, true
		}
	}
	return false, true
}

// ptStructuredPreview is mcp_archive_tripwire.structured_preview(text,
// breaks_cluster=_breaks_cluster).
func ptStructuredPreview(text string) (string, bool) {
	const limit = 3500
	rs := []rune(text)
	if len(rs) <= limit {
		return text, true
	}
	var headings []string
	seen := map[string]bool{}
	for _, line := range pySplitlines(string(rs[:min(131072, len(rs))])) {
		line = pyStrip(line)
		if pyMatch(ptMCPHeadingRe, line) != nil {
			h := pyHead(line, 120)
			headings = append(headings, h)
			seen[h] = true
		} else if m := pyMatch(ptMCPKeyRe, line); m != nil {
			k, _, _, _ := pyreGroup(m, 1)
			if !seen[k] {
				headings = append(headings, k)
				seen[k] = true
			}
		}
	}
	outline := pyHead(strings.Join(headings, "\n"), min(1000, limit/3))
	prefix := ""
	if outline != "" {
		prefix = "\n\n[Outline]\n" + outline
	}
	sep := "\n\n[... middle omitted ...]\n\n"
	remaining := max(0, limit-pyStrLen(prefix)-pyStrLen(sep))
	head := remaining * 2 / 3
	tail := remaining - head
	tailStart := len(rs) - tail
	for head > 0 {
		b, ok := ptBreaksCluster(rs, head)
		if !ok {
			return "", false
		}
		if !b {
			break
		}
		head--
	}
	for tailStart < len(rs) {
		b, ok := ptBreaksCluster(rs, tailStart)
		if !ok {
			return "", false
		}
		if !b {
			break
		}
		tailStart++
	}
	return string(rs[:head]) + prefix + sep + string(rs[tailStart:]), true
}

// ptDetectOutputType is archive_result._detect_output_type; ok=false when
// json.loads' verdict is not certain here.
func ptDetectOutputType(text string) (string, bool) {
	st := pyStrip(text)
	if strings.HasPrefix(st, "{") || strings.HasPrefix(st, "[") {
		_, err := pyJSONLoads(pyHead(st, 100_000))
		if err == nil {
			return "json", true
		}
		if err == errPyJSONUnsure {
			return "", false
		}
	}
	lines := pySplitlines(pyHead(st, 16_384))
	lines = lines[:min(50, len(lines))]
	if len(lines) > 5 {
		paths := 0
		for _, ln := range lines {
			if strings.ContainsAny(ln, `/\`) {
				paths++
			}
		}
		if float64(paths) > float64(len(lines))*0.6 {
			return "paths", true
		}
		for _, ln := range lines {
			if s := pyStrip(ln); s != "" && strings.Trim(s, "-=| +") == "" {
				return "table", true
			}
		}
	}
	return "text", true
}

// ---- tripwire ----------------------------------------------------------------

var ptTripwireDDL = []string{
	"CREATE TABLE IF NOT EXISTS mcp_archive_net_observations " +
		"(tool TEXT NOT NULL, session TEXT NOT NULL, archive_id TEXT NOT NULL, " +
		"created REAL NOT NULL, saved INTEGER NOT NULL, PRIMARY KEY(session, archive_id))",
	"CREATE INDEX IF NOT EXISTS mcp_archive_net_observations_tool_time " +
		"ON mcp_archive_net_observations(tool, created DESC)",
	"CREATE TABLE IF NOT EXISTS mcp_archive_expand_calls " +
		"(session TEXT NOT NULL, archive_id TEXT NOT NULL, created REAL NOT NULL)",
	"CREATE INDEX IF NOT EXISTS mcp_archive_expand_calls_lookup " +
		"ON mcp_archive_expand_calls(session, archive_id, created)",
	"CREATE TABLE IF NOT EXISTS mcp_archive_net_demotions " +
		"(tool TEXT PRIMARY KEY, created REAL NOT NULL, samples INTEGER NOT NULL, " +
		"archived INTEGER NOT NULL, reexpanded INTEGER NOT NULL, overhead INTEGER NOT NULL)",
}

// ptPyFromTimestampISO is datetime.fromtimestamp(t).isoformat() (local time,
// microseconds rounded half to even).
func ptPyFromTimestampISO(t float64) string {
	sec, frac := math.Modf(t)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		sec++
		us -= 1e6
	} else if us < 0 {
		sec--
		us += 1e6
	}
	return ptPyNowISO(time.Unix(int64(sec), int64(us)*1000))
}

func ptColFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	}
	return 0, false
}

type ptTripwireDemotion struct {
	created                                 float64
	samples, archived, reexpanded, overhead int64
}

// ptPlanTripwire is decide(): (demotion to insert or nil, demoted, ok).
func ptPlanTripwire(snap, tool string, now float64) (*ptTripwireDemotion, bool, bool) {
	db, exists := pyConnectRO(filepath.Join(snap, "trends.db"), 50*time.Millisecond)
	if !exists {
		if _, err := os.Lstat(filepath.Join(snap, "trends.db")); err == nil {
			return nil, false, false
		}
		return nil, false, true
	}
	defer db.close()
	has := func(name string) (bool, bool) {
		row, err := db.queryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", name)
		return row != nil, err == nil
	}
	hasDem, ok := has("mcp_archive_net_demotions")
	if !ok {
		return nil, false, false
	}
	if hasDem {
		row, err := db.queryRow("SELECT 1 FROM mcp_archive_net_demotions WHERE tool=?", tool)
		if err != nil {
			return nil, false, false
		}
		if row != nil {
			return nil, true, true
		}
	}
	hasObs, ok := has("mcp_archive_net_observations")
	if !ok {
		return nil, false, false
	}
	if !hasObs {
		return nil, false, true
	}
	rows, err := db.query("SELECT session, archive_id, created, saved FROM mcp_archive_net_observations "+
		"WHERE tool=? AND created<=? ORDER BY created DESC, rowid DESC LIMIT ?", tool, now-300, int64(20))
	if err != nil {
		return nil, false, false
	}
	if len(rows) == 0 {
		return nil, false, true
	}
	hasSav, ok := has("savings_events")
	if !ok {
		return nil, false, false
	}
	if !hasSav {
		return nil, false, true // sqlite3.Error inside decide: False, nothing inserted
	}
	var expanded, overhead, archived int64
	end := ptPyFromTimestampISO(now)
	for _, r := range rows {
		session, ok1 := r[0].(string)
		aid, ok2 := r[1].(string)
		created, ok3 := ptColFloat(r[2])
		saved, ok4 := r[3].(int64)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return nil, false, false
		}
		matches, err := db.query("SELECT detail,tokens_saved FROM savings_events WHERE event_type='tool_archive_reexpand' "+
			"AND session_id=? AND timestamp>=? AND timestamp<=?", session, ptPyFromTimestampISO(created), end)
		if err != nil {
			return nil, false, false
		}
		for _, m := range matches {
			d, _ := m[0].(string)
			first, _, _ := strings.Cut(d, " ")
			if first != aid || m[1] == nil {
				continue
			}
			n, ok := m[1].(int64)
			if !ok {
				return nil, false, false
			}
			expanded += n
		}
		hasCalls, ok := has("mcp_archive_expand_calls")
		if !ok {
			return nil, false, false
		}
		if hasCalls {
			c, err := db.queryRow("SELECT COUNT(*) FROM mcp_archive_expand_calls WHERE session=? AND archive_id=? AND created>=? AND created<=?",
				session, aid, created, now)
			if err != nil {
				return nil, false, false
			}
			calls, _ := c[0].(int64)
			overhead += calls * int64(16+math.Ceil(float64(pyStrLen("python3 measure.py expand "+aid))/3.3))
		}
		archived += saved
	}
	if len(rows) == 20 && expanded+overhead >= archived {
		return &ptTripwireDemotion{now, int64(len(rows)), archived, expanded, overhead}, true, true
	}
	return nil, false, true
}

// ptTripwireExec runs decide's or record's writes: the tables, then stmt.
func ptTripwireExec(snap, stmt string, args ...any) {
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	for _, ddl := range ptTripwireDDL {
		if _, err := db.exec(ddl); err != nil {
			return
		}
	}
	if stmt == "" {
		return
	}
	if _, err := db.exec(stmt, args...); err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}

// ---- the MCP job ---------------------------------------------------------------

type ptMCPJob struct {
	exempt      bool
	decide      bool // decide() runs (not exempt)
	demotion    *ptTripwireDemotion
	blocked     bool // decide returned True: nothing is archived
	argsHash    any
	replacement string // "" when no replacement is emitted
	tokensSaved int64
	detail      string
	cost        float64
	verdicts    []ptVerdict
	transcript  string
	rawTUID     string
	key         string
	tool        string
	sid         string
	origChars   int
}

// ptPlanMCPPre plans what happens before the archive write (decide, the
// fingerprint); ok=false hands off.
func ptPlanMCPPre(snap string, in map[string]any, tool, sid string) (*ptMCPJob, bool) {
	exempt, ok := ptMCPExempt(tool)
	if !ok {
		return nil, false
	}
	j := &ptMCPJob{exempt: exempt, tool: tool, sid: sid}
	if !exempt {
		j.decide = true
		dem, demoted, ok := ptPlanTripwire(snap, tool, ptNow())
		if !ok {
			return nil, false
		}
		j.demotion = dem
		j.blocked = demoted && os.Getenv("TOKEN_OPTIMIZER_MCP_ARCHIVE_TRIPWIRE") == "active"
		live, ok := ptLiveState(tool)
		if !ok {
			return nil, false
		}
		if !live {
			ti, present := in["tool_input"]
			if !present {
				ti = map[string]any{}
			}
			j.argsHash = ptToolFingerprint(tool, ti)
		}
	}
	return j, true
}

// ptPlanMCPReplace plans the replacement after the archive (entry present).
func (j *ptMCPJob) planReplace(snap string, in map[string]any, key, rawTUID, safe string, charCount int) bool {
	j.key, j.rawTUID, j.origChars = key, rawTUID, charCount
	if j.exempt {
		return true
	}
	if !ptMCPRegex() {
		return false
	}
	outType, ok := ptDetectOutputType(safe)
	if !ok {
		return false
	}
	preview, ok := ptStructuredPreview(safe)
	if !ok {
		return false
	}
	suffix := ""
	if outType != "text" {
		suffix = " (" + outType + ")"
	}
	expand, ok := ptExpandCommand(key)
	if !ok {
		return false
	}
	live, ok := ptLiveState(j.tool)
	if !ok {
		return false
	}
	instr := "Do NOT call " + j.tool + " again to get this data — read the saved copy by running this in Bash:\n    " + expand
	if live {
		instr = "This is a snapshot of that moment; call the tool again for current state. To re-read this snapshot, run in Bash:\n    " + expand
	}
	j.replacement = fmt.Sprintf("%s\n\n[Full result archived (%s chars%s) — saved to disk, not lost.\n%s\n]", preview, ptThousands(charCount), suffix, instr)
	rep := pyStrLen(j.replacement)
	j.tokensSaved = max(0, int64(float64(charCount)/ptCodeCharsPerTok)-int64(float64(rep)/ptCodeCharsPerTok))
	j.detail = fmt.Sprintf("replaced %s (%s chars -> %s chars)", j.tool, ptThousands(charCount), ptThousands(rep))
	if j.tokensSaved > 0 {
		cost, ok := ptSavingsCostPerMtok()
		if !ok {
			return false
		}
		j.cost = cost
		if tp, present := in["transcript_path"]; present && pyTruthy(tp) {
			s, ok := tp.(string)
			if !ok {
				return false
			}
			j.transcript = s
		}
	}
	verdicts, _, ok := ptPlanVerify(snap, j.sid)
	if !ok {
		return false
	}
	j.verdicts = verdicts
	return true
}

// runDecide performs decide()'s writes; it reports whether archiving stops.
func (j *ptMCPJob) runDecide(r *ptRun) bool {
	if !j.decide {
		return false
	}
	if d := j.demotion; d != nil {
		ptTripwireExec(r.snap, "INSERT OR IGNORE INTO mcp_archive_net_demotions VALUES (?,?,?,?,?,?)",
			j.tool, d.created, d.samples, d.archived, d.reexpanded, d.overhead)
	} else {
		ptTripwireExec(r.snap, "")
	}
	return j.blocked
}

// run emits the replacement (after the archive landed and survived the
// retention pass).
func (j *ptMCPJob) run(r *ptRun) string {
	if j.exempt || j.replacement == "" {
		return ""
	}
	rep := pyStrLen(j.replacement)
	ptLogSavingsEvent(r.snap, "tool_archive", j.tokensSaved, j.sid, j.detail, j.cost)
	ptRunVerify(r.snap, j.sid, j.verdicts)
	if j.tokensSaved > 0 {
		ptRunVerifyRecord(r.snap, j.sid, j.rawTUID, j.tool, j.origChars, rep, j.transcript, j.detail)
	}
	out := pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "PostToolUse"}, {"updatedMCPToolOutput", j.replacement}}}}, true, false) + "\n"
	ptTripwireExec(r.snap, "INSERT OR IGNORE INTO mcp_archive_net_observations VALUES (?,?,?,?,?)",
		j.tool, j.sid, j.key, ptNow(), j.tokensSaved)
	return out
}
