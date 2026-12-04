package main

// ss_run.go: hooks/sessionstart_runner.py in Go (SessionStart).
//
// The runner (main()): read the payload once; consent gate; ONE shared 18 s
// HookDeadline; then, in this order, every subcommand under _run_safely with
// stdout (-> the envelope) and stderr (-> sessionstart_diagnostics.log) captured:
//
//	ensure-health            (always; the only one that runs without consent)
//	setup-budget observation
//	quality-cache --force
//	compact-restore --compact          (compact starts)
//	read_cache --clear-compacted       (compact and clear starts)
//	compact-restore --new-session-only (marks every start; offers on "startup")
//	codemap cleanup, codemap hint, routing-default
//
// and every stdout folded into at most one JSON envelope (ss_envelope.go).
//
// Native design: the steps are Go functions wired into ssSteps (one file each,
// ss_<step>.go); a step that meets something it cannot reproduce exactly
// panics ptQFail("why"). That abandons the native run and hands the hook to
// the Python runner with the stdin bytes already read, logged as
// sessionstart-handoffs-<day>.log. Nothing is printed before the end, and every
// state a step writes before such a hand-off is rewritten by Python the same
// way (markers are overwritten, the heals are idempotent), so a late hand-off
// is safe.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	ssScriptRel = "hooks/sessionstart_runner.py"
	// measure._read_stdin_hook_input(max_bytes=1_000_000) as the runner calls it.
	ssStdinCap = 1_000_000
	ssBudgetS  = 18.0 // _RUNNER_TOTAL_BUDGET
	ssDiagCap  = 256 * 1024
	ssDiagName = "sessionstart_diagnostics.log"
)

// ssRunnerTotal is the runner's shared HookDeadline; tests raise it.
var ssRunnerTotal = ssBudgetS

func ssEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == ssScriptRel && len(scriptArgs) == 0
}

// runSessionStart replaces the planFast spawn for hooks/sessionstart_runner.py.
func runSessionStart(interp string, plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("SESSIONSTART") {
		return rgPython("sessionstart", "switch_off", interp, plan, nil, now)
	}
	in := rgNativeStdin(ssStdinCap)
	if in == nil {
		return rgPython("sessionstart", "no_stdin", interp, plan, nil, now)
	}
	ptPluginRoot = plan.root
	ptInterp = interp
	ptWhy = ""
	switch {
	case !in.eof:
		return rgPython("sessionstart", "stdin", interp, plan, in, now)
	case !pinsMatch(plan.root, ssPins()):
		return rgPython("sessionstart", "pins", interp, plan, in, now)
	}
	if ssNativeTo(in.buf, interp, plan, now, ptTextStdout(os.Stdout), os.Stderr) {
		hookTrace("sessionstart-native")
		return 0
	}
	return rgPython("sessionstart", ptHandOffReason("plan"), interp, plan, in, now)
}

// ssNativeTo runs one payload; false = hand off (nothing was printed).
func ssNativeTo(data []byte, interp string, plan hookPlan, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return false
	}
	var text string
	if !rgSafe(func() bool {
		var done bool
		text, done = ssRun(in, interp, plan, now, stderr)
		return done
	}) {
		return false
	}
	_, _ = io.WriteString(stdout, text)
	return true
}

// ssCtx is what the steps share: the payload, the clock, the capture buffers
// of the running subcommand and the runner's budget bookkeeping.
type ssCtx struct {
	in      map[string]any // the hook payload (never nil; empty = Python's {})
	now     time.Time
	interp  string
	plan    hookPlan
	home    string // measure.CLAUDE_DIR
	snap    string // measure.SNAPSHOT_DIR
	env     *ptQEnv
	dl      *ptDeadline
	stderr  io.Writer // the process's real stderr (only the deadline notice goes there)
	pending int       // _SUBCOMMANDS_PENDING
	wrapped []string  // _wrapped: every subcommand's stdout, in dispatch order
	lean    bool      // run_ensure_health's _lean (_remote_lean_profile), set by the "lean" block

	out strings.Builder // stdout of the running subcommand (print / redirect_stdout)
	err strings.Builder // stderr of the running subcommand
}

// Print is print(text): text and a newline on the running subcommand's stdout.
func (c *ssCtx) Print(text string) { c.out.WriteString(text + "\n") }

// Warn is sys.stderr.write(text): diagnostics, they go to the log file.
func (c *ssCtx) Warn(text string) { c.err.WriteString(text) }

// budget is _runner_budget(default, hint): the fair share (seconds) of the
// shared deadline for the subcommand starting now. hint < 0 is None.
func (c *ssCtx) budget(def float64, hint int) float64 {
	if hint >= 0 {
		c.pending = hint
	}
	c.pending = max(0, c.pending-1)
	if c.dl == nil {
		return def
	}
	remaining := c.dl.remaining()
	if remaining <= 0 {
		return 0
	}
	fair := remaining / float64(max(1, c.pending+1))
	return min(def, max(0.1, fair))
}

// source is hook_input.get("source"): present reports the key's presence.
func (c *ssCtx) source() (v any, present bool) {
	v, present = c.in["source"]
	return
}

// strLower is str(x or "").strip().lower() for the payload values the port can
// read exactly: absent / null / "" / a string. Anything else is refused.
func ssSourceWord(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		if s == "" {
			return ""
		}
		s = pyStrip(s)
		if !ptASCII(s) {
			ptQFail("non-ASCII source")
		}
		return strings.ToLower(s)
	}
	ptQFail("source of an unusual type")
	return ""
}

// isCompactStart is _is_compact_start.
func (c *ssCtx) isCompactStart() bool {
	if v, has := c.in["is_compact"]; has && pyTruthy(v) {
		return true
	}
	v, _ := c.source()
	return ssSourceWord(v) == "compact"
}

// isContextReset is _is_context_reset_start.
func (c *ssCtx) isContextReset() bool {
	if c.isCompactStart() {
		return true
	}
	v, _ := c.source()
	return ssSourceWord(v) == "clear"
}

// ssStep is one subcommand: it prints to c.out and writes diagnostics to c.err.
// A step it cannot reproduce exactly calls ptQFail (hand-off to Python).
type ssStep func(c *ssCtx)

// capture is _capture(name, fn): run fn with its stdout and stderr captured,
// then keep the stdout for the envelope and the stderr for the log.
func (c *ssCtx) capture(name string, fn ssStep) {
	c.out.Reset()
	c.err.Reset()
	fn(c)
	if s := c.out.String(); s != "" {
		c.wrapped = append(c.wrapped, s)
	}
	if s := c.err.String(); s != "" {
		ssWriteDiagnostics(c.snap, "--- "+name+" ---\n"+s)
	}
}

// ssRun is main(): the envelope text to print (ok=false: hand off).
func ssRun(in map[string]any, interp string, plan hookPlan, now time.Time, stderr io.Writer) (text string, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			ptHandOff(ptQWhyCode(u.why))
			text, ok = "", false
		}
	}()
	if !ssEnabled() {
		ptHandOff("not_ready")
		return "", false
	}
	allowed, sure := checkConsent()
	if !sure {
		ptHandOff("consent")
		return "", false
	}
	if !ptLocalHost() {
		ptHandOff("not_local") // Cowork, cloud: other homes and paths
		return "", false
	}
	e, live := ptQualityEnvLive(now)
	if !live {
		ptHandOff("env")
		return "", false
	}
	snap, found := ptSnapshotDir()
	if !found {
		ptHandOff("snap_dir")
		return "", false
	}
	c := &ssCtx{in: in, now: now, interp: interp, plan: plan, home: e.claudeDir, snap: snap, env: e, stderr: stderr}
	isCompact, isReset := c.isCompactStart(), c.isContextReset()
	rdCustomReset() // one process = one run in Python

	c.dl = startPtDeadline(ssRunnerTotal, stderr)
	defer c.dl.cancel()

	if !allowed {
		// Bootstrap only: ensure-health writes the consent flags.
		c.budget(8, 1)
		c.capture("ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
		return ssEnvelope(c.wrapped), true
	}

	pending := 3
	if isReset {
		pending++
	}
	if isCompact {
		pending++
	}
	c.budget(8, pending)

	c.capture("ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
	c.capture("setup-budget-observation", ssRequire("setup-budget-observation", ssStepObserveBudget))
	c.capture("quality-cache --force", ssRequire("quality-cache --force", ssStepQualityForce))
	if isCompact {
		c.capture("compact-restore --compact", ssRequire("compact-restore --compact", ssStepCompactRestore))
	}
	if isReset {
		c.capture("read_cache --clear-compacted", ssRequire("read_cache --clear-compacted", ssStepClearCompacted))
	}
	c.capture("compact-restore --new-session-only", ssRequire("compact-restore --new-session-only", ssStepNewSession))
	c.capture("codemap cleanup", ssRequire("codemap cleanup", ssStepCodemapCleanup))
	c.capture("codemap hint", ssRequire("codemap hint", ssStepCodemapHint))
	c.capture("routing-default", ssRequire("routing-default", ssStepRoutingDefault))
	return ssEnvelope(c.wrapped), true
}

// ssEnabled: the native run is on once ssReady is flipped (after the CI
// equivalence run is green); until then it is opt-in with
// TOKEN_OPTIMIZER_NATIVE_SESSIONSTART=1, which the equivalence harness and the
// golden replay set.
func ssEnabled() bool {
	return ssReady || os.Getenv("TOKEN_OPTIMIZER_NATIVE_SESSIONSTART") == "1"
}

// ssRequire turns a step that is not ported yet into a hand-off.
func ssRequire(name string, fn ssStep) ssStep {
	if fn != nil {
		return fn
	}
	return func(*ssCtx) { ptQFail("step_unported_" + strings.NewReplacer(" ", "_", "-", "_").Replace(name)) }
}

// The steps. Each ss_<step>.go assigns its own in an init() (or here, once
// written); nil = not ported = hand-off.
var (
	ssStepEnsureHealth    ssStep // measure._ensure_health_daemon_revive_first + run_ensure_health
	ssStepObserveBudget   ssStep // setup_budget_monitor.observe_hook
	ssStepQualityForce    ssStep // daemon pulse, settings self-heal, quality_cache(force=True)
	ssStepCompactRestore  ssStep // compact_restore(is_compact=True)
	ssStepClearCompacted  ssStep // _clear_resume_dedup_markers + read_cache.handle_clear_compacted
	ssStepNewSession      ssStep // marker + compact_restore(new_session_only=True)
	ssStepCodemapCleanup  ssStep // codemap_hint.cleanup_old_indexes_daily
	ssStepCodemapHint     ssStep // codemap_hint.session_text
	ssStepRoutingDefault  ssStep // routing_default.session_start
	ssReady               = false
)

// ---- diagnostics log (sessionstart_runner._write_diagnostics) ----------------------------

// ssWriteDiagnostics appends text to <snapshot>/sessionstart_diagnostics.log
// (capped to its last 256 KB), failing silently.
func ssWriteDiagnostics(snap, text string) {
	if text == "" || snap == "" {
		return
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	path := filepath.Join(snap, ssDiagName)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_, werr := io.WriteString(f, ptQCRLF(text))
	_ = f.Close()
	if werr != nil {
		return
	}
	if st, err := os.Stat(path); err == nil && st.Size() > ssDiagCap {
		if data, err := os.ReadFile(path); err == nil && len(data) > ssDiagCap {
			_ = os.WriteFile(path, data[len(data)-ssDiagCap:], 0o666)
		}
	}
}

// ---- once-per-session markers -----------------------------------------------------------

// markRan is measure._mark_ran_this_session(tag, sid): refresh the marker
// WITHOUT checking it. sid is the payload's value (any type); the port
// reproduces the string / absent cases.
func (c *ssCtx) markRan(tag string, sid any) {
	var s string
	switch v := sid.(type) {
	case nil:
		return
	case string:
		s = v
	default:
		ptQFail("session_id of an unusual type")
	}
	p, ok := c.env.onceMarker(tag, s)
	if !ok {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	_ = os.WriteFile(p, []byte(`{"ts": `+itoa64(time.Now().UnixMilli())+`}`), 0o666)
}
