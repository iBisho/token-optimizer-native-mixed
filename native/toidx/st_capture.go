package main

// st_capture.go: the checkpoint step of the Stop hook, stop_runner's
// _sub_compact_capture_stop: continuity.compact_capture(transcript_path=...,
// session_id=..., trigger="stop") for a payload that carries both identity
// fields. The capture engine is the quality tick's compactCapture
// (pt_quality_capture.go), planned in a dry run first: whatever it cannot judge
// hands the whole hook to Python before anything is written.
//
// A cold quality cache (no quality-cache-<stem>.json, or one without a score:
// a session whose first call was an Agent, a cache wiped by retention) is
// scored from the transcript, exactly as the PreCompact capture does
// (parseCold, pf_cold.go): _parse_jsonl_for_quality + compute_quality_score. A
// transcript the parser refuses (ParseFailure: empty, unreadable, too large) is
// falsy in Python and the checkpoint renders without a quality block.
//
// Unlike cli.py's compact-capture, stop_runner calls compact_capture directly:
// there is no _redaction_skip_notice and no hook payload read (the runner
// already holds it), so a capture that returns None leaves no trace beyond what
// the engine itself writes.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ptQResolveMissing is Path(abs).resolve() for a path whose leaf does not
// exist (ntpath.realpath, strict=False): the longest existing ancestor,
// resolved, followed by the components that are missing. A missing component
// that is a dangling symlink resolves differently in Python (the link is
// followed textually), so it is refused.
func ptQResolveMissing(abs string) string {
	var tail []string
	cur := abs
	for {
		if _, err := os.Lstat(cur); err == nil {
			ptQFail("dangling symlink in a transcript path")
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			ptQFail("transcript path with no existing ancestor")
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{r}, tail...)...)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			ptQFail("transcript path that does not resolve")
		}
	}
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
	file, inside := e.confineTranscriptPathOpt(transcript, true)
	if !inside {
		return nil, true
	}
	var cache pyObj
	if ptQExists(file) {
		cache = ptQReadQualityCache(e.cachePathFor(file))
	}
	args := ptQCaptureArgs{transcript: transcript, sessionID: sid, trigger: "stop", cache: cache, parseCold: true, resolveMissing: true}
	e.compactCapture(args, true)
	var once sync.Once
	e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
	return func() {
		defer func() { _ = recover() }() // _run_safely: a failing capture never stops the flush
		e.compactCapture(args, false)
	}, true
}
