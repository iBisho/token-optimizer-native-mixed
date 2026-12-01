package main

// pt_run.go: posttooluse_runner.main in Go (posttool-spec.md section 1).
//
// Two phases. The plan reads the payload, the environment and the files it
// must look at, and decides whether every handler the payload needs is one
// this port reproduces exactly; it writes nothing. Only when it says yes does
// the run phase do the writes and print, in Python's order. Otherwise the
// caller hands the untouched stdin bytes to the Python runner.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ptRunnerBudget   = 2.5
	ptMinHandlerS    = 0.1
	ptEntryBudget    = 0.75
	ptQualityBudget  = 2.0
	ptDeadlineNotice = "[Token Optimizer] hook budget exceeded; skipping\n"
)

// ptRun is the state of one native run.
type ptRun struct {
	snap       string
	statusOnce sync.Once
	stdout     io.Writer
	stderr     io.Writer
	dl         *ptDeadline // the runner's deadline (leases wait at most its remaining time)
}

// redactStatus is the first credential_patterns._custom_state() call of the
// process (its status file write).
func (r *ptRun) redactStatus() {
	r.statusOnce.Do(func() { writeRedactStatusNoConfig(time.Now()) })
}

// ptRedactStatusSure: writeRedactStatusNoConfig would write (it is certain
// of Python's path and content), checked before any native run that redacts.
func ptRedactStatusSure() bool {
	if customRedactionInPlay() || strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")) != "" {
		return false
	}
	home := os.Getenv("HOME")
	if runtime.GOOS == "windows" {
		home = os.Getenv("USERPROFILE")
		if strings.ContainsRune(home, '/') {
			return false
		}
	}
	return home != "" && isAbsClean(home)
}

// ptRedactStatusWhy names why ptRedactStatusSure said no.
func ptRedactStatusWhy() string {
	switch {
	case customRedactionInPlay():
		return "custom_redact"
	case strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")) != "":
		return "claude_config_dir"
	}
	return "redact_status"
}

func isAbsClean(p string) bool {
	return len(p) > 0 && p == filepath.Clean(p) && filepath.IsAbs(p)
}

// ptHandler is one subcommand of the runner, planned.
type ptHandler struct {
	name   string
	budget float64 // the entry budget (before the fair share)
	run    func(r *ptRun) string
}

// ptEntryBudgetFor is _entry_budget(...) for one subcommand.
func ptEntryBudgetFor(fallback float64) float64 {
	ov := pyStrip(os.Getenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS"))
	if ov == "" {
		return fallback
	}
	ms, ok := pyParseIntStr(ov)
	if !ok {
		return fallback
	}
	if ms <= 0 {
		return fallback // (None, None) -> the caller's fallback
	}
	return float64(ms) / 1000.0
}

// ptPlanned is a decided native run.
type ptPlanned struct {
	failure  bool
	handlers []ptHandler
	snap     string
}

// ptPlanPostTool decides; nil means "hand off".
func ptPlanPostTool(in map[string]any, now time.Time) *ptPlanned {
	if v, present := in["tool_name"]; present && v != nil {
		if _, ok := v.(string); !ok {
			ptHandOff("payload")
			return nil
		}
	}
	if !ptLocalHost() {
		ptHandOff("not_local")
		return nil
	}
	ptWarmRegexps(in)
	if ev, ok := in["hook_event_name"].(string); ok && ev == "PostToolUseFailure" {
		p := ptPlanFailure(in)
		if p == nil {
			ptHandOff("failure")
		}
		return p
	}
	toolName, exact := pyStrOrEmpty(in, "tool_name")
	if !exact {
		ptHandOff("payload")
		return nil
	}
	has := func(names ...string) bool {
		if toolName == "" {
			return false
		}
		for _, n := range names {
			if strings.Contains(toolName, n) {
				return true
			}
		}
		return false
	}
	p := &ptPlanned{}
	needSnap := false
	needStatus := false
	var intel *ptIntelJob
	var inval *ptInvalidateJob
	var bash *ptBashJob
	var archive *ptArchiveJob

	if has("Bash") {
		job, ok := ptBashPlan(in)
		if !ok {
			ptHandOff("bash")
			return nil
		}
		bash = job
		if job != nil {
			needSnap = needSnap || job.needsSnap()
			needStatus = needStatus || job.needsStatus()
		}
	}
	if has("Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "mcp__") {
		job, ok := ptArchivePlan(in, now)
		if !ok {
			ptHandOff("archive")
			return nil
		}
		archive = job
		if job != nil {
			needSnap, needStatus = true, true
		}
	}
	if has("Bash", "PowerShell", "Read", "Grep", "Glob", "Edit", "Write", "MultiEdit", "NotebookEdit", "mcp__") {
		job, ok := ptIntelPlan(in)
		if !ok {
			ptHandOff("intel")
			return nil
		}
		intel = job
		if job != nil {
			needSnap = true
			needStatus = needStatus || job.redacts
		}
	}
	if has("Edit", "Write", "MultiEdit", "NotebookEdit") && len(in) > 0 {
		snap, ok := ptSnapshotDir()
		if !ok {
			ptHandOff("snap_dir")
			return nil
		}
		job, ok := ptInvalidatePlan(in, snap)
		if !ok {
			ptHandOff("edit")
			return nil
		}
		inval = job
		if job != nil {
			needSnap, needStatus = true, true
		}
	}
	var tick *ptQTickRun
	if !ptQualityIdle(in, now) {
		if tick = ptPlanQualityTick(in, now); tick == nil {
			ptHandOff("quality_due")
			return nil
		}
	}
	if needSnap {
		snap, ok := ptSnapshotDir()
		if !ok {
			ptHandOff("snap_dir")
			return nil
		}
		p.snap = snap
	}
	if needStatus && !ptRedactStatusSure() {
		ptHandOff(ptRedactStatusWhy())
		return nil
	}
	if has("Bash") {
		p.handlers = append(p.handlers, ptHandler{"bash_compress_hook", ptEntryBudgetFor(ptEntryBudget), bash.run})
	}
	if has("Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "mcp__") {
		p.handlers = append(p.handlers, ptHandler{"archive_result", ptEntryBudgetFor(ptEntryBudget), archive.run})
	}
	if has("Bash", "PowerShell", "Read", "Grep", "Glob", "Edit", "Write", "MultiEdit", "NotebookEdit", "mcp__") {
		p.handlers = append(p.handlers, ptHandler{"context_intel", ptEntryBudgetFor(ptEntryBudget), func(r *ptRun) string { intel.run(r); return "" }})
	}
	if has("Edit", "Write", "MultiEdit", "NotebookEdit") {
		p.handlers = append(p.handlers, ptHandler{"read_cache --invalidate", ptEntryBudgetFor(ptEntryBudget), func(r *ptRun) string { inval.run(r); return "" }})
	}
	quality := func(*ptRun) string { return "" }
	if tick != nil {
		quality = tick.run
	}
	p.handlers = append(p.handlers, ptHandler{"quality-cache --throttle-only", ptEntryBudgetFor(ptQualityBudget), quality})
	return p
}

// ptDeadline is the runner's HookDeadline: at expiry the process writes the
// notice and exits 0 (stdout not yet emitted is lost, as in Python).
type ptDeadline struct {
	start time.Time
	total float64
	timer *time.Timer
}

func startPtDeadline(total float64, stderr io.Writer) *ptDeadline {
	d := &ptDeadline{start: time.Now(), total: total}
	d.timer = time.AfterFunc(time.Duration(total*float64(time.Second)), func() {
		_, _ = io.WriteString(stderr, ptDeadlineNotice)
		ptDeadlineExit()
	})
	return d
}

// ptRunnerTotal is the runner's total budget (_RUNNER_TOTAL_BUDGET). Tests
// raise it (pt_deadline_test.go): on a slow machine the fair share left for
// a later handler drops under 0.1 s and the handler is skipped, as Python's
// runner would skip it there too, which is right in production but makes an
// in-process replay of a recorded (unhurried) Python run differ (golden
// "bash-npx-jest": context_intel skipped, so no spool, no spool_receipts).
var ptRunnerTotal = ptRunnerBudget

// ptDeadlineExit ends the process when the runner deadline fires. Tests
// replace it (pt_deadline_test.go): a slow CI machine must not be able to
// exit the test binary from inside a native run.
var ptDeadlineExit = func() { os.Exit(0) }

func (d *ptDeadline) remaining() float64 {
	return min(d.total, max(0, d.total-time.Since(d.start).Seconds()))
}

func (d *ptDeadline) cancel() { d.timer.Stop() }

func ptReportBudget(w io.Writer, name string, seconds float64, skipped bool) {
	if skipped {
		fmt.Fprintf(w, "[Token Optimizer] %s budget was exhausted before dispatch; skipping\n", name)
		return
	}
	fmt.Fprintf(w, "[Token Optimizer] %s budget exceeded %ss; continuing\n", name, strconv.FormatFloat(seconds, 'f', 3, 64))
}

// execute runs a plan with the runner's budgets (Windows semantics on every
// OS: a handler runs to completion and an overrun is reported afterwards;
// the native Bash path never has 100+ characters of stdout, so the skip-log
// row is never due).
func (p *ptPlanned) execute(stdout, stderr io.Writer) {
	r := &ptRun{snap: p.snap, stdout: stdout, stderr: stderr}
	dl := startPtDeadline(ptRunnerTotal, stderr)
	r.dl = dl
	defer dl.cancel()
	if p.failure {
		budget := min(ptRunnerTotal, dl.remaining())
		if budget < ptMinHandlerS {
			budget = 0
		}
		if budget > 0 {
			t0 := time.Now()
			out := p.handlers[0].run(r)
			_, _ = io.WriteString(stdout, out)
			if time.Since(t0).Seconds() >= budget {
				ptReportBudget(stderr, "post-tool-use-failure", budget, false)
			}
		}
		return
	}
	pending := len(p.handlers)
	var outs []string
	for _, h := range p.handlers {
		pending--
		budget := h.budget
		remaining := dl.remaining()
		fair := remaining / float64(max(1, pending+1))
		switch {
		case remaining <= 0, fair < ptMinHandlerS:
			budget = 0
		default:
			budget = min(budget, fair)
		}
		if budget <= 0 {
			ptReportBudget(stderr, h.name, 0, true)
			continue
		}
		t0 := time.Now()
		out := h.run(r)
		if time.Since(t0).Seconds() >= budget {
			ptReportBudget(stderr, h.name, budget, false)
		}
		if out != "" {
			outs = append(outs, out)
		}
	}
	ptEmit(stdout, stderr, outs)
}

// ptEmit is _emit_post_tool_use_stdout: every handler's stdout as at most one
// host-valid JSON document. One JSON object alone is written verbatim; several
// merge (later keys win, hookSpecificOutput objects combine and come last);
// plain text next to JSON goes to stderr.
func ptEmit(w, stderr io.Writer, parts []string) {
	var texts []string
	for _, p := range parts {
		if pyStrip(p) != "" {
			texts = append(texts, p)
		}
	}
	if len(texts) == 0 {
		return
	}
	type payload struct {
		text string
		obj  pyObj
	}
	var payloads []payload
	var plain []string
	for _, text := range texts {
		stripped := pyStrip(text)
		if strings.HasPrefix(stripped, "{") || strings.HasPrefix(stripped, "[") {
			v, err := pyJSONLoads(stripped)
			if obj, isObj := v.(pyObj); err == nil && isObj {
				payloads = append(payloads, payload{text, obj})
				continue
			}
		}
		plain = append(plain, text)
	}
	if len(payloads) == 0 {
		for _, t := range plain {
			_, _ = io.WriteString(w, t)
		}
		return
	}
	if len(payloads) == 1 && len(plain) == 0 {
		_, _ = io.WriteString(w, payloads[0].text)
		return
	}
	merged := pyObj{}
	hookSpecific := pyObj{}
	for _, pl := range payloads {
		for _, kv := range pl.obj {
			if hs, isObj := kv.v.(pyObj); kv.k == "hookSpecificOutput" && isObj {
				for _, h := range hs {
					hookSpecific = pyObjSet(hookSpecific, h.k, h.v)
				}
			} else {
				merged = pyObjSet(merged, kv.k, kv.v)
			}
		}
	}
	if len(hookSpecific) > 0 {
		merged = pyObjSet(merged, "hookSpecificOutput", hookSpecific)
	}
	_, _ = io.WriteString(w, pyDumps(merged, true, false))
	for _, t := range plain {
		_, _ = io.WriteString(stderr, t)
	}
}

// ptNative answers a PostToolUse / PostToolUseFailure payload in Go when the
// plan allows it; false = hand off (nothing was written).
func ptNative(data []byte, now time.Time) bool {
	return ptNativeTo(data, now, ptTextStdout(os.Stdout), os.Stderr)
}

// ptNativeTo is ptNative writing to the given streams (stdout before the
// text-mode newline translation); the golden fixture test calls it in-process.
func ptNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) bool {
	ptWhy = ""
	if os.Getenv("TOKEN_OPTIMIZER_NATIVE_POSTTOOL_FULL") == "0" {
		ptHandOff("switch_off")
		return false
	}
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return false
	}
	ptRawPayload = data
	p := ptPlanPostTool(in, now)
	if p == nil {
		return false
	}
	p.execute(stdout, stderr)
	return true
}

// ptTextWriter mirrors Python's text-mode stdout on Windows, which writes
// every "\n" as "\r\n".
type ptTextWriter struct{ w io.Writer }

func (t ptTextWriter) Write(b []byte) (int, error) {
	if _, err := t.w.Write(bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(b), nil
}

func ptTextStdout(w io.Writer) io.Writer {
	if runtime.GOOS == "windows" {
		return ptTextWriter{w}
	}
	return w
}
