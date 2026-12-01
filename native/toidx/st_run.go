package main

// st_run.go: Stop and SessionEnd (hooks/stop_runner.py, hooks.json:
// `run.py hooks/stop_runner.py` on both events) in Go.
//
// The runner imports measure.py (the 0.7 s cold start this port removes) and,
// writing nothing to stdout, does:
//
//	both     record which identity fields the host sent in
//	         <claude home>/token-optimizer/hook-status.json ("stop_payload")
//	Stop     continuity.compact_capture(trigger="stop") for the payload's
//	         transcript, then start the detached flush worker
//	         `measure.py session-end-flush-worker --trigger stop --quiet --defer
//	         --session-id S --transcript-path T`
//	SessionEnd  keepwarm_safety.mark_ended (kw2-ended-<sha256 sid> under the
//	         snapshot dir, taken under the keep-warm state lock) and the same
//	         worker with `--trigger end --defer`
//
// and exits 0 (the HookDeadline of 13 s / 58 s ends the process earlier, with
// the same notice as PostToolUse). The checkpoint step reuses the quality
// tick's compact_capture engine (pt_quality_capture.go), planned in a dry run
// first: whatever it cannot judge (cold quality cache, odd transcript, custom
// redaction, ...) hands the whole hook to Python before anything is written.
//
// Other hand-offs (reason in stop-handoffs-<day>.log): a payload that is not
// an object, a Stop payload without a string session_id and transcript_path
// (Python then infers the current transcript), a non-local host (cloud keeps
// the flush inline), a hook-status.json this port cannot parse exactly, a
// changed Python module (stPins).

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	stScriptRel  = "hooks/stop_runner.py"
	stStdinCap   = 1_000_000 // measure._read_stdin_hook_input(max_bytes=1_000_000)
	stStopBudget = 13.0      // _RUNNER_TOTAL_BUDGET
	stEndBudget  = 58.0
)

// stOwnPins: the Python modules this file mirrors itself; the compact_capture
// engine's modules come from postToolNativePins (stEnginePins).
var stOwnPins = []struct{ rel, blob string }{
	{"hooks/stop_runner.py", "351e99d56d4bf2a42274bc32414f96e8b74bc20d"},
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"skills/token-optimizer/scripts/_measure/keepwarm_safety.py", "c99f6ce57ad62a24acc9863fe7fcca5f1b49acae"},
	{"skills/token-optimizer/scripts/_measure/keepwarm_rearm.py", "e981e9177fb3b9b839b82aafae4750193cbbce85"},
	{"skills/token-optimizer/scripts/hook_provenance.py", "aa5b412c7e150e321cf1f27f6b75bba0ec3552ba"},
	{"skills/token-optimizer/scripts/atomic_io.py", "e05e2bebf5799c68968b5f75b5b3f1880fec34f7"},
	{"skills/token-optimizer/scripts/spawn_utils.py", "bbc79acb807ceabdd42e8e4d87ba10a3c409e592"},
}

// stEnginePrefixes: which postToolNativePins entries compact_capture depends
// on (the whole _measure package it reaches, redaction, environment).
var stEnginePrefixes = []string{
	"skills/token-optimizer/scripts/_measure/audit.py",
	"skills/token-optimizer/scripts/_measure/cache_policy.py",
	"skills/token-optimizer/scripts/_measure/checkpoint_",
	"skills/token-optimizer/scripts/_measure/config_cache.py",
	"skills/token-optimizer/scripts/_measure/continuity.py",
	"skills/token-optimizer/scripts/_measure/daemon.py",
	"skills/token-optimizer/scripts/_measure/lifecycle.py",
	"skills/token-optimizer/scripts/_measure/pricing.py",
	"skills/token-optimizer/scripts/_measure/quality_",
	"skills/token-optimizer/scripts/_measure/runtime.py",
	"skills/token-optimizer/scripts/_measure/transcript_stream.py",
	"skills/token-optimizer/scripts/_measure/trends.py",
	"skills/token-optimizer/scripts/credential_",
	"skills/token-optimizer/scripts/plugin_env.py",
	"skills/token-optimizer/scripts/runtime_env.py",
	"skills/token-optimizer/scripts/hook_io.py",
	"skills/token-optimizer/scripts/hook_runtime.py",
	"skills/token-optimizer/scripts/checkpoint_state.py",
	"skills/token-optimizer/scripts/context_pressure.py",
	"skills/token-optimizer/scripts/token_estimate.py",
	"skills/token-optimizer/scripts/structure_map.py",
}

func stPins() []struct{ rel, blob string } {
	pins := append([]struct{ rel, blob string }(nil), stOwnPins...)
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

func stEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == stScriptRel && len(scriptArgs) == 0
}

// runStop replaces the planFast spawn for stop_runner.py.
func runStop(interp string, plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("STOP") {
		return rgPython("stop", "switch_off", interp, plan, nil, now)
	}
	in := rgNativeStdin(stStdinCap)
	if in == nil {
		return rgPython("stop", "no_stdin", interp, plan, nil, now)
	}
	ptPluginRoot = plan.root
	ptInterp = interp
	ptWhy = ""
	switch {
	case !in.eof:
		return rgPython("stop", "stdin", interp, plan, in, now)
	case !pinsMatch(plan.root, stPins()):
		return rgPython("stop", "pins", interp, plan, in, now)
	}
	if stNativeTo(in.buf, interp, plan, now, os.Stderr) {
		hookTrace("stop-native")
		return 0
	}
	return rgPython("stop", ptHandOffReason("plan"), interp, plan, in, now)
}

// stNativeTo runs one payload; false = hand off (nothing was written).
func stNativeTo(data []byte, interp string, plan hookPlan, now time.Time, stderr io.Writer) bool {
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return false
	}
	var j *stJob
	if !rgSafe(func() bool { j, ok = stPlanJob(in, interp, plan, now); return ok }) {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run(stderr)
	}()
	return true
}

// stJob is a decided native run.
type stJob struct {
	end        bool
	snap       string
	statusPath string
	statusText string // the new hook-status.json (LF newlines)
	markSID    string // SessionEnd: the session to mark ended ("" = none)
	capture    func() // Stop: the checkpoint (nil = nothing to capture)
	argv       []string
	env        []string
	cwd        string
}

// stIsSessionEnd is _is_session_end: str(...).strip().lower() == "sessionend".
func stIsSessionEnd(ev string) bool {
	ev = pyStrip(ev)
	if !ptASCII(ev) {
		return false // no non-ASCII character lower-cases into ASCII letters of "sessionend"
	}
	return strings.ToLower(ev) == "sessionend"
}

func stPlanJob(in map[string]any, interp string, plan hookPlan, now time.Time) (*stJob, bool) {
	if !ptLocalHost() {
		ptHandOff("not_local")
		return nil, false
	}
	evRaw, exact := pyStrOrEmpty(in, "hook_event_name")
	if !exact {
		ptHandOff("payload")
		return nil, false
	}
	j := &stJob{end: stIsSessionEnd(evRaw)}
	home, ok := ptClaudeHome()
	if !ok {
		ptHandOff("claude_home")
		return nil, false
	}
	if j.snap, ok = ptSnapshotDir(); !ok {
		ptHandOff("snap_dir")
		return nil, false
	}
	if j.statusPath, j.statusText, ok = stPlanStatus(home, in, now); !ok {
		return nil, false
	}
	var workerArgs []string
	if j.end {
		sid, exact := pyStrOrEmpty(in, "session_id")
		if !exact {
			ptHandOff("payload")
			return nil, false
		}
		j.markSID = sid
		workerArgs = []string{"--trigger", "end", "--defer"}
	} else {
		transcript, ok1 := in["transcript_path"].(string)
		sid, ok2 := in["session_id"].(string)
		if !ok1 || !ok2 || transcript == "" || sid == "" {
			ptHandOff("stop_identity")
			return nil, false
		}
		var ok bool
		if j.capture, ok = stPlanCapture(transcript, sid, now); !ok {
			return nil, false
		}
		workerArgs = []string{"--trigger", "stop", "--quiet", "--defer"}
		for _, kv := range [][2]string{{"--session-id", sid}, {"--transcript-path", transcript}} {
			if v := kv[1]; v != "" && utf8.RuneCountInString(v) <= 4096 && !strings.ContainsRune(v, 0) {
				workerArgs = append(workerArgs, kv[0], v)
			}
		}
	}
	measure, ok := ptResolveExisting(filepath.Join(plan.root, "skills", "token-optimizer", "scripts", "measure.py"))
	if !ok || interp == "" {
		ptHandOff("measure_path")
		return nil, false
	}
	j.argv = append([]string{stDetachedPython(interp), measure, "session-end-flush-worker"}, workerArgs...)
	j.env = setEnv(append([]string(nil), plan.env...), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	if cwd, err := os.Getwd(); err == nil {
		j.cwd = cwd
	}
	return j, true
}

// stPlanStatus is _record_hook_status("stop_payload", ...): the new content of
// hook-status.json. ok=false hands off.
func stPlanStatus(home string, in map[string]any, now time.Time) (string, string, bool) {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	has := func(key string) string {
		if s, ok := in[key].(string); ok && s != "" {
			return "yes"
		}
		return "no"
	}
	result := "stdin fields: " + strconv.Itoa(len(in)) + "; session_id=" + has("session_id") + "; transcript_path=" + has("transcript_path")
	data := pyObj{}
	if raw, err := os.ReadFile(path); err == nil && utf8.Valid(raw) {
		text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
		v, err := pyJSONLoads(text)
		switch {
		case err == errPyJSONUnsure:
			ptHandOff("status_json")
			return "", "", false
		case err == nil:
			if o, isObj := v.(pyObj); isObj {
				data = o
			}
		}
	}
	data = pyObjSet(data, "stop_payload", pyObj{{"at", rdPyISOUTC(now.Truncate(time.Second))}, {"result", result}})
	return path, pyDumpsIndent(data, true), true
}

// stPlanCapture plans compact_capture(trigger="stop") for a Stop payload with
// both identity fields: the live capture to run later, or nil when Python
// would return None without writing (a transcript outside the projects dir).
func stPlanCapture(transcript, sid string, now time.Time) (run func(), ok bool) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			ptHandOff("capture_" + ptQWhyCode(u.why))
			run, ok = nil, false
		}
	}()
	e, live := ptQualityEnvLive(now)
	if !live {
		ptHandOff("capture_env")
		return nil, false
	}
	file, inside := e.confineTranscriptPath(transcript)
	if !inside {
		return nil, true
	}
	var cache pyObj
	if ptQExists(file) {
		cache = ptQReadQualityCache(e.cachePathFor(file))
	}
	args := ptQCaptureArgs{transcript: transcript, sessionID: sid, trigger: "stop", cache: cache}
	e.compactCapture(args, true)
	var once sync.Once
	e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
	return func() {
		defer func() { _ = recover() }() // _run_safely: a failing capture never stops the flush
		e.compactCapture(args, false)
	}, true
}

// run is main() after the plan: Python's order, with the runner deadline.
func (j *stJob) run(stderr io.Writer) {
	rdCustomReset()
	stWriteStatus(j.statusPath, j.statusText)
	budget := stStopBudget
	if j.end {
		budget = stEndBudget
	}
	dl := startPtDeadline(budget, stderr)
	defer dl.cancel()
	if j.end {
		stMarkEnded(j.snap, j.markSID)
	} else if j.capture != nil {
		j.capture()
	}
	if j.cwd != "" && !stSpawn(j.argv, j.env, j.cwd) {
		stLogSpawnFailure(j.snap, "session-end flush spawn failed")
	}
}

// stSpawn starts the detached flush worker (tests replace it).
var stSpawn = stSpawnDetached

// stWriteStatus writes hook-status.json the way _record_hook_status does: a
// text-mode temp file next to it, then os.replace.
func stWriteStatus(path, text string) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	tmp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if os.WriteFile(tmp, []byte(strings.ReplaceAll(text, "\n", "\r\n")), 0o666) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
}

// stAtomicWrite is atomic_io.atomic_write(path, content, replace_symlink=True):
// a temp file in the same directory, then os.replace.
func stAtomicWrite(path, content string) bool {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return false
	}
	name := f.Name()
	_, werr := f.WriteString(content)
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Chmod(name, 0o600) != nil || os.Rename(name, path) != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

// stMarkEnded is keepwarm_safety.mark_ended(directory, session_id): the stamp
// goes to kw2-ended-<sha256 sid> under the state lock, or, when the lock is
// busy or unusable, to an immutable kw2-ends/<name>.<random> event.
func stMarkEnded(dir, sid string) {
	if sid == "" {
		return
	}
	sum := sha256.Sum256([]byte(sid))
	path := filepath.Join(dir, "kw2-ended-"+hex.EncodeToString(sum[:]))
	stamp := pyFloatStr(float64(time.Now().UnixNano()) / 1e9)
	held, release := stStateLock(dir)
	if held {
		defer release()
		stAtomicWrite(path, stamp)
		return
	}
	stAtomicWrite(filepath.Join(dir, "kw2-ends", filepath.Base(path)+"."+ptQRandHex(8)), stamp)
}
