package main

// pt_bash.go: bash_compress_hook.main (posttool-spec.md section 7): the plan
// (early returns, the gates in pt_bash_gates.go, then cat re-reads, pipe
// compression, build output, eligible-effective chains and the read-only
// compression pipeline in pt_bash_compress.go) and the run (thrash guard,
// coverage row, nudge envelope). Hand-offs that remain are listed in
// posttool-spec.md section 11c. Also the PostToolUseFailure handler
// (section 8).

import (
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
)

const ptMainAgentSentinel = "__main_agent__"

var (
	ptExitReOnce                      sync.Once
	ptExitRe, ptExitRePlain, ptFailRe *regexp2.Regexp
	ptExitReErr                       error
)

func ptExitRegex() bool {
	ptExitReOnce.Do(func() {
		var e1, e2, e3 error
		ptExitRe, e1 = pyCompile(`^Error: Exit code (\d+)\s*\n?`, 0)
		ptExitRePlain, e2 = pyCompile(`^Exit code (\d+)\s*\n?`, 0)
		ptFailRe, e3 = pyCompile(`^Exit code (\d+)\n?(.*)$`, reS)
		for _, e := range []error{e1, e2, e3} {
			if e != nil && ptExitReErr == nil {
				ptExitReErr = e
			}
		}
	})
	return ptExitReErr == nil
}

// ptASCIIDigits: the matched \d+ is plain ASCII (int() of other Unicode
// digits is not reproduced). nonZero reports int(s) != 0.
func ptASCIIDigits(s string) (ok, nonZero bool) {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false, false
		}
	}
	return s != "", strings.TrimLeft(s, "0") != ""
}

func ptParseExit(s string) *int64 {
	var n int64
	for i := 0; i < len(s) && i < 18; i++ {
		n = n*10 + int64(s[i]-'0')
	}
	return &n
}

// ptDedupStoreID is bash_compress_hook._dedup_store_id.
func ptDedupStoreID(sessionID, agentID string) string {
	if pyStrip(agentID) == "" || agentID == ptMainAgentSentinel {
		return sessionID
	}
	return sessionID + "-agent-" + ptSHA256Hex(agentID)[:16]
}

// ptEstimateTokens is token_estimate.estimate_tokens.
func ptEstimateTokens(text string) int64 {
	if text == "" {
		return 0
	}
	n, cjk, ascii := 0, 0, true
	for _, r := range text {
		n++
		if r >= 0x80 {
			ascii = false
		}
		if r >= 0x3040 && r <= 0x30FF || r >= 0x3400 && r <= 0x4DBF || r >= 0x4E00 && r <= 0x9FFF ||
			r >= 0xAC00 && r <= 0xD7A3 || r >= 0xF900 && r <= 0xFAFF || r >= 0xFF00 && r <= 0xFFEF ||
			r >= 0x20000 && r <= 0x2FA1F {
			cjk++
		}
	}
	if ascii {
		return max(1, int64(math.Ceil(float64(n)/3.3)))
	}
	return max(1, int64(math.Ceil(float64(n-cjk)/3.3))+int64(math.Ceil(float64(cjk)*1.0)))
}

// ptPyNowISO is datetime.now().isoformat() (local, naive).
func ptPyNowISO(t time.Time) string {
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + leftPad6(us)
	}
	return s
}

func leftPad6(n int) string {
	s := "000000" + itoa(n)
	return s[len(s)-6:]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

const ptCoverageSchema = `
CREATE TABLE IF NOT EXISTS bash_coverage (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    session_uuid TEXT,
    gate TEXT NOT NULL,
    reason TEXT,
    pattern TEXT,
    tokens INTEGER DEFAULT 0,
    removed_tokens INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bash_coverage_ts ON bash_coverage(timestamp);
`

func ptIsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// ptTokensOf is coverage_funnel.tokens_of.
func ptTokensOf(text string) int64 {
	if text == "" {
		return 0
	}
	n := pyStrLen(text)
	if n <= 16384 || ptASCII(text) {
		return ptEstimateTokens(text)
	}
	return int64(float64(ptEstimateTokens(pyHead(text, 16384))*int64(n)) / 16384)
}

// ptCoverage is coverage_funnel.record(gate, reason, "", tokens_of(text), 0,
// session_id) for the fixed-vocabulary reasons the native gates use (each is
// its own reject_category): one row in trends.db.
func ptCoverage(snap, gate, reason, text, sessionID string) {
	ptCoverageFull(snap, gate, reason, "", text, 0, sessionID)
}

// ptCoverageFull is coverage_funnel.record(gate, reason, pattern,
// tokens_of(text), removed, session_id) for ASCII pattern names.
func ptCoverageFull(snap, gate, reason, pattern, text string, removed int64, sessionID string) {
	pat := strings.ToLower(pattern)
	var pb strings.Builder
	bad := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			pb.WriteByte(c)
			bad = false
		} else if !bad {
			pb.WriteByte('_')
			bad = true
		}
	}
	pat = pb.String()
	if len(pat) > 40 {
		pat = pat[:40]
	}
	if err := pyMkdir(snap, 0o700); err != nil {
		return
	}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := pyConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec("PRAGMA busy_timeout=50"); err != nil {
		return
	}
	if _, err := db.exec("PRAGMA synchronous=NORMAL"); err != nil {
		return
	}
	if err := db.script(ptCoverageSchema); err != nil {
		return
	}
	var sess any
	if ptIsUUID(sessionID) {
		sess = sessionID
	}
	now := time.Now()
	if _, err := db.exec("INSERT INTO bash_coverage (timestamp, session_uuid, gate, reason, pattern, tokens, removed_tokens) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?)", ptPyNowISO(now), sess, gate, reason, pat, ptTokensOf(text), max(0, removed)); err != nil {
		return
	}
	if rand.IntN(200) == 0 {
		cutoff := ptPyNowISO(now.AddDate(0, 0, -120))
		if _, err := db.exec("DELETE FROM bash_coverage WHERE timestamp < ?", cutoff); err != nil {
			return
		}
	}
	if err := db.commit(); err != nil {
		return
	}
	_ = os.Chmod(dbPath, 0o600)
}

// ptBashJob is one planned bash_compress_hook run (tool "Bash").
type ptBashJob struct {
	active    bool // false: _run returns before the thrash guard
	thrash    *ptThrashJob
	noUpdated bool // TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT
	stdout    string
	stderr    string
	covSID    string
	covGate   string // the coverage row: gate and reason
	covReason string
	comp      *ptCompressJob // the read-only compression path (pt_bash_compress.go)
	build     *ptBuildJob    // the build output path (pt_build_compress.go)
	pipe      *ptPipeJob     // safe pipelines (pt_pipe_compress.go), tried before build
	cat       *ptCatJob      // bare `cat <file>` re-reads (pt_cat.go)
}

func (j *ptBashJob) needsSnap() bool { return j != nil && j.active }

// needsStatus: credential_patterns' state is loaded (a redaction in the
// thrash guard, or pop_redaction_warning before an envelope).
func (j *ptBashJob) needsStatus() bool {
	return j != nil && j.active && (j.thrash != nil || j.noUpdated || (j.comp != nil && j.comp.helped) ||
		(j.build != nil && j.build.archive) || (j.pipe != nil && j.pipe.archive) || (j.cat != nil && j.cat.archive))
}

// ptBashPlan: ok=false hands off; job=nil means the handler returns at once.
func ptBashPlan(in map[string]any) (*ptBashJob, bool) {
	if len(in) == 0 {
		return nil, true
	}
	sid, exact := pyStrOrEmpty(in, "session_id")
	if !exact {
		return nil, false
	}
	agent, exact := pyStrOrEmpty(in, "agent_id")
	if !exact {
		return nil, false
	}
	if tool, _ := in["tool_name"].(string); tool != "Bash" {
		return nil, true
	}
	if rec, sure := ptRecovery("Bash", in); !sure {
		return nil, false
	} else if rec {
		return nil, true
	}
	if !ptExitRegex() || !ptThrashEnvOK() {
		return nil, false
	}
	resp, present := in["tool_response"]
	if !present {
		resp = map[string]any{}
	}
	var stdout, stderr string
	var exitCode *int64
	exitNonZero := false
	switch r := resp.(type) {
	case string:
		if pyUnicodeRisky(pyHead(r, 64)) {
			return nil, false
		}
		m := pyMatch(ptExitRe, r)
		if m == nil {
			m = pyMatch(ptExitRePlain, r)
		}
		if m != nil {
			digits, _, _, _ := pyreGroup(m, 1)
			ok, nz := ptASCIIDigits(digits)
			if !ok {
				return nil, false
			}
			exitCode, exitNonZero = ptParseExit(digits), nz
			stdout = pySliceFrom(r, m.Index+m.Length)
		} else {
			stdout = r
		}
	case map[string]any:
		if len(r) == 0 {
			return nil, true
		}
		if pyTruthy(r["interrupted"]) || pyTruthy(r["isImage"]) {
			return nil, true
		}
		var ok bool
		if stdout, ok = ptStrOr(r, "stdout"); !ok {
			return nil, false
		}
		if stderr, ok = ptStrOr(r, "stderr"); !ok {
			return nil, false
		}
		if ev, present := r["exit_code"]; present {
			switch x := ev.(type) {
			case bool:
				return nil, false // isinstance(True, int): not reproduced
			case nil:
			default:
				if n, isNum := x.(interface{ String() string }); isNum {
					s := n.String()
					if pyNumberIsIntStr(s) {
						neg := strings.HasPrefix(s, "-")
						digits := strings.TrimPrefix(s, "-")
						ok, nz := ptASCIIDigits(digits)
						if !ok || len(digits) > 18 {
							return nil, false
						}
						exitCode, exitNonZero = ptParseExit(digits), nz
						if neg {
							*exitCode = -*exitCode
						}
					}
				}
			}
		}
	default:
		if !pyTruthy(resp) {
			return nil, true
		}
		return nil, true // a truthy non-dict non-str: `not isinstance(dict)` returns
	}
	tiV, present := in["tool_input"]
	if !present {
		return nil, true // {}.get("command", "") -> "": return
	}
	ti, ok := tiV.(map[string]any)
	if !ok {
		return nil, false // AttributeError: traceback
	}
	cmdV := ti["command"]
	if !pyTruthy(cmdV) {
		return nil, true
	}
	command, ok := cmdV.(string)
	if !ok {
		return nil, false
	}
	envSID, hasEnvSID := os.LookupEnv("CLAUDE_SESSION_ID")
	sessionEnv := envSID
	if !hasEnvSID || envSID == "" {
		sessionEnv = sid
	}
	agentCtx := agent
	if pyStrip(agent) == "" {
		agentCtx = ptMainAgentSentinel
	}
	if pyStrip(os.Getenv("TOKEN_OPTIMIZER_HOLDOUT")) != "" {
		ptHandOff("bash_holdout")
		return nil, false
	}
	noUpdated := pyStrip(os.Getenv("TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT")) != ""
	covGate, covReason := "error_or_short", "short"
	var comp *ptCompressJob
	var build *ptBuildJob
	var pipe *ptPipeJob
	var cat *ptCatJob
	if pyStrLen(stdout) >= 100 && !noUpdated {
		if pyStrip(os.Getenv("TOKEN_OPTIMIZER_LARGE_OUTPUT")) != "" {
			ptHandOff("bash_large_output_env")
			return nil, false
		}
		gate, reason, ok := ptBashGateFull(command, stdout, stderr, exitCode, exitNonZero)
		if !ok && gate == "cat" {
			cj, isCat, ok2 := ptCatPlan(in, command, stdout, stderr, exitCode, exitNonZero, sessionEnv, ptDedupStoreID(sessionEnv, agentCtx))
			if !ok2 {
				return nil, false
			}
			if isCat {
				cat = cj
				gate, reason, ok = "not_read_only", "cat_file_read", true
			} else {
				gate, reason, ok = ptBashGateRest(command, stdout, stderr, exitCode, exitNonZero)
			}
		}
		if !ok {
			switch gate {
			case "compress", "compress-eff":
				compressCommand := command
				if gate == "compress-eff" {
					eff, ok := ptEligibleEffective(command)
					if !ok || eff == "" {
						return nil, false
					}
					compressCommand = eff
				}
				cj, ok := ptCompressPlan(command, compressCommand, stdout, stderr, exitCode, exitNonZero, sessionEnv)
				if !ok {
					ptHandOff("bash_compress")
					return nil, false // text or a pattern this port cannot judge
				}
				comp = cj
			case "build", "pipe", "pipe+build":
				if strings.HasPrefix(gate, "pipe") {
					pj, ok := ptPipePlan(command, stdout, stderr, exitCode, exitNonZero, sessionEnv)
					if !ok {
						return nil, false
					}
					pipe = pj
				}
				if strings.HasSuffix(gate, "build") {
					bj, ok := ptBuildPlan(command, stdout, sessionEnv)
					if !ok {
						return nil, false
					}
					build = bj
				}
				gate = "not_read_only"
			default:
				ptHandOff("bash_gate")
				return nil, false // an unported gate
			}
		}
		covGate, covReason = gate, reason
	}
	thrash, ok := ptThrashPlan(command, stdout, stderr, exitCode, exitNonZero, ptDedupStoreID(sessionEnv, agentCtx), sessionEnv)
	if !ok {
		return nil, false
	}
	return &ptBashJob{active: true, thrash: thrash, stdout: stdout, stderr: stderr, covSID: sessionEnv,
		noUpdated: noUpdated, covGate: covGate, covReason: covReason, comp: comp, build: build, pipe: pipe, cat: cat}, true
}

func pyNumberIsIntStr(s string) bool { return !strings.ContainsAny(s, ".eE") }

// ptStrOr is d.get(key, "") or "" required to be a str.
func ptStrOr(d map[string]any, key string) (string, bool) {
	v := d[key]
	if !pyTruthy(v) {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

func (j *ptBashJob) run(r *ptRun) string {
	if j == nil || !j.active {
		return ""
	}
	nudge := j.thrash.run(r)
	// pop_redaction_warning(): loads the custom pattern state (no warning
	// without a custom file, which the plan rules out).
	if j.noUpdated {
		if nudge != "" {
			r.redactStatus()
			return pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "PostToolUse"}, {"additionalContext", nudge}}}}, true, false) + "\n"
		}
		r.redactStatus()
		return ""
	}
	if j.comp != nil {
		return j.comp.run(r, j.stdout, j.stderr, nudge, j.covSID)
	}
	if j.cat != nil {
		if out := j.cat.run(r, j.covSID); out != "" {
			ptCoverageFull(r.snap, "compressed", "bash_reread_unchanged", "cat", j.stdout, j.cat.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	if j.pipe != nil {
		if out := j.pipe.run(r, j.covSID); out != "" {
			ptCoverageFull(r.snap, "compressed", "pipe_compress", j.pipe.pattern, j.stdout, j.pipe.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	if j.build != nil {
		if out := j.build.run(r, j.covSID); out != "" {
			ptCoverageFull(r.snap, "compressed", "build_output", "build_output", j.stdout, j.build.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	ptCoverage(r.snap, j.covGate, j.covReason, j.stdout, j.covSID)
	if nudge == "" {
		return ""
	}
	r.redactStatus()
	return pyDumps(pyObj{{"hookSpecificOutput", pyObj{
		{"hookEventName", "PostToolUse"},
		{"updatedToolOutput", pyObj{{"stdout", j.stdout}, {"stderr", j.stderr}, {"interrupted", false}, {"isImage", false}}},
		{"additionalContext", nudge},
	}}}, true, false) + "\n"
}

// ---- PostToolUseFailure -------------------------------------------------------

// ptPlanFailure is _handle_post_tool_use_failure as a plan.
func ptPlanFailure(in map[string]any) *ptPlanned {
	none := &ptPlanned{failure: true, handlers: []ptHandler{{"post-tool-use-failure", ptRunnerBudget, func(*ptRun) string { return "" }}}}
	tool, exact := pyStrOrEmpty(in, "tool_name")
	if !exact {
		return nil
	}
	if tool != "Bash" && tool != "PowerShell" {
		return none
	}
	if !ptExitRegex() || !ptThrashEnvOK() {
		return nil
	}
	msg, exact := pyStrOrEmpty(in, "error")
	if !exact {
		return nil
	}
	if pyUnicodeRisky(pyHead(msg, 64)) {
		return nil
	}
	m := pyMatch(ptFailRe, msg)
	if m == nil {
		return none
	}
	ti := in["tool_input"]
	var command string
	if pyTruthy(ti) {
		d, ok := ti.(map[string]any)
		if !ok {
			return none // AttributeError, swallowed
		}
		c, exact := pyStrOrEmpty(d, "command")
		if !exact {
			return nil
		}
		command = c
	}
	if command == "" {
		return none
	}
	sid, exact := pyStrOrEmpty(in, "session_id")
	if !exact {
		return nil
	}
	envSID := os.Getenv("CLAUDE_SESSION_ID")
	if envSID == "" {
		envSID = sid
	}
	digits, _, _, _ := pyreGroup(m, 1)
	ok, nz := ptASCIIDigits(digits)
	if !ok {
		return nil
	}
	rest, _, _, _ := pyreGroup(m, 2)
	job, ok := ptThrashPlan(command, rest, "", ptParseExit(digits), nz, "", envSID)
	if !ok {
		return nil
	}
	var snap string
	if job != nil {
		s, ok := ptSnapshotDir()
		if !ok || !ptRedactStatusSure() {
			return nil
		}
		snap = s
	}
	return &ptPlanned{failure: true, snap: snap, handlers: []ptHandler{{"post-tool-use-failure", ptRunnerBudget, func(r *ptRun) string {
		nudge := job.run(r)
		if nudge == "" {
			return ""
		}
		return pyDumps(pyObj{{"hookSpecificOutput", pyObj{{"hookEventName", "PostToolUseFailure"}, {"additionalContext", nudge}}}}, true, false) + "\n"
	}}}}
}
