package main

// ups_run.go: hooks/userpromptsubmit_runner.py in Go (UserPromptSubmit).
//
// Same two phases as pt_run.go. The plan reads the payload, the environment
// and the files the runner would look at, and decides whether every
// subcommand it would run is one this port reproduces exactly; it writes
// nothing. Only then does the run phase write and print, in the runner's
// order. Otherwise the caller hands the untouched stdin bytes to the Python
// runner and the reason is appended to a per-day log.
//
// The runner (main()): consent gate; cold-session guard; prompt-continuity
// hint; verbosity steer; quality-cache --warn; (harness-only: ensure-health,
// quality-cache --force, compact-restore, or the missing-cache bootstrap);
// every subcommand's stdout folded into one JSON envelope. A subcommand's
// stderr goes to a diagnostics log, never to the host.
//
// Native: the consent gate (an opted-out install prints nothing), the cold
// guard's "pass" and "warn" (ups_cold*.go), the continuity hint and the lean
// resume (ups_continuity.go, ups_resume*.go), the verbosity steer when it is
// off, the quality tick with its warn branch and its bootstrap
// (ups_quality.go, ups_boot.go). Python: the cold guard's "ask" mode, harness
// hosts, TOKEN_OPTIMIZER_VERBOSITY_STEER=1.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	upsRunnerRel = "hooks/userpromptsubmit_runner.py"
	// hook_io.read_stdin_hook_input(max_bytes=1_000_000) as the runner calls it.
	upsPayloadCap = 1_000_000
	upsBudgetS    = 18.0
)

// upsRunnerTotal is the runner's shared HookDeadline (_RUNNER_TOTAL_BUDGET).
var upsRunnerTotal = upsBudgetS

func upsEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == upsRunnerRel && len(scriptArgs) == 0
}

// runUserPrompt replaces the planFast spawn for hooks/userpromptsubmit_runner.py.
func runUserPrompt(interp string, plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil || os.Getenv("TOKEN_OPTIMIZER_NATIVE_PROMPT") == "0" {
		if _, err := spawnWait(interp, plan.args, plan.env, 120); err != nil {
			return hookNotHandled
		}
		return 0
	}
	in := readHookInput(stdin, upsPayloadCap, hookStdinSilence, hookStdinTotal)
	now := time.Now()
	ptPluginRoot = plan.root
	ptInterp = interp
	upsWhy = ""
	switch {
	case !in.eof:
		upsRecordHandOff("stdin", now) // over 1 MB, or no EOF in time
	case !pinsMatch(plan.root, upsNativePins):
		upsRecordHandOff("pins", now)
	case upsNativeTo(in.buf, now, ptTextStdout(os.Stdout), io.Discard):
		hookTrace("prompt-native")
		return 0
	default:
		upsRecordHandOff(upsHandOffReason("plan"), now)
	}
	if _, err := spawnWaitFed(interp, plan.args, plan.env, 120, in.feed); err != nil {
		return hookNotHandled
	}
	return 0
}

// ---- hand-off reasons ---------------------------------------------------------------

// upsWhy is the reason of the current call's hand-off ("" = none noted).
var upsWhy string

func upsHandOff(reason string) {
	if upsWhy == "" {
		upsWhy = reason
	}
}

func upsHandOffReason(fallback string) string {
	if upsWhy != "" {
		return upsWhy
	}
	return fallback
}

// upsRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/prompt-handoffs-YYYY-MM-DD.log.
func upsRecordHandOff(reason string, now time.Time) {
	rec, ok := hookRecordPath()
	if !ok {
		return
	}
	dir := filepath.Dir(rec)
	const prefix = "prompt-handoffs-"
	path := filepath.Join(dir, prefix+now.Format("2006-01-02")+".log")
	line := now.Format("15:04:05") + " " + strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return '_'
		}
		return r
	}, reason) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			upsPruneHandOffLogs(dir, prefix, now)
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func upsPruneHandOffLogs(dir, prefix string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
	for _, m := range matches {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
		if len(day) == len("2006-01-02") && day < cutoff {
			_ = os.Remove(m)
		}
	}
}

// ---- the plan -------------------------------------------------------------------------

type upsPlanned struct {
	snap string
	cold *upsColdWarn
	cont *upsContJob
	tick *upsTick
}

// upsNativeTo answers the payload in Go when the plan allows it (false: hand
// off, nothing was written).
func upsNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) (done bool) {
	upsWhy = ""
	// A bug in this port must never turn into a crashed hook: any panic hands
	// the call to Python (stdout is written last, so nothing was printed).
	defer func() {
		if r := recover(); r != nil {
			upsHandOff("panic")
			done = false
		}
	}()
	if os.Getenv("TOKEN_OPTIMIZER_NATIVE_PROMPT_FULL") == "0" {
		upsHandOff("switch_off")
		return false
	}
	in, ok := ptParsePayload(data)
	if !ok {
		upsHandOff("payload")
		return false
	}
	p := upsPlan(in, now)
	if p == nil {
		return false
	}
	p.execute(stdout, stderr)
	return true
}

// upsPlan decides; nil means "hand off". An opted-out install is a plan with
// nothing to do.
func upsPlan(in map[string]any, now time.Time) (plan *upsPlanned) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			upsHandOff(ptQWhyCode(u.why))
			plan = nil
		}
	}()
	allowed, sure := checkConsent()
	if !sure {
		upsHandOff("consent")
		return nil
	}
	if !ptLocalHost() {
		upsHandOff("not_local") // Cowork, cloud: the harness-only subcommands
		return nil
	}
	if !allowed {
		return &upsPlanned{} // only ensure-health could run, and only in a harness
	}
	e, ok := ptQualityEnvLive(now)
	if !ok {
		upsHandOff("env")
		return nil
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		upsHandOff("snap_dir")
		return nil
	}
	p := &upsPlanned{snap: snap}
	p.cold = e.upsColdGuard(in, now)
	p.cont = e.upsPlanContinuity(in)
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_VERBOSITY_STEER"); set && pyStrip(v) == "1" {
		upsHandOff("verbosity_steer")
		return nil
	}
	p.tick = e.upsPlanTick(in)
	p.tick.dryCheckpoints()
	return p
}

// execute runs the plan with the runner's shared deadline.
func (p *upsPlanned) execute(stdout, stderr io.Writer) {
	if p.snap == "" && p.cont == nil && p.tick == nil {
		return // opted out: the runner returns 0 before anything runs
	}
	rdCustomReset() // one process = one run in Python
	r := &ptRun{snap: p.snap, stdout: stdout, stderr: stderr}
	dl := startPtDeadline(upsRunnerTotal, stderr)
	r.dl = dl
	defer dl.cancel()
	var bufs []string
	if p.cold != nil {
		bufs = append(bufs, p.cold.run(r))
	}
	if p.cont != nil {
		bufs = append(bufs, p.cont.run(r))
	}
	if p.tick != nil {
		var diag strings.Builder
		if out := p.tick.run(r, &diag); out != "" {
			bufs = append(bufs, out)
		}
		if diag.Len() > 0 {
			upsWriteDiagnostics(p.snap, "--- quality-cache --warn ---\n"+diag.String())
		}
	}
	_, _ = io.WriteString(stdout, upsEnvelope(bufs))
}
