package main

// rg_handoff.go: the shared front of the guard / codemap / stop ports
// (rg_*, ch_*, st_*): one dispatch entry for hook.go, the hand-off log with a
// per-hook file prefix, and the stdin step every native hook starts with.
//
// A hook that is answered natively reads its payload the way hook_io does
// (readHookInput), decides in a read-only plan and only then writes. Whatever
// the plan is not certain of goes to the Python hook with the stdin bytes toidx
// already read (spawnWaitFed), exactly as posttool.go does, and the reason is
// appended to a per-day log next to the PostToolUse one:
//
//	~/.cache/token-optimizer/native-hook/<kind>-handoffs-YYYY-MM-DD.log
//
// where <kind> is guard, codemap or stop.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// nativeHookRun is one hook's native entry: plan holds the interpreter
// arguments and environment run.py would use for the Python hook.
type nativeHookRun func(interp string, plan hookPlan, scriptArgs []string) int

// nativeHookFor picks the native entry of the hooks ported in rg_, ch_ and st_
// (nil = none: the caller spawns Python as before).
func nativeHookFor(scriptRel string, scriptArgs []string) nativeHookRun {
	switch {
	case rgEligible(scriptRel, scriptArgs):
		return runGuard
	case chEligible(scriptRel, scriptArgs):
		return runCodemap
	case stEligible(scriptRel, scriptArgs):
		return runStop
	case ssEligible(scriptRel, scriptArgs):
		return runSessionStart
	case pfEligible(scriptRel, scriptArgs):
		return runFanout
	case pcEligible(scriptRel, scriptArgs):
		return runCompact
	}
	return nil
}

// rgSwitchOff: TOKEN_OPTIMIZER_NATIVE_<name>=0 sends every call to Python.
func rgSwitchOff(name string) bool {
	return os.Getenv("TOKEN_OPTIMIZER_NATIVE_"+name) == "0"
}

// rgRecordHandOff appends one "HH:MM:SS reason" line to the day file of kind.
func rgRecordHandOff(kind, reason string, now time.Time) {
	rec, ok := hookRecordPath()
	if !ok {
		return
	}
	dir := filepath.Dir(rec)
	prefix := kind + "-handoffs-"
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
			rgPruneHandOffLogs(dir, prefix, now)
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func rgPruneHandOffLogs(dir, prefix string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
	for _, m := range matches {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
		if len(day) == len("2006-01-02") && day < cutoff {
			_ = os.Remove(m)
		}
	}
}

// rgSafe runs one native attempt; a panic (a shape this port did not expect)
// hands the call to Python instead of failing the hook.
func rgSafe(attempt func() bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ptHandOff("panic")
			ok = false
		}
	}()
	return attempt()
}

// rgNativeStdin reads the hook's stdin like hook_io.read_stdin_hook_input for
// a payload of at most capBytes. in == nil when this process has no stdin.
func rgNativeStdin(capBytes int) *hookInput {
	stdin := hookStdin()
	if stdin == nil {
		return nil
	}
	return readHookInput(stdin, capBytes, hookStdinSilence, hookStdinTotal)
}

// rgPython hands the call to the Python hook with the bytes already read.
func rgPython(kind, reason string, interp string, plan hookPlan, in *hookInput, now time.Time) int {
	rgRecordHandOff(kind, reason, now)
	var err error
	if in == nil {
		_, err = spawnWait(interp, plan.args, plan.env, 120)
	} else {
		_, err = spawnWaitFed(interp, plan.args, plan.env, 120, in.feed)
	}
	if err != nil {
		return hookNotHandled
	}
	return 0
}
