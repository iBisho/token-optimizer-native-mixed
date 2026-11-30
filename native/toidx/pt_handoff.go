package main

// pt_handoff.go: why a PostToolUse call went to Python. The plan notes a
// reason code where it gives up (the most specific one wins: deep checks
// run first, their callers add a coarse code only when none is set), and
// runPostTool appends it to a per-day log next to the native-hook cache:
//
//	~/.cache/token-optimizer/native-hook/posttool-handoffs-YYYY-MM-DD.log
//
// one "HH:MM:SS reason" line per hand-off (append-only, so concurrent hooks
// never lose a count). Count them with e.g.
//
//	rg -o "[a-z_0-9]+$" posttool-handoffs-2026-12-01.log | sort | uniq -c
//
// Recording never blocks and never fails the hook: every error is ignored.
// Day files older than 30 days are removed when a new day's file starts.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ptHandOffKeepDays = 30

// ptWhy is the reason of the current call's hand-off ("" = none noted).
var ptWhy string

// ptHandOff notes a reason unless a more specific one is already set.
func ptHandOff(reason string) {
	if ptWhy == "" {
		ptWhy = reason
	}
}

// ptHandOffReason is the noted reason, or fallback.
func ptHandOffReason(fallback string) string {
	if ptWhy != "" {
		return ptWhy
	}
	return fallback
}

// ptRecordHandOff appends one line for this hand-off (best effort).
func ptRecordHandOff(reason string, now time.Time) {
	rec, ok := hookRecordPath()
	if !ok {
		return
	}
	dir := filepath.Dir(rec)
	day := now.Format("2006-01-02")
	path := filepath.Join(dir, "posttool-handoffs-"+day+".log")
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
			ptPruneHandOffLogs(dir, now)
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return // another hook created it a moment ago and it is gone again: skip
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// ptPruneHandOffLogs removes day files older than ptHandOffKeepDays.
func ptPruneHandOffLogs(dir string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, "posttool-handoffs-*.log"))
	cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
	for _, m := range matches {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "posttool-handoffs-"), ".log")
		if len(day) == len("2006-01-02") && day < cutoff {
			_ = os.Remove(m)
		}
	}
}
